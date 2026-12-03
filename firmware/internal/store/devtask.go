package store

// 任务编排仓储（internal/devtask，docs/firmware/devtask.md）：项目工作空间的编排设置、主 / 编排 /
// 执行 / 审查配置、需求池、任务与任务时间线。全部随工作空间级联删除。约定同 devchat.go：context 化、
// 未命中 → ErrNotFound、时间入库经 fmtTime；语句直接走 s.db。
//
// 任务表的唯一写入者是编排内核：状态机的校验在内核里（它对每个工作空间串行处理转移），本文件只管存取。
// 任务书、报告、检查输出、审查结论是产品数据，不进日志（§15.1）。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// devtask_profiles.role 的词汇表（与 0066 迁移的 CHECK 同步维护；与 devchat_chats.role 同名）。
const (
	DevTaskRoleMain         = DevChatRoleMain
	DevTaskRoleOrchestrator = DevChatRoleOrchestrator
	DevTaskRoleExecutor     = DevChatRoleExecutor
	DevTaskRoleReviewer     = DevChatRoleReviewer
)

// 推送策略。
const (
	DevTaskPushAuto    = "auto"
	DevTaskPushConfirm = "confirm"
)

// 任务状态（与 0066 迁移的 CHECK 同步维护）。
const (
	DevTaskReady      = "ready"
	DevTaskQueued     = "queued"
	DevTaskRunning    = "running"
	DevTaskVerifying  = "verifying"
	DevTaskDeciding   = "deciding"
	DevTaskFixing     = "fixing"
	DevTaskCommitting = "committing"
	DevTaskApproving  = "approving"
	DevTaskMerging    = "merging"
	DevTaskBlocked    = "blocked"
	DevTaskPaused     = "paused"
	DevTaskDone       = "done"
	DevTaskCancelled  = "cancelled"
)

// DevTaskTerminal 报告状态是不是终态。
func DevTaskTerminal(status string) bool { return status == DevTaskDone || status == DevTaskCancelled }

// DevTaskSettings 是一个工作空间的编排设置；没有行时是缺省值。
type DevTaskSettings struct {
	WorkspaceID string
	// PrepareCmd 在 worktree 建好后跑一次（如装依赖）；CheckCmd 是验证时在 worktree 里跑的检查命令。空 = 不跑。
	PrepareCmd string
	CheckCmd   string
	// CheckTimeout 是准备命令与检查命令各自的上限。
	CheckTimeout time.Duration
	// PushPolicy 是 DevTaskPushAuto（通过即合入推送）或 DevTaskPushConfirm（先等用户确认）。
	PushPolicy   string
	MaxRunning   int
	MaxFixRounds int
	UpdatedAt    time.Time
}

// 编排设置的缺省与界限。
const (
	DevTaskDefaultMaxRunning   = 2
	DevTaskMaxRunningLimit     = 8
	DevTaskDefaultFixRounds    = 3
	DevTaskMaxFixRoundsLimit   = 10
	DevTaskDefaultCheckTimeout = 15 * time.Minute
	DevTaskMaxCheckTimeout     = 2 * time.Hour
	DevTaskMinCheckTimeout     = 10 * time.Second
	// DevTaskCmdMax 是准备 / 检查命令的长度上限（字节）。
	DevTaskCmdMax = 4 << 10
)

// DefaultDevTaskSettings 是没设置过的工作空间的编排设置。
func DefaultDevTaskSettings(workspaceID string) DevTaskSettings {
	return DevTaskSettings{WorkspaceID: workspaceID, CheckTimeout: DevTaskDefaultCheckTimeout, PushPolicy: DevTaskPushConfirm,
		MaxRunning: DevTaskDefaultMaxRunning, MaxFixRounds: DevTaskDefaultFixRounds}
}

// ErrInvalidDevTask 是编排入参不合法的哨兵；具体原因在包着它的错误文本里。
var ErrInvalidDevTask = errors.New("任务编排参数无效")

