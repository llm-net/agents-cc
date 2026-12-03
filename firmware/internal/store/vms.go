package store

// vm_instances 仓储：Firecracker 节点（agent_hosts.kind = vm_node）上为工作空间新起的 microVM 在设备侧的记录。
// 约定同 repo.go：context 化、未命中 → ErrNotFound、唯一性冲突 → ErrConflict、时间入库经 fmtTime。
//
// VM 的真值在节点上的守护进程 vmd 那里（internal/vmd）：本表记的是设备这边要知道的事实——属于哪个节点、登记成
// 哪一行主机（预置纳管之后才有）、为哪个工作空间而建、规格、网络与版本——以及最近一次向 vmd 读到的状态。设备不
// 轮询：打开页面与每次动作之后读一次、写回这里。
//
// 一行的一生：建立任务先落 creating 行（此时还没有主机行，工作空间 id 已经占下）→ vmd 建好并起来后写回 IP / MAC /
// 版本与状态 → 预置纳管后记下主机行 → 删除工作空间时先删 VM、再删本行。
//
// vm_http_routes（0070）是发布到 VM 的 HTTP 路由（节点上的 HTTP 入口按域名转给 VM 的端口）：域名整台设备内唯一，
// 随 VM 行级联删除。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"time"
)

// ErrNodeHasVMs：Firecracker 节点上还有 VM（本表的行或经它中转的主机行），不能解除纳管。
var ErrNodeHasVMs = errors.New("store: 节点上还有 VM")

// vm_instances.state 的封闭词汇表（与 0069 迁移的 CHECK 同步维护）。
const (
	VMStateCreating = "creating"
	VMStateStarting = "starting"
	VMStateRunning  = "running"
	VMStateStopping = "stopping"
	VMStateStopped  = "stopped"
	VMStateFailed   = "failed"
	VMStateUnknown  = "unknown"
)

// ValidVMState 报告 state 是否在词汇表里。
func ValidVMState(state string) bool {
	switch state {
	case VMStateCreating, VMStateStarting, VMStateRunning, VMStateStopping, VMStateStopped, VMStateFailed, VMStateUnknown:
		return true
	}
	return false
}

// VMIDRE 是 VM id 的形状：8 位小写字母与数字（节点上的 tap 名 lgvm<id> 要放得进 15 个字符）。
var VMIDRE = regexp.MustCompile(`^[a-z0-9]{8}$`)

const vmColumns = `id, node_id, COALESCE(host_id, 0), workspace_id, name, vcpus, memory_mib, disk_gib, ip, mac,
	image_version, firecracker_version, state, last_error, autostart, key_id, created_at, updated_at`

// VMInstance 是 vm_instances 表的一行。
type VMInstance struct {
	ID     string
	NodeID int64
	// HostID 是登记成的主机行（worker，via_host_id = NodeID）；0 = 还没预置纳管，或主机行已删。
	HostID int64
	// WorkspaceID 是为之而建的工作空间 id（建立任务先占下，工作空间行最后才写）。
	WorkspaceID string
	// Name 是 VM 的主机名（同时是登记成的主机行的展示名）。
	Name      string
	VCPUs     int
	MemoryMiB int
	DiskGiB   int
	// IP / MAC 由 vmd 在建 VM 时分配。
	IP  string
	MAC string
	// ImageVersion 是系统盘来自的镜像版本；FirecrackerVersion 是 VM 最近一次启动所用的 Firecracker 版本。
	ImageVersion       string
	FirecrackerVersion string
	// State 是最近一次向 vmd 读到的状态；LastError 是最近一次动作的失败原因（成功即清空）。
	State     string
	LastError string
	// Autostart 为真时节点重启后 VM 随 systemd 起来。
	Autostart bool
	// KeyID 是建立任务为这个工作空间建的专属 Key（0 = 还没建）；设备重启后放弃中断的任务时据此归档。
	KeyID     int64
	CreatedAt time.Time
	UpdatedAt time.Time
}

// NewVMInstance 是 [Store.CreateVMInstance] 的入参。
type NewVMInstance struct {
	ID          string
	NodeID      int64
	WorkspaceID string
	Name        string
	VCPUs       int
	MemoryMiB   int
	DiskGiB     int
	Autostart   bool
	CreatedAt   time.Time
}

// VMObservation 是一次向 vmd 读数或动作之后整组写回的观测值。空串字段表示「这次没读到，保持原值」，State 必填。
type VMObservation struct {
	ID                 string
	IP                 string
	MAC                string
	ImageVersion       string
	FirecrackerVersion string
	State              string
	LastError          string
	// VCPUs / MemoryMiB / DiskGiB 非零时改写规格（改规格之后）。
	VCPUs     int
	MemoryMiB int
	DiskGiB   int
}

