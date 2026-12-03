-- 语音合成（火山方舟 语音合成协议面 ark_tts）：模型与媒体生成记录放开 audio 种类，
-- 账本补一列计费字符数。两张表只改 kind 的 CHECK，保留所有 ID、列值与索引；
-- models 的来源与授权外键随 foreign_keys=off 重建保持不变。
-- migrate:foreign_keys=off

CREATE TABLE models_new (
 id INTEGER PRIMARY KEY,
 name TEXT NOT NULL UNIQUE,
 disabled INTEGER NOT NULL DEFAULT 0,
 created_at TEXT NOT NULL,
 updated_at TEXT NOT NULL,
 kind TEXT NOT NULL DEFAULT 'text' CHECK (kind IN ('text', 'video', 'image', 'systemone', 'audio')),
 pricing TEXT NOT NULL DEFAULT '',
 entry_openai INTEGER NOT NULL DEFAULT 1,
 entry_anthropic INTEGER NOT NULL DEFAULT 1,
 family TEXT NOT NULL DEFAULT '',
 entry_responses INTEGER NOT NULL DEFAULT 1
);
INSERT INTO models_new (id, name, disabled, created_at, updated_at, kind, pricing, entry_openai, entry_anthropic, family, entry_responses)
 SELECT id, name, disabled, created_at, updated_at, kind, pricing, entry_openai, entry_anthropic, family, entry_responses FROM models;
DROP TABLE models;
ALTER TABLE models_new RENAME TO models;

CREATE TABLE media_jobs_new (
 id TEXT PRIMARY KEY,
 provider TEXT NOT NULL,
 account_id INTEGER NOT NULL DEFAULT 0,
 kind TEXT NOT NULL CHECK (kind IN ('image', 'video', 'audio')),
 model TEXT NOT NULL,
 prompt TEXT NOT NULL DEFAULT '',
 vendor_id TEXT NOT NULL DEFAULT '',
 status TEXT NOT NULL,
 media_url TEXT NOT NULL DEFAULT '',
 media_type TEXT NOT NULL DEFAULT '',
 error TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL,
 updated_at TEXT NOT NULL,
 key_id INTEGER NOT NULL DEFAULT 0,
 key_display TEXT NOT NULL DEFAULT '',
 media_file TEXT NOT NULL DEFAULT '',
 thumb_file TEXT NOT NULL DEFAULT '',
 finished_at TEXT NOT NULL DEFAULT '',
 params TEXT NOT NULL DEFAULT '',
 origin TEXT NOT NULL DEFAULT 'page',
 owner TEXT NOT NULL DEFAULT '',
 batch_id TEXT NOT NULL DEFAULT '',
 backend TEXT NOT NULL DEFAULT '',
 operation TEXT NOT NULL DEFAULT '',
 inputs TEXT NOT NULL DEFAULT ''
);
INSERT INTO media_jobs_new (id, provider, account_id, kind, model, prompt, vendor_id, status, media_url, media_type, error,
                            created_at, updated_at, key_id, key_display, media_file, thumb_file, finished_at, params,
                            origin, owner, batch_id, backend, operation, inputs)
 SELECT id, provider, account_id, kind, model, prompt, vendor_id, status, media_url, media_type, error,
        created_at, updated_at, key_id, key_display, media_file, thumb_file, finished_at, params,
        origin, owner, batch_id, backend, operation, inputs FROM media_jobs;
DROP TABLE media_jobs;
ALTER TABLE media_jobs_new RENAME TO media_jobs;
CREATE INDEX media_jobs_origin_created ON media_jobs(origin, created_at DESC);
CREATE INDEX media_jobs_key_created ON media_jobs(key_id, created_at DESC);

-- 与 0041 同形：只读出来显示的量列，不建索引；存量行取 0。
ALTER TABLE usage_hourly ADD COLUMN tts_chars INTEGER NOT NULL DEFAULT 0;