// Validate 校验设置的取值范围。
func (s DevTaskSettings) Validate() error {
	switch {
	case s.PushPolicy != DevTaskPushAuto && s.PushPolicy != DevTaskPushConfirm:
		return fmt.Errorf("%w：推送策略须是 auto 或 confirm", ErrInvalidDevTask)
	case s.MaxRunning < 1 || s.MaxRunning > DevTaskMaxRunningLimit:
		return fmt.Errorf("%w：并发上限须在 1–%d 之间", ErrInvalidDevTask, DevTaskMaxRunningLimit)
	case s.MaxFixRounds < 0 || s.MaxFixRounds > DevTaskMaxFixRoundsLimit:
		return fmt.Errorf("%w：返修轮次上限须在 0–%d 之间", ErrInvalidDevTask, DevTaskMaxFixRoundsLimit)
	case s.CheckTimeout < DevTaskMinCheckTimeout || s.CheckTimeout > DevTaskMaxCheckTimeout:
		return fmt.Errorf("%w：检查超时须在 %d 秒到 %d 分钟之间", ErrInvalidDevTask, int(DevTaskMinCheckTimeout/time.Second), int(DevTaskMaxCheckTimeout/time.Minute))
	case len(s.PrepareCmd) > DevTaskCmdMax || len(s.CheckCmd) > DevTaskCmdMax:
		return fmt.Errorf("%w：命令不能超过 %d 字节", ErrInvalidDevTask, DevTaskCmdMax)
	case strings.ContainsRune(s.PrepareCmd, 0) || strings.ContainsRune(s.CheckCmd, 0):
		return fmt.Errorf("%w：命令里不能有 NUL", ErrInvalidDevTask)
	}
	return nil
}