// CreateVMInstance 落一行 creating 状态的 VM。节点须存在且是 Firecracker 节点。
func (s *Store) CreateVMInstance(ctx context.Context, nv NewVMInstance) (*VMInstance, error) {
	if !VMIDRE.MatchString(nv.ID) {
		return nil, fmt.Errorf("登记 VM: 非法 id %q", nv.ID)
	}
	if nv.VCPUs <= 0 || nv.MemoryMiB <= 0 || nv.DiskGiB <= 0 {
		return nil, fmt.Errorf("登记 VM: 规格必须为正")
	}
	node, err := s.GetAgentHost(ctx, nv.NodeID)
	if err != nil {
		return nil, fmt.Errorf("登记 VM: 节点 %d: %w", nv.NodeID, err)
	}
	if !node.IsVMNode() {
		return nil, fmt.Errorf("登记 VM: 主机 %d 不是 Firecracker 节点", nv.NodeID)
	}
	at := nv.CreatedAt
	if at.IsZero() {
		at = time.Now()
	}
	ts := fmtTime(at)
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO vm_instances (id, node_id, workspace_id, name, vcpus, memory_mib, disk_gib, state, autostart, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		nv.ID, nv.NodeID, nv.WorkspaceID, nv.Name, nv.VCPUs, nv.MemoryMiB, nv.DiskGiB, VMStateCreating, boolToInt(nv.Autostart), ts, ts); err != nil {
		return nil, fmt.Errorf("登记 VM: %w", mapErr(err))
	}
	return s.GetVMInstance(ctx, nv.ID)
}

