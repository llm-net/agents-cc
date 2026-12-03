-- 0067_project_workspaces: 工作空间类型词汇表加入 project（项目工作空间）。
--   project 项目工作空间：形态与开发工作空间相同（工作节点上的目录，可选克隆仓库），另有任务编排
--           （internal/devtask：主对话、编排、执行与审查对话，0066 的 devtask_* 表与 devchat_chats.role）。
--   dev     开发工作空间只有文件、Git、终端与普通对话，没有任务编排。
--
-- migrate:foreign_keys=off
-- SQLite 不能改既有表的 CHECK，按 0057 的路径重建：新表临时名建立 → 数据按列拷贝 → DROP 旧表 → RENAME
-- 顶替。studio_* / devchat_* / devtask_* 等子表的 REFERENCES workspaces 字面原样保留，DROP→RENAME 之后
-- 自然指向新表，行里的 id 按原值拷贝，引用无损；索引随旧表删除，在新表上按原定义重建。
CREATE TABLE workspaces_new (
    id            TEXT PRIMARY KEY,
    kind          TEXT NOT NULL DEFAULT 'dev' CHECK (kind IN ('dev', 'studio', 'project')),
    host_id       INTEGER REFERENCES agent_hosts(id) ON DELETE CASCADE,
    name          TEXT NOT NULL,
    path          TEXT NOT NULL,
    repo_url      TEXT NOT NULL DEFAULT '',
    branch        TEXT NOT NULL DEFAULT '',
    credential_id TEXT REFERENCES credentials(id) ON DELETE SET NULL,
    created_at    TEXT NOT NULL,
    updated_at    TEXT NOT NULL,
    template      TEXT NOT NULL DEFAULT ''
);
INSERT INTO workspaces_new (id, kind, host_id, name, path, repo_url, branch, credential_id, created_at, updated_at, template)
  SELECT id, kind, host_id, name, path, repo_url, branch, credential_id, created_at, updated_at, template FROM workspaces;
DROP TABLE workspaces;
ALTER TABLE workspaces_new RENAME TO workspaces;
CREATE INDEX workspaces_host ON workspaces (host_id, id);
CREATE UNIQUE INDEX workspaces_host_name ON workspaces (host_id, name) WHERE host_id IS NOT NULL;
CREATE UNIQUE INDEX workspaces_studio_name ON workspaces (name) WHERE host_id IS NULL;
