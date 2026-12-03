package studio

// 创作工作空间的文件工具业务：路径、文件保护、图像读取与时间线。
// 工具清单、入参和分发在 internal/studiomcp；本包的装配在 mcp.go。
// 工具参数与输出不进日志（§15.1）。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/llm-net/llm-gate/firmware/internal/mcpserve"
	"github.com/llm-net/llm-gate/firmware/internal/mediagen"
	"github.com/llm-net/llm-gate/firmware/internal/store"
	"github.com/llm-net/llm-gate/firmware/internal/studiomcp"
)

const (
	// viewShortEdgeLow / High 是 view_image 交给模型的图像短边。
	viewShortEdgeLow  = 768
	viewShortEdgeHigh = 1536
	// viewJPEGQuality 是交给模型的图像（view_image 与生成结果预览）的 JPEG 质量。引擎
	// 每次请求都重发整段会话历史、图片也在其中，所以比目录缩略图的 85 低：768 短边的
	// 写实画面约小三分之一。
	viewJPEGQuality = 70
	// storeTextLimit 是写文件事件里留的内容头部上限。
	storeTextLimit = 16 << 10
)

// toolErr 把本包错误翻成给模型看的一句话。
func toolErr(err error) mcpserve.Result {
	var se *Error
	if errors.As(err, &se) {
		return mcpserve.TextResult(se.Msg, true)
	}
	return mcpserve.TextResult("the operation failed: "+err.Error(), true)
}

// list_files 一次最多回 listFilesDefault 项（limit 可调到 MaxListFiles）：目录大了整份列出来会
// 撑爆模型的上下文与工具输出上限。
const listFilesDefault = 200

func (s *session) listFiles(ctx context.Context, ws *store.Workspace, dir, kind string, limit int) mcpserve.Result {
	if dir = strings.Trim(strings.TrimSpace(dir), "/"); dir != "" && !ValidDir(dir) {
		return mcpserve.TextResult("dir must be one of agent, docs, media", true)
	}
	files, err := s.m.ListFiles(ctx, ws)
	if err != nil {
		return toolErr(err)
	}
	counts := map[string]int{}
	var matched []store.StudioFile
	for _, f := range files {
		d, _ := SplitPath(f.Name)
		counts[d]++
		if (kind != "" && f.Kind != kind) || (dir != "" && d != dir) {
			continue
		}
		matched = append(matched, f)
	}
	if limit <= 0 {
		limit = listFilesDefault
	}
	limit = min(limit, MaxListFiles)
	var b strings.Builder
	fmt.Fprintf(&b, "workspace: agent/ %d, docs/ %d, media/ %d file(s)", counts[DirAgent], counts[DirDocs], counts[DirMedia])
	if len(files) >= MaxListFiles {
		fmt.Fprintf(&b, " (only the newest %d are tracked)", MaxListFiles)
	}
	b.WriteString("\n")
	if len(matched) == 0 {
		b.WriteString("(no matching files)")
		return mcpserve.TextResult(b.String(), false)
	}
	shown := matched
	if len(shown) > limit {
		shown = shown[len(shown)-limit:]
		fmt.Fprintf(&b, "%d matching file(s), newest first; showing the newest %d (narrow with dir / kind, or raise limit):\n", len(matched), limit)
	} else {
		fmt.Fprintf(&b, "%d matching file(s), newest first:\n", len(matched))
	}
	for i := len(shown) - 1; i >= 0; i-- {
		f := shown[i]
		fmt.Fprintf(&b, "- %s (%s, %s", f.Name, f.Kind, humanSize(f.Bytes))
		if f.Width > 0 {
			fmt.Fprintf(&b, ", %dx%d", f.Width, f.Height)
		}
		fmt.Fprintf(&b, ", %s", f.Origin)
		if f.Provider != "" {
			fmt.Fprintf(&b, ", %s/%s", f.Provider, f.Model)
		}
		if params := paramsNote(f.Params); params != "" {
			fmt.Fprintf(&b, ", params: %s", params)
		}
		if from := inputsNote(f.Params); from != "" {
			fmt.Fprintf(&b, ", from: %s", from)
		}
		if p := excerpt(f.Prompt); p != "" {
			fmt.Fprintf(&b, ", prompt: %s", p)
		}
		b.WriteString(")\n")
	}
	return mcpserve.TextResult(b.String(), false)
}

// excerpt 是提示词的一行摘录（换行折成空格，至多 promptPromptRunes 个字符）。
func excerpt(prompt string) string {
	r := []rune(strings.ReplaceAll(strings.TrimSpace(prompt), "\n", " "))
	if len(r) > promptPromptRunes {
		r = append(r[:promptPromptRunes], '…')
	}
	return string(r)
}

// paramsNote 是附注参数快照里的生成参数（不含输入文件），写成 "k=v, k=v"；没有即空。
func paramsNote(params string) string {
	if params == "" {
		return ""
	}
	var p map[string]json.RawMessage
	if json.Unmarshal([]byte(params), &p) != nil {
		return ""
	}
	keys := make([]string, 0, len(p))
	for k := range p {
		if k != "inputs" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		v := string(p[k])
		var str string
		if json.Unmarshal(p[k], &str) == nil {
			v = str
		}
		parts = append(parts, k+"="+v)
	}
	return strings.Join(parts, ", ")
}

