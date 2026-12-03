package store

import (
	"testing"
	"time"
)

// 迁移 0068 在 0067 存量库上前向迁移：models 与 media_jobs 重建只放开 audio 种类，
// 行 ID、列值、来源 / 授权外键与 media_jobs 的两条索引原样保留；usage_hourly 的
// tts_chars 列存量取 0、参与 UPSERT 相加，且仍只有维度唯一索引。
func TestMigration0068AudioKindAndTTSChars(t *testing.T) {
	dir := t.TempDir()
	sealer := legacySealer(t, dir)
	sealed, err := sealer.sealKey("fake-ark-plan-migration-key")
	if err != nil {
		t.Fatal(err)
	}
	bucket := bucketOf(time.Date(2026, 9, 28, 3, 0, 0, 0, time.UTC))
	db := openLegacyDB(t, dir, 67)
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO upstreams (id,name,type,api_key_sealed,created_at,updated_at) VALUES (7,'plan','ark_plan',?,?,?)`, []any{sealed, legacyTS, legacyTS}},
		{`INSERT INTO models (id,name,kind,family,pricing,entry_openai,entry_responses,entry_anthropic,disabled,created_at,updated_at) VALUES (8,'seedream-kept','image','ark_image','{"ark_image_each":220000}',1,1,1,1,?,?)`, []any{legacyTS, legacyTS}},
		{`INSERT INTO model_sources (id,model_id,upstream_id,upstream_model_id,priority,created_at,updated_at) VALUES (9,8,7,'mapped',17,?,?)`, []any{legacyTS, legacyTS}},
		{`INSERT INTO api_keys (id,key_digest,created_at) VALUES (4,'fake-digest',?)`, []any{legacyTS}},
		{`INSERT INTO api_key_api_model_configs (key_id,restricted,revision,updated_at) VALUES (4,1,1,?)`, []any{legacyTS}},
		{`INSERT INTO api_key_api_models (key_id,model_id) VALUES (4,8)`, nil},
		{`INSERT INTO media_jobs (id,provider,account_id,kind,model,prompt,vendor_id,status,media_url,media_type,error,created_at,updated_at,
			key_id,key_display,media_file,thumb_file,finished_at,params,origin,owner,batch_id,backend,operation,inputs)
			VALUES ('job-1','ark_image',3,'image','seedream-kept','p','v-1','succeeded','https://x.invalid/a.png','image/png','',?,?,
			4,'sk_…wxyz','job-1.png','job-1.thumb.jpg',?,'{"size":"2K"}','studio','ws-1','b-1','ark_image','generate','[]')`, []any{legacyTS, legacyTS, legacyTS}},
		{`INSERT INTO usage_hourly (bucket_hour,key_id,key_display,model_name,upstream_name,entry,kind,requests,total_tokens,cost_micro,duration_ms_sum)
			VALUES (?,4,'sk_…wxyz','seedream-kept','plan','image','image',1,0,220000,900)`, []any{bucket}},
	} {
		if _, err := db.Exec(stmt.sql, stmt.args...); err != nil {
			t.Fatalf("写存量行: %v\n%s", err, stmt.sql)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	st, err := Open(dir)
	if err != nil {
		t.Fatalf("升级 Open: %v", err)
	}
	defer st.Close()
	ctx := t.Context()

	route, err := st.ResolveModelRoute(ctx, "seedream-kept")
	if err != nil {
		t.Fatal(err)
	}
	if m := route.Model; m.ID != 8 || m.Kind != ModelKindImage || m.Family != "ark_image" || !m.Disabled ||
		m.Pricing != `{"ark_image_each":220000}` || len(route.Candidates) != 1 {
		t.Fatalf("模型行失真: %+v", m)
	}
	if c := route.Candidates[0]; c.SourceID != 9 || c.Upstream.ID != 7 || c.Upstream.APIKey != "fake-ark-plan-migration-key" || c.UpstreamModelID != "mapped" {
		t.Fatalf("来源或凭据失真: %+v", c)
	}
	if scope, err := st.LookupKeyAPIModelScope(ctx, 4); err != nil || !scope.Allows(8) {
		t.Fatalf("授权外键丢失 (err=%v)", err)
	}
	var fkViolations int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM pragma_foreign_key_check`).Scan(&fkViolations); err != nil || fkViolations != 0 {
		t.Fatalf("外键检查: %d 处违例 (err=%v)", fkViolations, err)
	}

	var job struct{ kind, params, origin, owner, batch, backend, op, inputs, file, thumb, finished string }
	if err := st.db.QueryRow(`SELECT kind, params, origin, owner, batch_id, backend, operation, inputs, media_file, thumb_file, finished_at
		FROM media_jobs WHERE id = 'job-1'`).Scan(&job.kind, &job.params, &job.origin, &job.owner, &job.batch, &job.backend,
		&job.op, &job.inputs, &job.file, &job.thumb, &job.finished); err != nil {
		t.Fatalf("媒体任务行丢失: %v", err)
	}
	if job.kind != "image" || job.params != `{"size":"2K"}` || job.origin != "studio" || job.owner != "ws-1" || job.batch != "b-1" ||
		job.backend != "ark_image" || job.op != "generate" || job.inputs != "[]" || job.file != "job-1.png" ||
		job.thumb != "job-1.thumb.jpg" || job.finished != legacyTS {
		t.Errorf("媒体任务行列值失真: %+v", job)
	}
	var idx int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND tbl_name = 'media_jobs'
		AND name IN ('media_jobs_origin_created', 'media_jobs_key_created')`).Scan(&idx); err != nil || idx != 2 {
		t.Errorf("media_jobs 索引 = %d 条 (err=%v)，期望两条原样重建", idx, err)
	}

	// audio 放开，其他未知种类仍被 CHECK 拒绝。
	if m, err := st.CreateModel(ctx, "seed-tts-2.0", ModelKindAudio, ""); err != nil || m.Kind != ModelKindAudio {
		t.Errorf("建 audio 模型: %+v (err=%v)", m, err)
	}
	if _, err := st.CreateModel(ctx, "bad-kind", "music", ""); err == nil {
		t.Error("未知 kind 应被 CHECK 拒绝")
	}
	if _, err := st.db.Exec(`INSERT INTO media_jobs (id,provider,kind,model,status,created_at,updated_at)
		VALUES ('job-audio','ark_tts','audio','seed-tts-2.0','queued',?,?)`, legacyTS, legacyTS); err != nil {
		t.Errorf("media_jobs 应收 audio: %v", err)
	}
	if _, err := st.db.Exec(`INSERT INTO media_jobs (id,provider,kind,model,status,created_at,updated_at)
		VALUES ('job-bad','x','music','m','queued',?,?)`, legacyTS, legacyTS); err == nil {
		t.Error("media_jobs 未知 kind 应被 CHECK 拒绝")
	}

	// tts_chars：存量行取 0；同维度键连冲两次，字符数相加。
	rows, err := st.QueryUsageRange(ctx, bucket, bucket+1)
	if err != nil || len(rows) != 1 || rows[0].TTSChars != 0 || rows[0].CostMicro != 220000 {
		t.Fatalf("存量账本行: %+v (err=%v)", rows, err)
	}
	d := sampleDelta(bucket)
	d.ModelName, d.UpstreamName, d.Entry, d.Kind = "seed-tts-2.0", "plan", "tts", ModelKindAudio
	d.TTSChars = 12
	mustAdd(t, st, d, d)
	rows, err = st.QueryUsageRange(ctx, bucket, bucket+1)
	if err != nil || len(rows) != 2 {
		t.Fatalf("账本行数 = %d (err=%v)，期望 2", len(rows), err)
	}
	var tts *UsageRow
	for i := range rows {
		if rows[i].Entry == "tts" {
			tts = &rows[i]
		}
	}
	if tts == nil || tts.TTSChars != 24 || tts.Kind != ModelKindAudio || tts.Requests != 2*d.Requests {
		t.Errorf("tts_chars 未参与 DO UPDATE 相加: %+v", tts)
	}
	var n int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND tbl_name = 'usage_hourly'`).Scan(&n); err != nil || n != 1 {
		t.Errorf("usage_hourly 索引数 = %d (err=%v)，期望只有 idx_usage_hourly_dim", n, err)
	}
}
