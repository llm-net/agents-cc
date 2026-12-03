-- 0066_devtask: 开发工作空间之上的任务编排（internal/devtask，docs/firmware/devtask.md）。
--   devchat_chats 加列  role（free / main / orchestrator / executor / reviewer）、task_id（执行 / 审查对话所属
--                       的任务）、dir（CLI 的 cwd，空 = 工作空间目录；执行对话是任务的 worktree）、
--                       profile_id（拉起所用的配置）。主对话与编排对话每空间恒一个。
--   devchat_inbox       主对话与编排对话的收件箱：用户消息与内核投来的决策包 / 通知，空闲时一轮取走全部。
--   devtask_settings    每空间一行：准备 / 检查命令、检查超时、推送策略、并发上限、返修轮次上限。
--   devtask_profiles    主 / 编排 / 执行 / 审查配置：工具、启动方式、模型、思考强度、描述。
--   devtask_backlog     需求池（主对话经工具维护）。
--   devtask_tasks       任务与状态机；devtask_events 是任务时间线。
-- 全部随工作空间级联删除；任务书、报告、审查结论、检查输出是产品数据，不进日志。
ALTER TABLE devchat_chats ADD COLUMN role TEXT NOT NULL DEFAULT 'free'
    CHECK (role IN ('free', 'main', 'orchestrator', 'executor', 'reviewer'));
ALTER TABLE devchat_chats ADD COLUMN task_id TEXT NOT NULL DEFAULT '';
ALTER TABLE devchat_chats ADD COLUMN dir TEXT NOT NULL DEFAULT '';
ALTER TABLE devchat_chats ADD COLUMN profile_id TEXT NOT NULL DEFAULT '';
CREATE UNIQUE INDEX devchat_chats_role ON devchat_chats (workspace_id, role) WHERE role IN ('main', 'orchestrator');
CREATE INDEX devchat_chats_task ON devchat_chats (task_id) WHERE task_id <> '';

CREATE TABLE devchat_inbox (
    id          INTEGER PRIMARY KEY,
    chat_id     TEXT NOT NULL REFERENCES devchat_chats(id) ON DELETE CASCADE,
    source      TEXT NOT NULL CHECK (source IN ('user', 'system')),
    category    TEXT NOT NULL CHECK (category IN ('decision', 'info')),
    kind        TEXT NOT NULL DEFAULT '',
    task_id     TEXT NOT NULL DEFAULT '',
    body        TEXT NOT NULL DEFAULT '',
    meta        TEXT NOT NULL DEFAULT '',
    created_at  TEXT NOT NULL,
    updated_at  TEXT NOT NULL,
    taken_at    TEXT
);
CREATE INDEX devchat_inbox_chat ON devchat_inbox (chat_id, id);

CREATE TABLE devtask_settings (
    workspace_id   TEXT PRIMARY KEY REFERENCES workspaces(id) ON DELETE CASCADE,
    prepare_cmd    TEXT NOT NULL DEFAULT '',
    check_cmd      TEXT NOT NULL DEFAULT '',
    check_timeout  INTEGER NOT NULL DEFAULT 900,
    push_policy    TEXT NOT NULL DEFAULT 'confirm' CHECK (push_policy IN ('auto', 'confirm')),
    max_running    INTEGER NOT NULL DEFAULT 2 CHECK (max_running BETWEEN 1 AND 8),
    max_fix_rounds INTEGER NOT NULL DEFAULT 3 CHECK (max_fix_rounds BETWEEN 0 AND 10),
    updated_at     TEXT NOT NULL
);

CREATE TABLE devtask_profiles (
    id           TEXT PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    name         TEXT NOT NULL,
    role         TEXT NOT NULL CHECK (role IN ('main', 'orchestrator', 'executor', 'reviewer')),
    tool         TEXT NOT NULL,
    via_gate     INTEGER NOT NULL DEFAULT 1,
    model        TEXT NOT NULL DEFAULT '',
    effort       TEXT NOT NULL DEFAULT '',
    description  TEXT NOT NULL DEFAULT '',
    enabled      INTEGER NOT NULL DEFAULT 1,
    sort         INTEGER NOT NULL DEFAULT 0,
    created_at   TEXT NOT NULL,
    updated_at   TEXT NOT NULL
);
CREATE INDEX devtask_profiles_workspace ON devtask_profiles (workspace_id, role, sort);
CREATE UNIQUE INDEX devtask_profiles_role ON devtask_profiles (workspace_id, role) WHERE role IN ('main', 'orchestrator', 'reviewer');