// GetVMInstance 按 id 取一行；不存在返回 ErrNotFound。
func (s *Store) GetVMInstance(ctx context.Context, id string) (*VMInstance, error) {
	v, err := scanVM(s.db.QueryRowContext(ctx, `SELECT `+vmColumns+` FROM vm_instances WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("读取 VM %s: %w", id, err)
	}
	return v, nil
}

// GetVMInstanceByHost 按登记成的主机行取 VM；不存在返回 ErrNotFound。
func (s *Store) GetVMInstanceByHost(ctx context.Context, hostID int64) (*VMInstance, error) {
	v, err := scanVM(s.db.QueryRowContext(ctx, `SELECT `+vmColumns+` FROM vm_instances WHERE host_id = ?`, hostID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("读取主机 %d 的 VM: %w", hostID, err)
	}
	return v, nil
}

// GetVMInstanceByWorkspace 按工作空间 id 取 VM；不存在返回 ErrNotFound。
func (s *Store) GetVMInstanceByWorkspace(ctx context.Context, workspaceID string) (*VMInstance, error) {
	v, err := scanVM(s.db.QueryRowContext(ctx, `SELECT `+vmColumns+` FROM vm_instances WHERE workspace_id = ? ORDER BY created_at DESC LIMIT 1`, workspaceID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("读取工作空间 %s 的 VM: %w", workspaceID, err)
	}
	return v, nil
}

// ListVMInstances 列出 VM；nodeID 为 0 列全部，否则只列那个节点上的。按 id 升序。
func (s *Store) ListVMInstances(ctx context.Context, nodeID int64) ([]VMInstance, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if nodeID == 0 {
		rows, err = s.db.QueryContext(ctx, `SELECT `+vmColumns+` FROM vm_instances ORDER BY id`)
	} else {
		rows, err = s.db.QueryContext(ctx, `SELECT `+vmColumns+` FROM vm_instances WHERE node_id = ? ORDER BY id`, nodeID)
	}
	if err != nil {
		return nil, fmt.Errorf("列出 VM: %w", err)
	}
	defer rows.Close()
	out := []VMInstance{}
	for rows.Next() {
		v, err := scanVM(rows)
		if err != nil {
			return nil, fmt.Errorf("列出 VM: %w", err)
		}
		out = append(out, *v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("列出 VM: %w", err)
	}
	return out, nil
}

// SetVMInstanceHost 记下预置纳管建成的主机行；行不存在返回 ErrNotFound。
func (s *Store) SetVMInstanceHost(ctx context.Context, id string, hostID int64) error {
	var host any
	if hostID != 0 {
		host = hostID
	}
	return s.execOneVM(ctx, id, `UPDATE vm_instances SET host_id = ?, updated_at = ? WHERE id = ?`, host, fmtTime(time.Now()), id)
}

// SetVMInstanceKey 记下建立任务为这个工作空间建的专属 Key。
func (s *Store) SetVMInstanceKey(ctx context.Context, id string, keyID int64) error {
	return s.execOneVM(ctx, id, `UPDATE vm_instances SET key_id = ?, updated_at = ? WHERE id = ?`, keyID, fmtTime(time.Now()), id)
}

// SetVMInstanceAutostart 改「节点重启后自动启动」。
func (s *Store) SetVMInstanceAutostart(ctx context.Context, id string, autostart bool) error {
	return s.execOneVM(ctx, id, `UPDATE vm_instances SET autostart = ?, updated_at = ? WHERE id = ?`, boolToInt(autostart), fmtTime(time.Now()), id)
}

// ObserveVMInstance 整组写回一次读数；行不存在返回 ErrNotFound。
func (s *Store) ObserveVMInstance(ctx context.Context, o VMObservation) (*VMInstance, error) {
	if !ValidVMState(o.State) {
		return nil, fmt.Errorf("更新 VM %s: 非法状态 %q", o.ID, o.State)
	}
	err := s.execOneVM(ctx, o.ID, `
		UPDATE vm_instances
		   SET ip = CASE WHEN ? = '' THEN ip ELSE ? END,
		       mac = CASE WHEN ? = '' THEN mac ELSE ? END,
		       image_version = CASE WHEN ? = '' THEN image_version ELSE ? END,
		       firecracker_version = CASE WHEN ? = '' THEN firecracker_version ELSE ? END,
		       vcpus = CASE WHEN ? > 0 THEN ? ELSE vcpus END,
		       memory_mib = CASE WHEN ? > 0 THEN ? ELSE memory_mib END,
		       disk_gib = CASE WHEN ? > 0 THEN ? ELSE disk_gib END,
		       state = ?, last_error = ?, updated_at = ?
		 WHERE id = ?`,
		o.IP, o.IP, o.MAC, o.MAC, o.ImageVersion, o.ImageVersion, o.FirecrackerVersion, o.FirecrackerVersion,
		o.VCPUs, o.VCPUs, o.MemoryMiB, o.MemoryMiB, o.DiskGiB, o.DiskGiB,
		o.State, o.LastError, fmtTime(time.Now()), o.ID)
	if err != nil {
		return nil, err
	}
	return s.GetVMInstance(ctx, o.ID)
}

// DeleteVMInstance 删一行；不存在返回 ErrNotFound。节点上的 VM 由调用方先经 vmd 删掉。
func (s *Store) DeleteVMInstance(ctx context.Context, id string) error {
	return s.execOneVM(ctx, id, `DELETE FROM vm_instances WHERE id = ?`, id)
}

func (s *Store) execOneVM(ctx context.Context, id, query string, args ...any) error {
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("更新 VM %s: %w", id, mapErr(err))
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("更新 VM %s: %w", id, err)
	} else if n == 0 {
		return ErrNotFound
	}
	return nil
}

// countNodeVMs 数一个节点上的 VM：本表的行与经它中转的主机行都算（任一在场都说明节点上还有东西）。
func (s *Store) countNodeVMs(ctx context.Context, nodeID int64) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `
		SELECT (SELECT COUNT(*) FROM vm_instances WHERE node_id = ?) + (SELECT COUNT(*) FROM agent_hosts WHERE via_host_id = ?)`,
		nodeID, nodeID).Scan(&n); err != nil {
		return 0, fmt.Errorf("数节点 %d 上的 VM: %w", nodeID, err)
	}
	return n, nil
}

// CountNodeVMs 是 countNodeVMs 的导出形态（解除纳管前的闸门）。
func (s *Store) CountNodeVMs(ctx context.Context, nodeID int64) (int, error) {
	return s.countNodeVMs(ctx, nodeID)
}

func scanVM(row interface{ Scan(...any) error }) (*VMInstance, error) {
	var (
		v         VMInstance
		autostart int64
		createdAt string
		updatedAt string
	)
	if err := row.Scan(&v.ID, &v.NodeID, &v.HostID, &v.WorkspaceID, &v.Name, &v.VCPUs, &v.MemoryMiB, &v.DiskGiB, &v.IP, &v.MAC,
		&v.ImageVersion, &v.FirecrackerVersion, &v.State, &v.LastError, &autostart, &v.KeyID, &createdAt, &updatedAt); err != nil {
		return nil, err
	}
	v.Autostart = autostart != 0
	t, err := parseTime(createdAt)
	if err != nil {
		return nil, fmt.Errorf("解析创建时刻: %w", err)
	}
	v.CreatedAt = t
	if t, err = parseTime(updatedAt); err != nil {
		return nil, fmt.Errorf("解析更新时刻: %w", err)
	}
	v.UpdatedAt = t
	return &v, nil
}

// ---- HTTP 路由（vm_http_routes，0070）----

// VMHTTPRoute 是 vm_http_routes 表的一行：域名 Host 发布到 VM 的 Port 端口。
type VMHTTPRoute struct {
	Host      string
	VMID      string
	Port      int
	CreatedAt time.Time
}

// ErrHTTPRouteTaken：域名已发布到另一台 VM。Owner 是那台 VM 的 id。
type ErrHTTPRouteTaken struct {
	Host  string
	Owner string
}

func (e *ErrHTTPRouteTaken) Error() string {
	return fmt.Sprintf("store: 域名 %s 已发布到 VM %s", e.Host, e.Owner)
}

// ListVMHTTPRoutes 列出 HTTP 路由；vmID 空列全部，否则只列那台 VM 的。按 VM、域名升序。
func (s *Store) ListVMHTTPRoutes(ctx context.Context, vmID string) ([]VMHTTPRoute, error) {
	q := `SELECT host, vm_id, port, created_at FROM vm_http_routes`
	var args []any
	if vmID != "" {
		q += ` WHERE vm_id = ?`
		args = append(args, vmID)
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY vm_id, host`, args...)
	if err != nil {
		return nil, fmt.Errorf("列出 HTTP 路由: %w", err)
	}
	defer rows.Close()
	out := []VMHTTPRoute{}
	for rows.Next() {
		var (
			r  VMHTTPRoute
			at string
		)
		if err := rows.Scan(&r.Host, &r.VMID, &r.Port, &at); err != nil {
			return nil, fmt.Errorf("列出 HTTP 路由: %w", err)
		}
		if r.CreatedAt, err = parseTime(at); err != nil {
			return nil, fmt.Errorf("解析 HTTP 路由的创建时刻: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("列出 HTTP 路由: %w", err)
	}
	return out, nil
}

// HTTPRouteOwner 是发布了 host 的 VM id；没有返回空串。
func (s *Store) HTTPRouteOwner(ctx context.Context, host string) (string, error) {
	var vmID string
	err := s.db.QueryRowContext(ctx, `SELECT vm_id FROM vm_http_routes WHERE host = ?`, host).Scan(&vmID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("查域名 %s: %w", host, err)
	}
	return vmID, nil
}

// ReplaceVMHTTPRoutes 在一个事务里整份替换一台 VM 的路由（入参由调用方先规范、去重）。域名已属另一台 VM 即
// *ErrHTTPRouteTaken，什么都不改；VM 行不存在返回 ErrNotFound。保留没变的行的创建时刻。
func (s *Store) ReplaceVMHTTPRoutes(ctx context.Context, vmID string, routes []VMHTTPRoute) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("替换 HTTP 路由: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // 提交之后的回滚是空操作
	var one int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM vm_instances WHERE id = ?`, vmID).Scan(&one); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return fmt.Errorf("替换 HTTP 路由: %w", err)
	}
	created := map[string]string{}
	rows, err := tx.QueryContext(ctx, `SELECT host, created_at FROM vm_http_routes WHERE vm_id = ?`, vmID)
	if err != nil {
		return fmt.Errorf("替换 HTTP 路由: %w", err)
	}
	for rows.Next() {
		var h, at string
		if err := rows.Scan(&h, &at); err != nil {
			rows.Close()
			return fmt.Errorf("替换 HTTP 路由: %w", err)
		}
		created[h] = at
	}
	rows.Close()
	if _, err := tx.ExecContext(ctx, `DELETE FROM vm_http_routes WHERE vm_id = ?`, vmID); err != nil {
		return fmt.Errorf("替换 HTTP 路由: %w", err)
	}
	now := fmtTime(time.Now())
	for _, r := range routes {
		var owner string
		switch err := tx.QueryRowContext(ctx, `SELECT vm_id FROM vm_http_routes WHERE host = ?`, r.Host).Scan(&owner); {
		case err == nil:
			return &ErrHTTPRouteTaken{Host: r.Host, Owner: owner}
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("替换 HTTP 路由: %w", err)
		}
		at := created[r.Host]
		if at == "" {
			at = now
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO vm_http_routes (host, vm_id, port, created_at) VALUES (?, ?, ?, ?)`, r.Host, vmID, r.Port, at); err != nil {
			return fmt.Errorf("替换 HTTP 路由: %w", mapErr(err))
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("替换 HTTP 路由: %w", err)
	}
	return nil
}