func (s *session) viewImage(ctx context.Context, ws *store.Workspace, name, detail string) mcpserve.Result {
	if FileKind(name) != store.StudioFileImage {
		return mcpserve.TextResult("not an image file (expected media/<name>.png|jpg|webp|gif): "+name, true)
	}
	// 设备解得开的图像整份读进来缩放（上限同缩略图源 thumbSourceLimit）；解不开的格式才受 8 MiB 原字节上限约束。
	raw, err := s.m.ReadFile(ctx, ws, name, thumbSourceLimit)
	if err != nil {
		return toolErr(err)
	}
	edge := viewShortEdgeLow
	if detail == "high" {
		edge = viewShortEdgeHigh
	}
	data, err := mediagen.MakeJPEG(bytes.NewReader(raw), edge, viewJPEGQuality)
	if err != nil {
		// 设备解不开的格式（WebP）：原字节直接交给模型（上限 8 MiB）。
		if len(raw) > MaxImageBytes {
			return mcpserve.TextResult(fmt.Sprintf("%s cannot be decoded on the device and exceeds the %d MiB limit for handing over raw bytes", name, MaxImageBytes>>20), true)
		}
		s.appendEvent(ctx, store.StudioEvent{RunID: s.currentRunID(), Kind: store.StudioEventTool, Title: studiomcp.ToolViewImage, Body: name})
		return mcpserve.Result{Content: []mcpserve.Content{mcpserve.Text(imageCaption(ctx, s, ws, name)), mcpserve.Image(raw, MimeFor(name))}}
	}
	s.appendEvent(ctx, store.StudioEvent{RunID: s.currentRunID(), Kind: store.StudioEventTool, Title: studiomcp.ToolViewImage, Body: name})
	return mcpserve.Result{Content: []mcpserve.Content{mcpserve.Text(imageCaption(ctx, s, ws, name)), mcpserve.Image(data, "image/jpeg")}}
}

// imageCaption 是随图像一起交给模型的一句元数据。
func imageCaption(ctx context.Context, s *session, ws *store.Workspace, name string) string {
	row, err := s.m.st.GetStudioFile(ctx, ws.ID, name)
	if err != nil {
		return name
	}
	cap := fmt.Sprintf("%s (%s", name, humanSize(row.Bytes))
	if row.Width > 0 {
		cap += fmt.Sprintf(", %dx%d", row.Width, row.Height)
	}
	cap += ", " + row.Origin
	if from := inputsNote(row.Params); from != "" {
		cap += ", from: " + from
	}
	if params := paramsNote(row.Params); params != "" {
		cap += ", params: " + params
	}
	if p := excerpt(row.Prompt); p != "" {
		cap += ", prompt: " + p
	}
	return cap + ")"
}

func (s *session) readText(ctx context.Context, ws *store.Workspace, name string) mcpserve.Result {
	if FileKind(name) != store.StudioFileText {
		return mcpserve.TextResult("not a text file: "+name, true)
	}
	data, err := s.m.ReadFile(ctx, ws, name, MaxTextBytes)
	if err != nil {
		return toolErr(err)
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return mcpserve.TextResult("the file is binary", true)
	}
	s.appendEvent(ctx, store.StudioEvent{RunID: s.currentRunID(), Kind: store.StudioEventTool, Title: studiomcp.ToolReadText, Body: name})
	if len(data) == 0 {
		return mcpserve.TextResult("(the file is empty)", false)
	}
	return mcpserve.TextResult(string(data), false)
}

func (s *session) writeText(ctx context.Context, ws *store.Workspace, name, content string, appendTo bool) mcpserve.Result {
	dir, _, err := ValidatePath(name)
	if err != nil {
		return toolErr(err)
	}
	if FileKind(name) != store.StudioFileText {
		return mcpserve.TextResult("write_text only writes text files (.md, .txt, .json, .csv, .srt …): "+name, true)
	}
	if !DirAllows(dir, store.StudioFileText) {
		return mcpserve.TextResult("text files go under agent/ (your own notes) or docs/ (deliverables), not "+dir+"/: "+name, true)
	}
	if len(content) > MaxTextBytes {
		return mcpserve.TextResult(fmt.Sprintf("content exceeds the %d KiB limit", MaxTextBytes>>10), true)
	}
	s.setActivity(nil, "写文件："+name)
	defer s.setActivity(nil, "")
	f, err := s.m.WriteText(ctx, ws, name, content, appendTo, FileMeta{Origin: store.StudioFileOriginAgent, ChatID: s.chatID, RunID: s.currentRunID()})
	if err != nil {
		return toolErr(err)
	}
	s.appendEvent(ctx, store.StudioEvent{RunID: s.currentRunID(), Kind: store.StudioEventFile, Title: name, Body: head(content, storeTextLimit),
		Meta: metaJSON(map[string]any{"action": "write", "bytes": f.Bytes, "append": appendTo})})
	return mcpserve.TextResult(fmt.Sprintf("wrote %s (%d bytes)", name, f.Bytes), false)
}

