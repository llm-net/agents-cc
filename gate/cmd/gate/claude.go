package main

// claude.go 是 Claude Code 适配器的程序与凭据部分。
//
// Claude Code 在一台电脑上只有一份：官方 native 安装的位置——入口 ~/.local/bin/claude，
// 指向 <数据目录>/claude/versions/<版本>（数据目录缺省 ~/.local/share，随 XDG_DATA_HOME）。
// 已有任何安装 gate 只关联；缺失时 gate 按同一布局安装：把按官方 manifest 校验过的
// 二进制放进 versions/<版本>，再由它自己执行 `claude install <版本>` 建立入口并记下安装
// 方式（版本文件已就位时该命令不联网；指向 versions/ 的旧入口先移开，失败放回）。
// `gate claude update` 走同一条路，效果与 `claude update` 相同（新版本进 versions/、
// 入口改指新版本），只是官方地址不可达时改从设备 /claude-helper/cli/* 取同一份字节；
// 非 native 安装（npm、Homebrew 等）交给它自己的 `claude update`。
//
// 直接运行 claude 使用使用者自己的配置与登录态。gate claude 不设独立配置目录，只在
// 启动命令行最前面叠一层 --settings JSON：设备地址、模型映射、清空其他凭据来源，Key 由
// apiKeyHelper 回调 `gate __claude-key` 在运行时取得——不进 argv、环境变量或任何文件。
// 命令行设置层高于用户与项目设置，它们无法把请求改道或换掉凭据。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// claudeKeyHelperCommand 是 apiKeyHelper 回调的内部子命令：向 stdout 输出已保存的 Key。
const claudeKeyHelperCommand = "__claude-key"

const claudeOfficialInstallTimeout = 5 * time.Minute

// claudeClearedEnv 在 gate 的命令行设置层里置空：空串即未设置（真机验证），用户或项目
// 设置里的其他凭据、自定义请求头与第三方云切换都不能带进设备会话。
var claudeClearedEnv = []string{
	"ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_CUSTOM_HEADERS",
	"ANTHROPIC_SMALL_FAST_MODEL", "CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY",
}

func claudeHomeDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("定位用户主目录: %w", err)
	}
	return home, nil
}

// claudeOfficialEntry 是官方 native 安装的命令入口。
func claudeOfficialEntry() (string, error) {
	home, err := claudeHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "bin", toolBinaryName("claude")), nil
}

// claudeVersionsDir 是官方 native 安装存放各版本程序的目录。
func claudeVersionsDir() (string, error) {
	if runtime.GOOS != "windows" {
		if xdg := os.Getenv("XDG_DATA_HOME"); filepath.IsAbs(xdg) {
			return filepath.Join(xdg, "claude", "versions"), nil
		}
	}
	home, err := claudeHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "share", "claude", "versions"), nil
}

// claudeUserConfigDir 是使用者自己的 Claude Code 配置目录。
func claudeUserConfigDir() (string, error) {
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		return filepath.Abs(dir)
	}
	home, err := claudeHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".claude"), nil
}

func sameFile(a, b string) bool {
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	if errA != nil || errB != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return ra == rb
}

// isLegacyClaude 报告 path 是否为旧版 gate 在配置目录里的受管副本。
func (a *app) isLegacyClaude(path string) bool {
	return path != "" && filepath.Clean(path) == filepath.Clean(a.managedBinaryPath("claude"))
}