// GetDevTaskSettings 取工作空间的编排设置；没设置过时是缺省值。
func (s *Store) GetDevTaskSettings(ctx context.Context, workspaceID string) (DevTaskSettings, error) {
	st := DefaultDevTaskSettings(workspaceID)
	var timeout int64
	var updated string
	err := s.db.QueryRowContext(ctx, `SELECT prepare_cmd, check_cmd, check_timeout, push_policy, max_running, max_fix_rounds, updated_at
		FROM devtask_settings WHERE workspace_id = ?`, workspaceID).
		Scan(&st.PrepareCmd, &st.CheckCmd, &timeout, &st.PushPolicy, &st.MaxRunning, &st.MaxFixRounds, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	st.CheckTimeout = time.Duration(timeout) * time.Second
	st.UpdatedAt, err = parseTime(updated)
	return st, err
}

// PutDevTaskSettings 写工作空间的编排设置（先 Validate）。工作空间不存在 ErrNotFound。
func (s *Store) PutDevTaskSettings(ctx context.Context, st DevTaskSettings) error {
	if err := st.Validate(); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO devtask_settings (workspace_id, prepare_cmd, check_cmd, check_timeout, push_policy, max_running, max_fix_rounds, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (workspace_id) DO UPDATE SET prepare_cmd = excluded.prepare_cmd, check_cmd = excluded.check_cmd,
			check_timeout = excluded.check_timeout, push_policy = excluded.push_policy, max_running = excluded.max_running,
			max_fix_rounds = excluded.max_fix_rounds, updated_at = excluded.updated_at`,
		st.WorkspaceID, st.PrepareCmd, st.CheckCmd, int64(st.CheckTimeout/time.Second), st.PushPolicy, st.MaxRunning, st.MaxFixRounds, fmtTime(time.Now()))
	if err != nil {
		if errors.Is(mapErr(err), ErrConflict) {
			return ErrNotFound
		}
		return err
	}
	return nil
}

// DevTaskProfile 是一份编排配置：某个角色用哪个工具、怎么启动、什么模型与思考强度。
type DevTaskProfile struct {
	ID          string
	WorkspaceID string
	Name        string
	// Role 是 main / orchestrator / executor / reviewer；前三种以外只有 executor 可以多份。
	Role    string
	Tool    string
	ViaGate bool
	// Model / Effort 是 CLI 报的模型 id 与档位；空 = 沿用 CLI 的缺省。
	Model, Effort string
	// Description 是给编排对话看的：擅长什么、成本、何时用。
	Description string
	Enabled     bool
	Sort        int
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// ValidDevTaskRole 报告 role 是不是配置的角色。
func ValidDevTaskRole(role string) bool {
	switch role {
	case DevTaskRoleMain, DevTaskRoleOrchestrator, DevTaskRoleExecutor, DevTaskRoleReviewer:
		return true
	}
	return false
}

// DevTaskProfileNameMax / DevTaskProfileDescMax 是名称与描述的字数上限。
const (
	DevTaskProfileNameMax = 40
	DevTaskProfileDescMax = 500
)

// Validate 校验配置的形状（工具名是否认得由调用方判）。
func (p DevTaskProfile) Validate() error {
	name := strings.TrimSpace(p.Name)
	switch {
	case !ValidDevTaskRole(p.Role):
		return fmt.Errorf("%w：角色须是 main、orchestrator、executor 或 reviewer", ErrInvalidDevTask)
	case name == "" || len([]rune(name)) > DevTaskProfileNameMax:
		return fmt.Errorf("%w：名称须是 1–%d 个字", ErrInvalidDevTask, DevTaskProfileNameMax)
	case len([]rune(p.Description)) > DevTaskProfileDescMax:
		return fmt.Errorf("%w：描述不能超过 %d 个字", ErrInvalidDevTask, DevTaskProfileDescMax)
	case p.Tool == "":
		return fmt.Errorf("%w：请选择工具", ErrInvalidDevTask)
	case strings.ContainsAny(p.Model+p.Effort, "\n\r\x00") || len(p.Model) > 200 || len(p.Effort) > 40:
		return fmt.Errorf("%w：模型或思考强度形态异常", ErrInvalidDevTask)
	}
	return nil
}

const devTaskProfileColumns = `id, workspace_id, name, role, tool, via_gate, model, effort, description, enabled, sort, created_at, updated_at`

// CreateDevTaskProfile 落一份配置。工作空间不存在 ErrNotFound；main / orchestrator / reviewer 已有一份时
// ErrConflict。
func (s *Store) CreateDevTaskProfile(ctx context.Context, p DevTaskProfile) (*DevTaskProfile, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	at := time.Now()
	p.ID = NewULID(at)
	_, err := s.db.ExecContext(ctx, `INSERT INTO devtask_profiles (`+devTaskProfileColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.ID, p.WorkspaceID, strings.TrimSpace(p.Name), p.Role, p.Tool, p.ViaGate, p.Model, p.Effort, strings.TrimSpace(p.Description), p.Enabled, p.Sort, fmtTime(at), fmtTime(at))
	if err != nil {
		err = mapErr(err)
		if errors.Is(err, ErrConflict) && strings.Contains(err.Error(), "FOREIGN KEY") {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("落配置: %w", err)
	}
	return s.GetDevTaskProfile(ctx, p.ID)
}

// GetDevTaskProfile 按 id 取配置；不存在 ErrNotFound。
func (s *Store) GetDevTaskProfile(ctx context.Context, id string) (*DevTaskProfile, error) {
	p, err := scanDevTaskProfile(s.db.QueryRowContext(ctx, `SELECT `+devTaskProfileColumns+` FROM devtask_profiles WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return p, err
}

// ListDevTaskProfiles 列工作空间的全部配置：按角色（main、orchestrator、executor、reviewer）、排序值、创建先后。
func (s *Store) ListDevTaskProfiles(ctx context.Context, workspaceID string) ([]DevTaskProfile, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+devTaskProfileColumns+` FROM devtask_profiles WHERE workspace_id = ?
		ORDER BY CASE role WHEN 'main' THEN 0 WHEN 'orchestrator' THEN 1 WHEN 'executor' THEN 2 ELSE 3 END, sort, created_at, id`, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DevTaskProfile{}
	for rows.Next() {
		p, err := scanDevTaskProfile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

// UpdateDevTaskProfile 改一份配置（角色不改）。不存在 ErrNotFound。
func (s *Store) UpdateDevTaskProfile(ctx context.Context, p DevTaskProfile) (*DevTaskProfile, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE devtask_profiles SET name = ?, tool = ?, via_gate = ?, model = ?, effort = ?, description = ?,
		enabled = ?, sort = ?, updated_at = ? WHERE id = ?`,
		strings.TrimSpace(p.Name), p.Tool, p.ViaGate, p.Model, p.Effort, strings.TrimSpace(p.Description), p.Enabled, p.Sort, fmtTime(time.Now()), p.ID)
	if err := affectedOne(res, err); err != nil {
		return nil, err
	}
	return s.GetDevTaskProfile(ctx, p.ID)
}

// DeleteDevTaskProfile 删一份配置。不存在 ErrNotFound。
func (s *Store) DeleteDevTaskProfile(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM devtask_profiles WHERE id = ?`, id)
	return affectedOne(res, err)
}

func scanDevTaskProfile(row interface{ Scan(...any) error }) (*DevTaskProfile, error) {
	var p DevTaskProfile
	var created, updated string
	if err := row.Scan(&p.ID, &p.WorkspaceID, &p.Name, &p.Role, &p.Tool, &p.ViaGate, &p.Model, &p.Effort, &p.Description, &p.Enabled, &p.Sort, &created, &updated); err != nil {
		return nil, err
	}
	var err error
	if p.CreatedAt, err = parseTime(created); err != nil {
		return nil, err
	}
	p.UpdatedAt, err = parseTime(updated)
	return &p, err
}

// 需求池的词汇表（与 0066 迁移的 CHECK 同步维护）。
const (
	BacklogCollecting = "collecting"
	BacklogReady      = "ready"
	BacklogTasked     = "tasked"
	BacklogClosed     = "closed"
)

// ValidBacklogKind / ValidBacklogStatus 校验需求池条目的种类与状态。
func ValidBacklogKind(kind string) bool {
	switch kind {
	case "feature", "change", "bugfix", "question", "chore":
		return true
	}
	return false
}

func ValidBacklogStatus(status string) bool {
	switch status {
	case BacklogCollecting, BacklogReady, BacklogTasked, BacklogClosed:
		return true
	}
	return false
}

// DevTaskBacklog 是需求池里的一条。
type DevTaskBacklog struct {
	ID          int64
	WorkspaceID string
	Kind        string
	Status      string
	Title       string
	Body        string
	// Source 是来源消息（用户原话的摘录）。
	Source    string
	CreatedAt time.Time
	UpdatedAt time.Time
}

const devTaskBacklogColumns = `id, workspace_id, kind, status, title, body, source, created_at, updated_at`

// UpsertDevTaskBacklog 新建（ID 为 0）或改写一条需求。改写不存在或不属于这个空间的条目 ErrNotFound。
func (s *Store) UpsertDevTaskBacklog(ctx context.Context, b DevTaskBacklog) (*DevTaskBacklog, error) {
	if !ValidBacklogKind(b.Kind) || !ValidBacklogStatus(b.Status) || strings.TrimSpace(b.Title) == "" {
		return nil, fmt.Errorf("%w：需求的种类、状态或标题不合法", ErrInvalidDevTask)
	}
	at := fmtTime(time.Now())
	if b.ID == 0 {
		res, err := s.db.ExecContext(ctx, `INSERT INTO devtask_backlog (workspace_id, kind, status, title, body, source, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			b.WorkspaceID, b.Kind, b.Status, strings.TrimSpace(b.Title), b.Body, b.Source, at, at)
		if err != nil {
			if errors.Is(mapErr(err), ErrConflict) {
				return nil, ErrNotFound
			}
			return nil, err
		}
		if b.ID, err = res.LastInsertId(); err != nil {
			return nil, err
		}
	} else {
		res, err := s.db.ExecContext(ctx, `UPDATE devtask_backlog SET kind = ?, status = ?, title = ?, body = ?, source = ?, updated_at = ? WHERE id = ? AND workspace_id = ?`,
			b.Kind, b.Status, strings.TrimSpace(b.Title), b.Body, b.Source, at, b.ID, b.WorkspaceID)
		if err := affectedOne(res, err); err != nil {
			return nil, err
		}
	}
	return s.GetDevTaskBacklog(ctx, b.WorkspaceID, b.ID)
}

// GetDevTaskBacklog 取一条需求；不存在或不属于这个空间 ErrNotFound。
func (s *Store) GetDevTaskBacklog(ctx context.Context, workspaceID string, id int64) (*DevTaskBacklog, error) {
	items, err := s.queryBacklog(ctx, `SELECT `+devTaskBacklogColumns+` FROM devtask_backlog WHERE workspace_id = ? AND id = ?`, workspaceID, id)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, ErrNotFound
	}
	return &items[0], nil
}

// ListDevTaskBacklog 列工作空间的需求池（按 id）；includeClosed 为假时不含已关闭的。
func (s *Store) ListDevTaskBacklog(ctx context.Context, workspaceID string, includeClosed bool) ([]DevTaskBacklog, error) {
	q := `SELECT ` + devTaskBacklogColumns + ` FROM devtask_backlog WHERE workspace_id = ?`
	if !includeClosed {
		q += ` AND status <> 'closed'`
	}
	return s.queryBacklog(ctx, q+` ORDER BY id`, workspaceID)
}

// SetDevTaskBacklogStatus 把几条需求改成 status（不属于这个空间的忽略）。
func (s *Store) SetDevTaskBacklogStatus(ctx context.Context, workspaceID string, ids []int64, status string) error {
	for _, id := range ids {
		if _, err := s.db.ExecContext(ctx, `UPDATE devtask_backlog SET status = ?, updated_at = ? WHERE id = ? AND workspace_id = ?`,
			status, fmtTime(time.Now()), id, workspaceID); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) queryBacklog(ctx context.Context, q string, args ...any) ([]DevTaskBacklog, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DevTaskBacklog{}
	for rows.Next() {
		var b DevTaskBacklog
		var created, updated string
		if err := rows.Scan(&b.ID, &b.WorkspaceID, &b.Kind, &b.Status, &b.Title, &b.Body, &b.Source, &created, &updated); err != nil {
			return nil, err
		}
		var err error
		if b.CreatedAt, err = parseTime(created); err != nil {
			return nil, err
		}
		if b.UpdatedAt, err = parseTime(updated); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// DevTask 是一个任务（devtask_tasks 一行）。Report / Checks / Review 是内核定义形状的 JSON（空串 = 还没有）。
type DevTask struct {
	ID          string
	WorkspaceID string
	// Seq 是空间内递增的序号（界面显示 #seq，工具以它指代任务）。
	Seq   int64
	Kind  string
	Title string
	// Spec 是六节任务书（Markdown）；Scope / Forbidden 是其中「范围」「禁区」两节的条目，内核据此做机械检查。
	Spec      string
	Scope     []string
	Forbidden []string
	Priority  int
	// DependsOn 是依赖的任务序号；BacklogIDs 是关联的需求池条目。
	DependsOn  []int64
	BacklogIDs []int64
	Status     string
	// Decision 是 deciding 时等的决策包种类（task_verified / task_failed / merge_conflict / push_failed）。
	Decision string
	// PausedFrom 是被接管前的状态（交还时回到它）。
	PausedFrom string
	ProfileID  string
	// Extra 是编排对话派发时给执行者的补充说明；Feedback 是最近一次返修的反馈（排队等空位时留着）。
	Extra          string
	Feedback       string
	ExecutorChatID string
	ReviewerChatID string
	// BaseBranch 是合入的目标分支（派发时定下）；Branch 是任务分支；Worktree 是节点上的 worktree 路径。
	BaseBranch  string
	Branch      string
	Worktree    string
	BaseCommit  string
	HeadCommit  string
	MergeCommit string
	// Rounds 是返修轮次（第一次执行是 0）。
	Rounds        int
	Report        string
	Checks        string
	Review        string
	CommitMessage string
	// Approved 为真 = 用户已确认推送（push_policy = confirm 时合入前必须有）。
	Approved bool
	// Reason 是最近一次阻塞 / 失败 / 取消的原因。
	Reason     string
	CreatedBy  string
	CreatedAt  time.Time
	UpdatedAt  time.Time
	StartedAt  *time.Time
	FinishedAt *time.Time
}

// ValidDevTaskKind 校验任务种类。
func ValidDevTaskKind(kind string) bool {
	switch kind {
	case "feature", "change", "bugfix", "research", "chore":
		return true
	}
	return false
}

const devTaskColumns = `id, workspace_id, seq, kind, title, spec, scope, forbidden, priority, depends_on, backlog_ids, status, decision, paused_from,
	profile_id, extra, feedback, executor_chat_id, reviewer_chat_id, base_branch, branch, worktree, base_commit, head_commit, merge_commit, rounds,
	report, checks, review, commit_message, approved, reason, created_by, created_at, updated_at, started_at, finished_at`

// CreateDevTask 落一个任务：序号在同一条 INSERT … SELECT 里取空间内的下一个（单条语句，与别的写入串行，不会
// 先读后写撞上 SQLITE_BUSY_SNAPSHOT）。工作空间不存在 ErrNotFound。
func (s *Store) CreateDevTask(ctx context.Context, t DevTask) (*DevTask, error) {
	if !ValidDevTaskKind(t.Kind) || strings.TrimSpace(t.Title) == "" {
		return nil, fmt.Errorf("%w：任务的种类或标题不合法", ErrInvalidDevTask)
	}
	if t.Status == "" {
		t.Status = DevTaskReady
	}
	if t.CreatedBy == "" {
		t.CreatedBy = DevTaskRoleMain
	}
	at := time.Now()
	t.ID = NewULID(at)
	_, err := s.db.ExecContext(ctx, `INSERT INTO devtask_tasks (id, workspace_id, seq, kind, title, spec, scope, forbidden, priority, depends_on, backlog_ids,
		status, created_by, created_at, updated_at)
		SELECT ?, ?, COALESCE(MAX(seq), 0) + 1, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ? FROM devtask_tasks WHERE workspace_id = ?`,
		t.ID, t.WorkspaceID, t.Kind, strings.TrimSpace(t.Title), t.Spec, jsonList(t.Scope), jsonList(t.Forbidden), t.Priority,
		jsonList(t.DependsOn), jsonList(t.BacklogIDs), t.Status, t.CreatedBy, fmtTime(at), fmtTime(at), t.WorkspaceID)
	if err != nil {
		if errors.Is(mapErr(err), ErrConflict) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("落任务: %w", err)
	}
	return s.GetDevTask(ctx, t.ID)
}

// GetDevTask 按 id 取任务；不存在 ErrNotFound。
func (s *Store) GetDevTask(ctx context.Context, id string) (*DevTask, error) {
	return s.oneDevTask(ctx, `SELECT `+devTaskColumns+` FROM devtask_tasks WHERE id = ?`, id)
}

// GetDevTaskBySeq 按空间内序号取任务；不存在 ErrNotFound。
func (s *Store) GetDevTaskBySeq(ctx context.Context, workspaceID string, seq int64) (*DevTask, error) {
	return s.oneDevTask(ctx, `SELECT `+devTaskColumns+` FROM devtask_tasks WHERE workspace_id = ? AND seq = ?`, workspaceID, seq)
}

// ListDevTasks 列工作空间的全部任务，按序号。
func (s *Store) ListDevTasks(ctx context.Context, workspaceID string) ([]DevTask, error) {
	return s.queryDevTasks(ctx, `SELECT `+devTaskColumns+` FROM devtask_tasks WHERE workspace_id = ? ORDER BY seq`, workspaceID)
}

// ListOpenDevTasks 列全部工作空间里没到终态的任务（重启恢复用），按空间与序号。
func (s *Store) ListOpenDevTasks(ctx context.Context) ([]DevTask, error) {
	return s.queryDevTasks(ctx, `SELECT `+devTaskColumns+` FROM devtask_tasks WHERE status NOT IN ('done', 'cancelled') ORDER BY workspace_id, seq`)
}

// SaveDevTask 写回任务的全部可变字段（内核对每个工作空间串行转移，读改写之间不会有别人写）。
func (s *Store) SaveDevTask(ctx context.Context, t *DevTask) error {
	t.UpdatedAt = time.Now()
	res, err := s.db.ExecContext(ctx, `UPDATE devtask_tasks SET kind = ?, title = ?, spec = ?, scope = ?, forbidden = ?, priority = ?, depends_on = ?,
		backlog_ids = ?, status = ?, decision = ?, paused_from = ?, profile_id = ?, extra = ?, feedback = ?, executor_chat_id = ?, reviewer_chat_id = ?,
		base_branch = ?, branch = ?, worktree = ?, base_commit = ?, head_commit = ?, merge_commit = ?, rounds = ?, report = ?, checks = ?,
		review = ?, commit_message = ?, approved = ?, reason = ?, updated_at = ?, started_at = ?, finished_at = ? WHERE id = ?`,
		t.Kind, t.Title, t.Spec, jsonList(t.Scope), jsonList(t.Forbidden), t.Priority, jsonList(t.DependsOn), jsonList(t.BacklogIDs),
		t.Status, t.Decision, t.PausedFrom, t.ProfileID, t.Extra, t.Feedback, t.ExecutorChatID, t.ReviewerChatID, t.BaseBranch, t.Branch, t.Worktree,
		t.BaseCommit, t.HeadCommit, t.MergeCommit, t.Rounds, t.Report, t.Checks, t.Review, t.CommitMessage, t.Approved, t.Reason,
		fmtTime(t.UpdatedAt), nullTime(t.StartedAt), nullTime(t.FinishedAt), t.ID)
	return affectedOne(res, err)
}

func (s *Store) oneDevTask(ctx context.Context, q string, args ...any) (*DevTask, error) {
	tasks, err := s.queryDevTasks(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	if len(tasks) == 0 {
		return nil, ErrNotFound
	}
	return &tasks[0], nil
}

func (s *Store) queryDevTasks(ctx context.Context, q string, args ...any) ([]DevTask, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DevTask{}
	for rows.Next() {
		var t DevTask
		var scope, forbidden, deps, backlog, created, updated string
		var started, finished sql.NullString
		if err := rows.Scan(&t.ID, &t.WorkspaceID, &t.Seq, &t.Kind, &t.Title, &t.Spec, &scope, &forbidden, &t.Priority, &deps, &backlog,
			&t.Status, &t.Decision, &t.PausedFrom, &t.ProfileID, &t.Extra, &t.Feedback, &t.ExecutorChatID, &t.ReviewerChatID, &t.BaseBranch, &t.Branch,
			&t.Worktree, &t.BaseCommit, &t.HeadCommit, &t.MergeCommit, &t.Rounds, &t.Report, &t.Checks, &t.Review, &t.CommitMessage,
			&t.Approved, &t.Reason, &t.CreatedBy, &created, &updated, &started, &finished); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(scope), &t.Scope)
		_ = json.Unmarshal([]byte(forbidden), &t.Forbidden)
		_ = json.Unmarshal([]byte(deps), &t.DependsOn)
		_ = json.Unmarshal([]byte(backlog), &t.BacklogIDs)
		var err error
		if t.CreatedAt, err = parseTime(created); err != nil {
			return nil, err
		}
		if t.UpdatedAt, err = parseTime(updated); err != nil {
			return nil, err
		}
		if t.StartedAt, err = parseNullTime(started); err != nil {
			return nil, err
		}
		if t.FinishedAt, err = parseNullTime(finished); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// DevTaskEvent 是任务时间线上的一条。
type DevTaskEvent struct {
	ID     int64
	TaskID string
	At     time.Time
	// Kind 是 created / dispatched / started / report / checks / review / decision / fix_round / committed /
	// approval_requested / approved / merged / pushed / conflict / failed / blocked / cancelled / taken_over /
	// returned / resumed / note / updated。
	Kind string
	// Actor 是 main / orchestrator / executor / reviewer / user / kernel。
	Actor string
	Body  string
	// Meta 是小 JSON（空串 = 没有）。
	Meta string
}

// AppendDevTaskEvent 追加一条任务事件。任务不存在 ErrNotFound。
func (s *Store) AppendDevTaskEvent(ctx context.Context, ev DevTaskEvent) (*DevTaskEvent, error) {
	if ev.At.IsZero() {
		ev.At = time.Now()
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO devtask_events (task_id, at, kind, actor, body, meta) VALUES (?, ?, ?, ?, ?, ?)`,
		ev.TaskID, fmtTime(ev.At), ev.Kind, ev.Actor, ev.Body, ev.Meta)
	if err != nil {
		if errors.Is(mapErr(err), ErrConflict) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("落任务事件: %w", err)
	}
	if ev.ID, err = res.LastInsertId(); err != nil {
		return nil, err
	}
	return &ev, nil
}

// ListDevTaskEvents 列任务的全部事件，按 id 升序。
func (s *Store) ListDevTaskEvents(ctx context.Context, taskID string) ([]DevTaskEvent, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, task_id, at, kind, actor, body, meta FROM devtask_events WHERE task_id = ? ORDER BY id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DevTaskEvent{}
	for rows.Next() {
		var ev DevTaskEvent
		var at string
		if err := rows.Scan(&ev.ID, &ev.TaskID, &at, &ev.Kind, &ev.Actor, &ev.Body, &ev.Meta); err != nil {
			return nil, err
		}
		var err error
		if ev.At, err = parseTime(at); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// jsonList 把切片编成 JSON 数组（nil 编成 []）。
func jsonList[T any](v []T) string {
	if v == nil {
		return "[]"
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func nullTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return fmtTime(*t)
}

func parseNullTime(s sql.NullString) (*time.Time, error) {
	if !s.Valid {
		return nil, nil
	}
	t, err := parseTime(s.String)
	if err != nil {
		return nil, err
	}
	return &t, nil
}
