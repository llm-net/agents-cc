-- 0069_workspace_host: 工作空间独占一台主机（直连工作节点，或 Firecracker 节点上为它新起的 microVM）。
--   agent_hosts   类型词汇表加入 vm_node（Firecracker 节点：装守护进程 llmgate-vmd，只负责跑 VM，自己没有工作空间、
--                 gate 与开发工具）；加 via_host_id（非空 = 这台主机是那个节点上的 VM，连接经节点 SSH 中转）。
--                 连接三元组的唯一约束换成含 via_host_id 的表达式唯一索引：两个节点下的 VM 可能用同一个私网 IP。
--   workspaces    加 layout（dir = 存量，~/workspaces/<name>；host = 新布局，工作空间根固定为 ~/workspace，一台主机
--                 只有这一个工作空间）、git_auth（host / deploy_key / token）、git_deploy_pub（deploy key 公钥，只作
--                 展示）与 key_id（工作空间的专属 Key，0 = 没有；非外键，同 agent_host_chats.key_id）。
--   vm_instances  设备记着的 VM：所属节点、登记成的主机行、为哪个工作空间而建、规格、网络与版本、最近一次读到的状态。
--
-- migrate:foreign_keys=off
-- SQLite 不能改既有表的 CHECK 与约束，agent_hosts 按 0057 的路径重建：新表临时名建立 → 数据按列拷贝 → DROP 旧表 →
-- RENAME 顶替。子表（agent_host_profiles / chats / runs / events、workspaces …）的 REFERENCES agent_hosts 字面原样
-- 保留，DROP→RENAME 之后自然指向新表；新表自己的 via_host_id 同样写 REFERENCES agent_hosts，RENAME 之后指向自身。
-- 行里的 id 按原值拷贝，引用无损。workspaces 只加列（CHECK 随列新增，存量行取缺省值，满足约束）。
CREATE TABLE agent_hosts_new (
    id              INTEGER PRIMARY KEY,
    name            TEXT NOT NULL DEFAULT '',
    address         TEXT NOT NULL,
    port            INTEGER NOT NULL,
    username        TEXT NOT NULL,
    host_key        TEXT NOT NULL DEFAULT '',
    key_fingerprint TEXT NOT NULL DEFAULT '',
    sudo_nopasswd   INTEGER NOT NULL DEFAULT 0,
    system          TEXT NOT NULL DEFAULT '',
    status          TEXT NOT NULL CHECK (status IN ('ready', 'error')),
    last_error      TEXT NOT NULL DEFAULT '',
    last_checked_at TEXT,
    created_at      TEXT NOT NULL,
    updated_at      TEXT NOT NULL,
    devd_version    TEXT NOT NULL DEFAULT '',
    devd_home       TEXT NOT NULL DEFAULT '',
    devd_tmux       INTEGER NOT NULL DEFAULT 0,
    devd_status     TEXT NOT NULL DEFAULT '' CHECK (devd_status IN ('', 'ready', 'error')),
    devd_last_error TEXT NOT NULL DEFAULT '',
    devd_checked_at TEXT,
    kind            TEXT NOT NULL DEFAULT 'worker' CHECK (kind IN ('managed', 'worker', 'model_service', 'vm_node')),
    via_host_id     INTEGER REFERENCES agent_hosts(id)
);
INSERT INTO agent_hosts_new (id, name, address, port, username, host_key, key_fingerprint, sudo_nopasswd, system,
    status, last_error, last_checked_at, created_at, updated_at,
    devd_version, devd_home, devd_tmux, devd_status, devd_last_error, devd_checked_at, kind)
  SELECT id, name, address, port, username, host_key, key_fingerprint, sudo_nopasswd, system,
    status, last_error, last_checked_at, created_at, updated_at,
    devd_version, devd_home, devd_tmux, devd_status, devd_last_error, devd_checked_at, kind
  FROM agent_hosts;
DROP TABLE agent_hosts;
ALTER TABLE agent_hosts_new RENAME TO agent_hosts;
CREATE UNIQUE INDEX agent_hosts_conn ON agent_hosts (IFNULL(via_host_id, 0), username, address, port);
CREATE INDEX agent_hosts_via ON agent_hosts (via_host_id) WHERE via_host_id IS NOT NULL;

ALTER TABLE workspaces ADD COLUMN layout TEXT NOT NULL DEFAULT 'dir' CHECK (layout IN ('dir', 'host'));
ALTER TABLE workspaces ADD COLUMN git_auth TEXT NOT NULL DEFAULT 'host' CHECK (git_auth IN ('host', 'deploy_key', 'token'));
ALTER TABLE workspaces ADD COLUMN git_deploy_pub TEXT NOT NULL DEFAULT '';
ALTER TABLE workspaces ADD COLUMN key_id INTEGER NOT NULL DEFAULT 0;
-- 新布局的工作空间独占主机：同一台主机上至多一个 layout = host 的行（存量 dir 行另由写入时的「主机上没有任何工作空间」
-- 判据拦住，见 store.CreateWorkspace）。
CREATE UNIQUE INDEX workspaces_host_layout ON workspaces (host_id) WHERE layout = 'host' AND host_id IS NOT NULL;

-- VM 的设备侧记录。id 是设备生成的 8 位短 id（节点上的单元名 llmgate-vm@<id>、tap 名 lgvm<id> 都用它）；
-- node_id 不级联：节点上还有 VM 时解除纳管被拒（node_has_vms）；host_id 在预置纳管之后才有，主机行删掉即置空；
-- workspace_id 是为之而建的工作空间 id（建立任务先占下 id，工作空间行在最后一步才写），不是外键；key_id 是建立任务
-- 为它建的专属 Key（非外键）：设备重启后放弃中断的任务时据此归档。
CREATE TABLE vm_instances (
    id                  TEXT PRIMARY KEY,
    node_id             INTEGER NOT NULL REFERENCES agent_hosts(id),
    host_id             INTEGER REFERENCES agent_hosts(id) ON DELETE SET NULL,
    workspace_id        TEXT NOT NULL DEFAULT '',
    name                TEXT NOT NULL DEFAULT '',
    vcpus               INTEGER NOT NULL,
    memory_mib          INTEGER NOT NULL,
    disk_gib            INTEGER NOT NULL,
    ip                  TEXT NOT NULL DEFAULT '',
    mac                 TEXT NOT NULL DEFAULT '',
    image_version       TEXT NOT NULL DEFAULT '',
    firecracker_version TEXT NOT NULL DEFAULT '',
    state               TEXT NOT NULL DEFAULT 'creating'
                        CHECK (state IN ('creating', 'starting', 'running', 'stopping', 'stopped', 'failed', 'unknown')),
    last_error          TEXT NOT NULL DEFAULT '',
    autostart           INTEGER NOT NULL DEFAULT 1,
    key_id              INTEGER NOT NULL DEFAULT 0,
    created_at          TEXT NOT NULL,
    updated_at          TEXT NOT NULL
);
CREATE INDEX vm_instances_node ON vm_instances (node_id, id);
CREATE UNIQUE INDEX vm_instances_host ON vm_instances (host_id) WHERE host_id IS NOT NULL;
CREATE INDEX vm_instances_workspace ON vm_instances (workspace_id);