CREATE TABLE devtask_backlog (
    id           INTEGER PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    kind         TEXT NOT NULL CHECK (kind IN ('feature', 'change', 'bugfix', 'question', 'chore')),
    status       TEXT NOT NULL CHECK (status IN ('collecting', 'ready', 'tasked', 'closed')),
    title        TEXT NOT NULL,
    body         TEXT NOT NULL DEFAULT '',
    source       TEXT NOT NULL DEFAULT '',
    created_at   TEXT NOT NULL,
    updated_at   TEXT NOT NULL
);
CREATE INDEX devtask_backlog_workspace ON devtask_backlog (workspace_id, status, id);

CREATE TABLE devtask_tasks (
    id               TEXT PRIMARY KEY,
    workspace_id     TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    seq              INTEGER NOT NULL,
    kind             TEXT NOT NULL CHECK (kind IN ('feature', 'change', 'bugfix', 'research', 'chore')),
    title            TEXT NOT NULL,
    spec             TEXT NOT NULL DEFAULT '',
    scope            TEXT NOT NULL DEFAULT '[]',
    forbidden        TEXT NOT NULL DEFAULT '[]',
    priority         INTEGER NOT NULL DEFAULT 0,
    depends_on       TEXT NOT NULL DEFAULT '[]',
    backlog_ids      TEXT NOT NULL DEFAULT '[]',
    status           TEXT NOT NULL CHECK (status IN ('ready', 'queued', 'running', 'verifying', 'deciding', 'fixing',
                         'committing', 'approving', 'merging', 'blocked', 'paused', 'done', 'cancelled')),
    decision         TEXT NOT NULL DEFAULT '',
    paused_from      TEXT NOT NULL DEFAULT '',
    profile_id       TEXT NOT NULL DEFAULT '',
    extra            TEXT NOT NULL DEFAULT '',
    feedback         TEXT NOT NULL DEFAULT '',
    executor_chat_id TEXT NOT NULL DEFAULT '',
    reviewer_chat_id TEXT NOT NULL DEFAULT '',
    base_branch      TEXT NOT NULL DEFAULT '',
    branch           TEXT NOT NULL DEFAULT '',
    worktree         TEXT NOT NULL DEFAULT '',
    base_commit      TEXT NOT NULL DEFAULT '',
    head_commit      TEXT NOT NULL DEFAULT '',
    merge_commit     TEXT NOT NULL DEFAULT '',
    rounds           INTEGER NOT NULL DEFAULT 0,
    report           TEXT NOT NULL DEFAULT '',
    checks           TEXT NOT NULL DEFAULT '',
    review           TEXT NOT NULL DEFAULT '',
    commit_message   TEXT NOT NULL DEFAULT '',
    approved         INTEGER NOT NULL DEFAULT 0,
    reason           TEXT NOT NULL DEFAULT '',
    created_by       TEXT NOT NULL DEFAULT 'main' CHECK (created_by IN ('main', 'user')),
    created_at       TEXT NOT NULL,
    updated_at       TEXT NOT NULL,
    started_at       TEXT,
    finished_at      TEXT,
    UNIQUE (workspace_id, seq)
);
CREATE INDEX devtask_tasks_status ON devtask_tasks (workspace_id, status);

CREATE TABLE devtask_events (
    id       INTEGER PRIMARY KEY,
    task_id  TEXT NOT NULL REFERENCES devtask_tasks(id) ON DELETE CASCADE,
    at       TEXT NOT NULL,
    kind     TEXT NOT NULL,
    actor    TEXT NOT NULL DEFAULT '',
    body     TEXT NOT NULL DEFAULT '',
    meta     TEXT NOT NULL DEFAULT ''
);
CREATE INDEX devtask_events_task ON devtask_events (task_id, id);