// WriteText 写一个文本文件（覆盖，或 appendTo 时接在末尾），读旧内容、上传保护与写入都在目录锁里完成
// （两条对话同时往一份记录里追加不会丢内容）。管理员上传的文件不覆盖、可追加（追加后仍算上传的），
// 项目说明 agent/PROJECT.md 除外：它归智能体维护，管理员上传替换过也照样由智能体更新。错误说明是给
// 模型看的。
func (m *Manager) WriteText(ctx context.Context, ws *store.Workspace, p, content string, appendTo bool, meta FileMeta) (*store.StudioFile, error) {
	if _, _, err := ValidatePath(p); err != nil {
		return nil, err
	}
	st, err := m.storage(ws)
	if err != nil {
		return nil, err
	}
	mu := m.lockFS(ws.ID)
	defer mu.Unlock()
	if row, err := m.st.GetStudioFile(ctx, ws.ID, p); err == nil && row.Origin == store.StudioFileOriginUpload && p != BriefFileName {
		if !appendTo {
			return nil, &Error{Code: CodeFileInvalid, Msg: "refusing to overwrite a file uploaded by the administrator: " + p + " (write a new file instead, or append to it)"}
		}
		meta.Origin = store.StudioFileOriginUpload
	}
	full := content
	if appendTo {
		prev, err := m.ReadFile(ctx, ws, p, MaxTextBytes)
		if err != nil && !isFileNotFound(err) {
			return nil, err
		}
		if len(prev) > 0 && !bytes.HasSuffix(prev, []byte("\n")) {
			prev = append(prev, '\n')
		}
		full = string(prev) + content
		if len(full) > MaxTextBytes {
			return nil, &Error{Code: CodeFileTooLarge, Msg: fmt.Sprintf("the file would exceed the %d KiB limit", MaxTextBytes>>10)}
		}
	}
	f, _, err := m.saveLocked(ctx, ws, st, p, strings.NewReader(full), MaxTextBytes, meta)
	return f, err
}

func (s *session) deleteFile(ctx context.Context, ws *store.Workspace, name string) mcpserve.Result {
	if _, _, err := ValidatePath(name); err != nil {
		return toolErr(err)
	}
	if row, err := s.m.st.GetStudioFile(ctx, ws.ID, name); err == nil && row.Origin == store.StudioFileOriginUpload {
		return mcpserve.TextResult("refusing to delete a file uploaded by the administrator: "+name, true)
	}
	if err := s.m.DeleteFile(ctx, ws, name); err != nil {
		return toolErr(err)
	}
	s.appendEvent(ctx, store.StudioEvent{RunID: s.currentRunID(), Kind: store.StudioEventFile, Title: name, Meta: metaJSON(map[string]any{"action": "delete"})})
	return mcpserve.TextResult("deleted "+name, false)
}

func (s *session) renameFile(ctx context.Context, ws *store.Workspace, from, to string) mcpserve.Result {
	if err := s.m.RenameFile(ctx, ws, from, to); err != nil {
		return toolErr(err)
	}
	s.appendEvent(ctx, store.StudioEvent{RunID: s.currentRunID(), Kind: store.StudioEventFile, Title: to, Meta: metaJSON(map[string]any{"action": "rename", "from": from})})
	return mcpserve.TextResult(fmt.Sprintf("renamed %s to %s", from, to), false)
}

// inputRoles 是生成输入的角色在说明里的顺序。
var inputRoles = []string{"first_frame", "last_frame", "reference_images", "source_video"}

// inputsNote 从附注的参数快照（paramsJSON）里取生成时按角色用到的输入文件，写成给模型看的一句
// （如 "first_frame media/a.png; reference_images media/b.png, media/c.png"）；没有即空。
func inputsNote(params string) string {
	if !strings.Contains(params, `"inputs"`) {
		return ""
	}
	var p struct {
		Inputs map[string]json.RawMessage `json:"inputs"`
	}
	if json.Unmarshal([]byte(params), &p) != nil || len(p.Inputs) == 0 {
		return ""
	}
	var parts []string
	for _, role := range inputRoles {
		raw, ok := p.Inputs[role]
		if !ok {
			continue
		}
		var one string
		var many []string
		switch {
		case json.Unmarshal(raw, &one) == nil && one != "":
			parts = append(parts, role+" "+one)
		case json.Unmarshal(raw, &many) == nil && len(many) > 0:
			parts = append(parts, role+" "+strings.Join(many, ", "))
		}
	}
	return strings.Join(parts, "; ")
}

// head 保留开头 n 字节（按 UTF-8 边界）。
func head(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := s[:n]
	for i := len(cut) - 1; i >= 0 && i > len(cut)-4; i-- {
		if cut[i]&0xC0 != 0x80 {
			cut = cut[:i]
			break
		}
	}
	return cut + "\n…(rest truncated)"
}
