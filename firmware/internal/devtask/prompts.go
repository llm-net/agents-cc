package devtask

// 角色说明（prompts/<role>.md，Go 模板）与投给执行者、审查者的指令。角色说明渲染工作空间事实：仓库、分支、
// 执行配置清单（编排对话）、未结束的任务、需求池（主对话），作为每个进程第一条指令的前缀（续接后的第一条同样
// 加），三种 CLI 一致。模型看的文本不进 i18n 目录。

import (
	"bytes"
	"context"
	"embed"
	"fmt"
	"strings"
	"text/template"

	"github.com/llm-net/llm-gate/firmware/internal/devchat"
	"github.com/llm-net/llm-gate/firmware/internal/store"
)

//go:embed prompts/*.md
var promptFS embed.FS

var prompts = template.Must(template.ParseFS(promptFS, "prompts/*.md"))

// promptData 是角色说明模板的数据。
type promptData struct {
	Workspace, Path, Repo, Branch string
	PushPolicy, CheckCmd          string
	MaxRunning, MaxFixRounds      int
	Profiles                      []profileLine
	Tasks                         []taskLine
	Backlog                       []store.DevTaskBacklog
	Task                          taskLine
}

type profileLine struct {
	ID, Name, Tool, Model, Effort, Description string
	ViaGate                                    bool
}

type taskLine struct {
	Seq                              int64
	Title, Status, Decision, Profile string
	Rounds                           int
	Research                         bool
	Worktree, Branch, Base           string
}

// Preamble 渲染对话角色的说明（devchat.RoleHooks）。
func (k *Kernel) Preamble(ctx context.Context, row store.DevChat) string {
	ws, err := k.st.GetWorkspace(ctx, row.WorkspaceID)
	if err != nil {
		return ""
	}
	settings, _ := k.st.GetDevTaskSettings(ctx, ws.ID)
	d := promptData{Workspace: ws.Name, Path: ws.Path, Repo: ws.RepoURL, Branch: ws.Branch, PushPolicy: settings.PushPolicy,
		CheckCmd: settings.CheckCmd, MaxRunning: settings.MaxRunning, MaxFixRounds: settings.MaxFixRounds}
	profiles, _ := k.st.ListDevTaskProfiles(ctx, ws.ID)
	names := map[string]string{}
	for _, p := range profiles {
		names[p.ID] = p.Name
		if p.Role == store.DevTaskRoleExecutor && p.Enabled {
			d.Profiles = append(d.Profiles, profileLine{ID: p.ID, Name: p.Name, Tool: p.Tool, Model: p.Model, Effort: p.Effort,
				Description: p.Description, ViaGate: p.ViaGate})
		}
	}
	switch row.Role {
	case store.DevChatRoleMain, store.DevChatRoleOrchestrator:
		tasks, _ := k.st.ListDevTasks(ctx, ws.ID)
		for _, t := range tasks {
			if !store.DevTaskTerminal(t.Status) {
				d.Tasks = append(d.Tasks, taskLine{Seq: t.Seq, Title: t.Title, Status: t.Status, Decision: t.Decision, Profile: names[t.ProfileID], Rounds: t.Rounds})
			}
		}
		if row.Role == store.DevChatRoleMain {
			d.Backlog, _ = k.st.ListDevTaskBacklog(ctx, ws.ID, false)
		}
	case store.DevChatRoleExecutor, store.DevChatRoleReviewer:
		t, err := k.st.GetDevTask(ctx, row.TaskID)
		if err != nil {
			return ""
		}
		d.Task = taskLine{Seq: t.Seq, Title: t.Title, Status: t.Status, Research: t.Kind == "research", Worktree: t.Worktree, Branch: t.Branch, Base: t.BaseBranch}
	default:
		return ""
	}
	var b bytes.Buffer
	if err := prompts.ExecuteTemplate(&b, row.Role+".md", d); err != nil {
		k.log.Warn("渲染角色说明失败", "role", row.Role, "error", err.Error())
		return ""
	}
	return strings.TrimSpace(b.String())
}