// isNativeClaude 报告 path 是否解析到官方 native 安装的版本目录。
func isNativeClaude(path string) bool {
	dir, err := claudeVersionsDir()
	if err != nil {
		return false
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	if d, err := filepath.EvalSymlinks(dir); err == nil {
		dir = d
	}
	return filepath.Dir(resolved) == dir
}

// claudeVersionOf 取 `claude --version` 首行的版本号（形如 `2.1.282 (Claude Code)`）。
func claudeVersionOf(line string) string {
	fields := strings.Fields(line)
	for _, f := range fields {
		if claudeVersionRE.MatchString(f) {
			return f
		}
	}
	return ""
}

// installClaudeNative 把最新官方版本装进官方 native 布局并返回命令入口。current 非空且
// 已是该版本时不下载，只确认入口。
func (a *app) installClaudeNative(current string) (string, error) {
	platform, err := currentClaudePlatform()
	if err != nil {
		return "", err
	}
	src := a.claudeOrigins()
	a.printf("正在从%s读取 Claude Code 官方 release…\n", src.label())
	latest, err := src.get("latest", 4096)
	if err != nil {
		return "", fmt.Errorf("读取 Claude Code 最新版本: %w", err)
	}
	version := strings.TrimSpace(string(latest))
	if !claudeVersionRE.MatchString(version) {
		return "", errors.New("取回的 Claude Code 版本形态未知")
	}
	entry, err := claudeOfficialEntry()
	if err != nil {
		return "", err
	}
	if current != "" && claudeVersionOf(detectVersionWithEnv(current, installerEnv())) == version &&
		claudeVersionOf(detectVersionWithEnv(entry, installerEnv())) == version {
		a.printf("Claude Code %s 已是最新版本。\n", version)
		return entry, nil
	}
	manifestBody, err := src.get(version+"/manifest.json", 2<<20)
	if err != nil {
		return "", fmt.Errorf("读取 Claude Code release manifest: %w", err)
	}
	var manifest claudeReleaseManifest
	if err := json.Unmarshal(manifestBody, &manifest); err != nil {
		return "", fmt.Errorf("解析 Claude Code release manifest: %w", err)
	}
	if manifest.Version != version {
		return "", errors.New("Claude Code release manifest 版本不匹配")
	}
	release, ok := manifest.Platforms[platform]
	if !ok {
		return "", fmt.Errorf("Claude Code release 没有 %s 平台", platform)
	}
	wantBinary := "claude"
	if strings.HasPrefix(platform, "win32-") {
		wantBinary = "claude.exe"
	}
	if release.Binary != wantBinary || !claudeChecksumRE.MatchString(release.Checksum) ||
		release.Size <= 0 || release.Size > claudeCLIMaxBytes {
		return "", errors.New("Claude Code release manifest 的平台条目无效")
	}
	dir, err := claudeVersionsDir()
	if err != nil {
		return "", err
	}
	staged, err := a.stageClaudeBinary(src, dir, version, platform, release)
	if err != nil {
		return "", err
	}
	restore, err := setAsideClaudeEntry(entry)
	if err != nil {
		return "", err
	}
	if err := a.runClaudeInstall(staged, version); err != nil {
		restore()
		return "", err
	}
	if got := claudeVersionOf(detectVersionWithEnv(entry, installerEnv())); got != version {
		restore()
		return "", fmt.Errorf("官方安装程序执行后 %s 的版本为 %q，期望 %s", entry, got, version)
	}
	return entry, nil
}

// setAsideClaudeEntry 在官方 install 之前移走指向 versions/ 的旧入口：入口已在时官方
// `claude install <版本>` 只报成功、不改指向（2.1.290 实测），而 `--force` 不认已就位的版本
// 文件、会重新联网下载。返回的 restore 在安装失败时放回旧入口。
func setAsideClaudeEntry(entry string) (restore func(), err error) {
	st, err := os.Lstat(entry)
	if err != nil || st.Mode()&os.ModeSymlink == 0 || !isNativeClaude(entry) {
		return func() {}, nil
	}
	old, err := os.Readlink(entry)
	if err != nil {
		return nil, fmt.Errorf("读取 Claude Code 入口: %w", err)
	}
	if err := os.Remove(entry); err != nil {
		return nil, fmt.Errorf("移开旧的 Claude Code 入口: %w", err)
	}
	return func() { _ = linkEntry(entry, old) }, nil
}

// stageClaudeBinary 把指定版本放到 versions/<版本>：已有同一字节即复用，否则流式下载
// 到同目录续传件、校验大小与 SHA-256 并自检后原子替换。
func (a *app) stageClaudeBinary(src *originChain, dir, version, platform string, release claudeReleasePlatform) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	target := filepath.Join(dir, version)
	if st, err := os.Stat(target); err == nil && st.Mode().IsRegular() && st.Size() == release.Size {
		if sum, err := pathDigest(target); err == nil && sum == release.Checksum {
			a.printf("Claude Code %s 已在 %s，校验通过。\n", version, dir)
			return target, nil
		}
	}
	a.printf("正在从%s下载 Claude Code %s（约 %d MiB）…\n", src.label(), version, (release.Size+(1<<20)-1)/(1<<20))
	tmpPath, err := src.fetch(version+"/"+platform+"/"+release.Binary, artifactFetch{
		label:  "Claude Code",
		dir:    dir,
		prefix: ".claude-download",
		size:   release.Size,
		digest: release.Checksum,
		max:    claudeCLIMaxBytes,
		mode:   0o755,
	})
	if err != nil {
		return "", err
	}
	if detectVersionWithEnv(tmpPath, installerEnv()) == "unknown" {
		_ = os.Remove(tmpPath)
		return "", errors.New("取回的 Claude Code 程序无法运行")
	}
	if err := replaceFile(tmpPath, target); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}
	a.printf("Claude Code 官方制品校验通过。\n")
	return target, nil
}

