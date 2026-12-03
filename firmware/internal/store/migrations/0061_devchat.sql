-- 0061_devchat: 开发工作空间的对话（internal/devchat），与创作工作空间的 studio_* 各自独立。
--   devchat_chats   对话：工具（claude / codex / grok）、启动方式（经 gate / 直接）、节点上 CLI 自己的
--                   会话 id（会话本体落在节点上，续接与终端里 resume 都靠它）；随工作空间级联删除。
--   devchat_events  时间线：设备上的显示缓存（指令、回复、推理、命令、文件、工具、一轮的结局、
--                   会话起止）；删对话连带删除，节点上的会话不动。
CREATE TABLE devchat_chats (
    id           TEXT PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    tool         TEXT NOT NULL,
    via_gate     INTEGER NOT NULL DEFAULT 1,
    title        TEXT NOT NULL DEFAULT '',
    session_id   TEXT NOT NULL DEFAULT '',
    created_at   TEXT NOT NULL,
    updated_at   TEXT NOT NULL,
    archived_at  TEXT
);
CREATE INDEX devchat_chats_workspace ON devchat_chats (workspace_id, updated_at);

CREATE TABLE devchat_events (
    id          INTEGER PRIMARY KEY,
    chat_id     TEXT NOT NULL REFERENCES devchat_chats(id) ON DELETE CASCADE,
    at          TEXT NOT NULL,
    kind        TEXT NOT NULL,
    title       TEXT NOT NULL DEFAULT '',
    body        TEXT NOT NULL DEFAULT '',
    meta        TEXT NOT NULL DEFAULT ''
);
CREATE INDEX devchat_events_chat ON devchat_events (chat_id, id);