// executorBrief 是新执行对话的第一条指令：任务书、补充说明、worktree 与（返修时的）反馈。
func (k *Kernel) executorBrief(ctx context.Context, ws *store.Workspace, t *store.DevTask, p *store.DevTaskProfile) string {
	var b strings.Builder
	fmt.Fprintf(&b, "任务 #%d「%s」（%s）交给你执行（执行配置「%s」）。任务书如下：\n\n%s\n", t.Seq, t.Title, t.Kind, p.Name, strings.TrimSpace(t.Spec))
	if t.Extra != "" {
		fmt.Fprintf(&b, "\n## 编排对话的补充说明\n\n%s\n", t.Extra)
	}
	if notes := k.notes(ctx, t); notes != "" {
		fmt.Fprintf(&b, "\n## 任务上的注记\n\n%s\n", notes)
	}
	if t.Rounds > 0 || t.Report != "" {
		b.WriteString("\n## 此前的进展\n\n这个任务之前由别的执行对话做过，worktree 里可能已有改动：先看 `git status` 与 `git diff`，在此基础上继续。\n")
	}
	if t.Feedback != "" {
		fmt.Fprintf(&b, "\n## 第 %d 轮返修的反馈\n\n%s\n", t.Rounds, t.Feedback)
	}
	if t.Kind == "research" {
		fmt.Fprintf(&b, "\n这是调研任务：在 `%s` 里只读工作，不改文件；报告即成果。", ws.Path)
	} else {
		base := t.BaseBranch
		if len(t.BaseCommit) >= 12 {
			base += " @ " + t.BaseCommit[:12]
		}
		fmt.Fprintf(&b, "\n工作目录是任务专用的 worktree `%s`（分支 `%s`，基线 %s）。", t.Worktree, t.Branch, base)
	}
	b.WriteString("做完后用 task_report 交报告。")
	return b.String()
}

// notes 是任务上的注记（主对话与编排对话的澄清），按时间先后。
func (k *Kernel) notes(ctx context.Context, t *store.DevTask) string {
	evs, err := k.st.ListDevTaskEvents(ctx, t.ID)
	if err != nil {
		return ""
	}
	var b strings.Builder
	for _, ev := range evs {
		if ev.Kind == "note" {
			fmt.Fprintf(&b, "- %s：%s\n", actorLabel(ev.Actor), ev.Body)
		}
	}
	return strings.TrimSpace(b.String())
}

// reviewBrief 是审查对话的第一条指令：任务书、执行者报告、检查结论与 diff（超大时只给统计，让它自己看）。
func (k *Kernel) reviewBrief(t *store.DevTask, ck *Checks, stat, diff string, truncated bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "请审查任务 #%d「%s」第 %d 轮的成果。\n\n# 任务书\n\n%s\n", t.Seq, t.Title, t.Rounds, strings.TrimSpace(t.Spec))
	b.WriteString("\n# 执行者报告\n\n")
	if rep := parseReport(t.Report); rep != nil {
		if rep.Inferred {
			b.WriteString("（执行者没有用 task_report 交报告，以下是它最后一段回复。）\n\n")
		}
		fmt.Fprintf(&b, "摘要：%s\n", rep.Summary)
		if rep.Verification != "" {
			fmt.Fprintf(&b, "\n验证：%s\n", rep.Verification)
		}
		if rep.Assumptions != "" {
			fmt.Fprintf(&b, "\n假设：%s\n", rep.Assumptions)
		}
	} else {
		b.WriteString("（没有报告）\n")
	}
	if t.Kind == "research" {
		b.WriteString("\n这是调研任务：没有代码改动，按目标与验收标准审报告本身（结论是否有依据、是否回答了问题）。\n")
	} else {
		fmt.Fprintf(&b, "\n# 确定性检查\n\n%s\n", checksSummary(ck))
		if c := ck.Command; c != nil && c.Output != "" {
			fmt.Fprintf(&b, "\n检查命令输出（末尾）：\n```\n%s\n```\n", tail(c.Output, 3000))
		}
		if stat != "" {
			fmt.Fprintf(&b, "\n# 改动统计\n\n```\n%s\n```\n", stat)
		}
		switch {
		case truncated:
			b.WriteString("\ndiff 太大没有附上：在工作目录里用 `git diff --cached` 对照基线自己看（改动都已暂存）。\n")
		case diff != "":
			fmt.Fprintf(&b, "\n# diff\n\n```diff\n%s\n```\n", strings.TrimRight(diff, "\n"))
		}
	}
	b.WriteString("\n用 review_verdict 给结论（approve 或 reject，附 findings 与 summary）。")
	return b.String()
}

// ---- devchat.RoleHooks ----

var _ devchat.RoleHooks = (*Kernel)(nil)

// TurnDone 分派带角色的对话一轮的结局（停机或删空间期间的不理）。
func (k *Kernel) TurnDone(row store.DevChat, res devchat.TurnResult) {
	if k.inactive(row.WorkspaceID) {
		return
	}
	switch row.Role {
	case store.DevChatRoleExecutor:
		k.executorTurnDone(row, res)
	case store.DevChatRoleReviewer:
		k.reviewerTurnDone(row, res)
	default:
		k.bump(row.WorkspaceID)
	}
}

// InboxChanged 让任务面板的 revision 随收件箱变化。
func (k *Kernel) InboxChanged(wsID string) { k.bump(wsID) }