// runClaudeInstall 执行官方 `claude install <版本>`：由官方逻辑建立入口并记下安装方式。
func (a *app) runClaudeInstall(staged, version string) error {
	ctx, cancel := context.WithTimeout(context.Background(), claudeOfficialInstallTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, staged, "install", version)
	cmd.Env = officialInstallerEnv()
	if home, err := claudeHomeDir(); err == nil {
		cmd.Dir = home
	}
	out, err := cmd.CombinedOutput()
	for _, line := range strings.Split(string(out), "\n") {
		if line = strings.TrimRight(line, "\r "); strings.TrimSpace(line) != "" {
			a.printf("  %s\n", line)
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("官方 claude install 超过 %s 未结束", claudeOfficialInstallTimeout)
		}
		return fmt.Errorf("官方 claude install 失败: %w", err)
	}
	return nil
}

// claudeKeyHelper 是写进 apiKeyHelper 的命令：本程序的绝对路径加内部子命令。Claude Code
// 经 shell 执行它，因此按平台引用路径。
func (a *app) claudeKeyHelper() (string, error) {
	self, err := a.currentExecutable()
	if err != nil {
		return "", fmt.Errorf("定位 gate 程序: %w", err)
	}
	return shellCommandQuote(runtime.GOOS, self) + " " + claudeKeyHelperCommand, nil
}

func shellCommandQuote(goos, s string) string {
	if goos == "windows" {
		return `"` + s + `"`
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// printClaudeKey 实现 `gate __claude-key`：只输出 Key，不取操作锁、不访问网络。
func printClaudeKey(root string, out, errOut io.Writer) int {
	cfg, err := loadConfig(root)
	if err != nil || cfg.APIKey == "" {
		fmt.Fprintln(errOut, "gate: 未设置 API Key；请执行 gate -sk")
		return 1
	}
	fmt.Fprintln(out, cfg.APIKey)
	return 0
}

// claudeUserModel 读使用者设置里的 model；读不到返回空串。
func claudeUserModel() (path, model string) {
	dir, err := claudeUserConfigDir()
	if err != nil {
		return "", ""
	}
	path = filepath.Join(dir, "settings.json")
	b, err := os.ReadFile(path)
	if err != nil || len(b) > 4<<20 {
		return path, ""
	}
	var obj struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(b, &obj)
	return path, obj.Model
}

// guardClaudeModel 在 gate claude 启动前记下使用者 settings.json 的 model，返回会话结束后
// 执行的恢复：Claude Code 把会话里 /model 的选择写进这里，选的若是只有设备认识的目录模型，
// 直接运行 claude 就会带着它出错。会话结束时 model 是目录模型就放回启动前的值（启动前没有、
// 或本来就是目录模型则删掉），其余内容一字不动；期间文件被别的进程改过、读不到或是链接时
// 放弃并提示。订阅模型直接运行也认，保留使用者的选择。
func (a *app) guardClaudeModel() func() {
	path, before := claudeUserModel()
	return func() {
		if path == "" {
			return
		}
		b, err := readSmallFile(path)
		if err != nil || b == nil {
			return
		}
		var obj struct {
			Model string `json:"model"`
		}
		if json.Unmarshal(b, &obj) != nil || !strings.HasPrefix(obj.Model, claudeCatalogModelPrefix) {
			return
		}
		var restore *string
		if before != "" && !strings.HasPrefix(before, claudeCatalogModelPrefix) {
			restore = &before
		}
		after, err := editJSONTopLevel(b, "model", restore)
		if err == nil {
			err = rewriteUserConfig(path, b, after, "恢复 Claude Code 设置里的 model")
		}
		if err != nil {
			fmt.Fprintf(a.err, "提示：%s 的 model 现为 Agents Gate 目录模型（%v）；直接运行 claude 前请用 /model 切回，或执行 gate claude disconnect 清理。\n", path, err)
			return
		}
		fmt.Fprintf(a.err, "提示：本次会话选的 Agents Gate 目录模型只在 gate claude 中有效，已把 %s 的 model 恢复为启动前的设置。\n", path)
	}
}

// editJSONTopLevel 改写 JSON 对象顶层 key 的字符串值（value 为 nil 时删除该键），其余键的
// 顺序与值的原始字节不变，按 Claude Code 自己写设置的两格缩进输出，保留原文末尾换行。
func editJSONTopLevel(b []byte, key string, value *string) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, errors.New("设置文件不是 JSON 对象")
	}
	quote := func(s string) []byte {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(s)
		return bytes.TrimRight(buf.Bytes(), "\n")
	}
	var compact bytes.Buffer
	compact.WriteByte('{')
	put := func(k string, raw []byte) {
		if compact.Len() > 1 {
			compact.WriteByte(',')
		}
		compact.Write(quote(k))
		compact.WriteByte(':')
		compact.Write(raw)
	}
	found := false
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		k, _ := tok.(string)
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, err
		}
		if k == key {
			found = true
			if value == nil {
				continue
			}
			raw = quote(*value)
		}
		put(k, raw)
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("设置文件在 JSON 对象之后还有内容")
	}
	if !found && value != nil {
		put(key, quote(*value))
	}
	compact.WriteByte('}')
	var out bytes.Buffer
	if err := json.Indent(&out, compact.Bytes(), "", "  "); err != nil {
		return nil, err
	}
	if bytes.HasSuffix(b, []byte("\n")) {
		out.WriteByte('\n')
	}
	return out.Bytes(), nil
}

// rewriteUserConfig 把使用者自己的配置文件从 before 改写成 after：读取之后文件若被改过就
// 放弃，文件权限不变。
func rewriteUserConfig(path string, before, after []byte, label string) error {
	p := &uninstallPlan{}
	if err := p.rewrite(path, before, after, label); err != nil {
		return err
	}
	for i := range p.changes {
		p.changes[i].keepMode = true
	}
	return p.applyFiles()
}

// planClaudeTraces 把 gate claude 在使用者配置里留下的痕迹加入清理计划：设置里只有设备
// 认识的目录模型，以及网关模型发现缓存。读不到或位于链接目录的一律跳过、只提示。
func (a *app) planClaudeTraces(p *uninstallPlan) {
	dir, err := claudeUserConfigDir()
	if err != nil {
		return
	}
	settings := filepath.Join(dir, "settings.json")
	if b, err := readSmallFile(settings); err != nil {
		p.keep = append(p.keep, "未检查 Claude Code 设置："+err.Error())
	} else if b != nil {
		var obj struct {
			Model string `json:"model"`
		}
		if json.Unmarshal(b, &obj) == nil && strings.HasPrefix(obj.Model, claudeCatalogModelPrefix) {
			after, err := editJSONTopLevel(b, "model", nil)
			if err == nil {
				err = p.rewrite(settings, b, after, "清理 Claude Code 设置里的 Agents Gate 模型")
			}
			if err != nil {
				p.keep = append(p.keep, "未清理 Claude Code 设置："+err.Error())
			} else if n := len(p.changes); n > 0 && p.changes[n-1].path == settings {
				p.changes[n-1].keepMode = true
			}
		}
	}
	cache := filepath.Join(dir, "cache", "gateway-models.json")
	if b, err := readSmallFile(cache); err == nil && b != nil &&
		(bytes.Contains(b, []byte(claudeCatalogModelPrefix)) || (a.cfg.BaseURL != "" && bytes.Contains(b, []byte(a.cfg.BaseURL)))) {
		if err := p.remove(cache, nil, "删除 Claude Code 的 Agents Gate 模型发现缓存"); err != nil {
			p.keep = append(p.keep, "未清理模型发现缓存："+err.Error())
		}
	}
}
