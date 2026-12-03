package main

// official.go 是「官方安装位置只此一份」的共用生命周期：Claude Code、Codex 与 Grok Build
// 都不再由 gate 在自己的配置目录里另装受管副本。
//
//   - install：已有任何安装（PATH 上的，或不在 PATH 上的官方入口）只关联；缺失、或已有
//     安装都通不过自检时，按该工具官方安装器的同一布局装到官方位置。
//   - update：官方布局的安装由 gate 按官方同一布局升级，效果与工具自己的 update 相同，只是
//     官方地址不可达时改从设备 /<tool>-helper/cli/* 取同一份字节；其他渠道的安装交给它
//     自己的 update 命令。
//   - 旧版 gate 装在配置目录里的受管副本在改用其他安装后删除。
//
// 官方位置的程序由使用者与官方渠道共同拥有：gate 记 origin = gate 只表示那次安装由 gate
// 执行，任何卸载都不删除它。

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// officialTool 描述一个装在官方位置的工具。
type officialTool struct {
	name  string
	label string
	// entry 是官方安装器给出的命令入口。
	entry func() (string, error)
	// native 报告 path 是否属于官方布局（可由 gate 按官方布局升级）。
	native func(path string) bool
	// legacy 报告 path 是否为旧版 gate 的受管副本。
	legacy func(a *app, path string) bool
	// install 把最新版本装进官方布局并返回命令入口；current 非空且已是最新时不下载。
	install func(a *app, current string) (string, error)
	// cleanup 在关联完成后清理旧版遗留（可空）。
	cleanup func(a *app)
}

func officialToolFor(name string) (officialTool, bool) {
	switch name {
	case "claude":
		return officialTool{name: "claude", label: "Claude Code", entry: claudeOfficialEntry, native: isNativeClaude,
			legacy: (*app).isLegacyClaude, install: (*app).installClaudeNative}, true
	case "codex":
		return officialTool{name: "codex", label: "Codex", entry: codexOfficialEntry, native: isOfficialCodex,
			legacy: (*app).isLegacyCodex, install: (*app).installCodexOfficial}, true
	case "grok":
		return officialTool{name: "grok", label: "Grok", entry: grokOfficialEntry, native: isOfficialGrok,
			legacy: (*app).isLegacyGrok, install: (*app).installGrokOfficial, cleanup: (*app).cleanGrokDerivedPrograms}, true
	}
	return officialTool{}, false
}

// isOfficialLocationTool 报告工具的程序是否在官方位置、不归 gate 删除。
func isOfficialLocationTool(name string) bool {
	_, ok := officialToolFor(name)
	return ok
}

// officialCandidates 列出可关联的已有安装：PATH 顺序在前，再补官方入口——非交互 SSH
// 等场景的 PATH 常不含官方 bin 目录。旧版受管副本不算已有安装。
func (a *app) officialCandidates(t officialTool) []string {
	var out []string
	for _, p := range lookPathAll(toolBinaryName(t.name)) {
		if !t.legacy(a, p) {
			out = append(out, p)
		}
	}
	entry, err := t.entry()
	if err != nil {
		return out
	}
	if st, err := os.Stat(entry); err != nil || st.IsDir() {
		return out
	}
	for _, p := range out {
		if sameFile(p, entry) {
			return out
		}
	}
	return append(out, entry)
}

// officialLifecycle 实现 `gate <tool> install` 与 `gate <tool> update`。
func (a *app) officialLifecycle(t officialTool, update bool) error {
	current, linked := a.cfg.Tools[t.name]
	legacy := linked && t.legacy(a, current.BinaryPath)
	err := a.officialInstallOrUpdate(t, update, current, linked, legacy)
	if err == nil {
		if now := a.cfg.Tools[t.name].BinaryPath; legacy && !t.legacy(a, now) {
			a.retireLegacyProgram(t)
		}
		if t.cleanup != nil {
			t.cleanup(a)
		}
	}
	return err
}

func (a *app) officialInstallOrUpdate(t officialTool, update bool, current toolState, linked, legacy bool) error {
	existing, origin := "", "gate"
	if linked && !legacy {
		if st, err := os.Stat(current.BinaryPath); err == nil && !st.IsDir() {
			existing, origin = current.BinaryPath, current.Origin
		}
	}
	candidates := a.officialCandidates(t)
	if existing == "" && len(candidates) > 0 {
		existing, origin = candidates[0], "external"
	}
	if !update && existing != "" {
		// 逐个关联已有安装；只有钉在某个程序上的自检失败才换下一个，全都不可用
		// 再改装官方位置。
		tried := map[string]bool{}
		var failures []error
		for _, path := range append([]string{existing}, candidates...) {
			key := path
			if r, err := filepath.EvalSymlinks(path); err == nil {
				key = r
			}
			if tried[key] {
				continue
			}
			tried[key] = true
			o := "external"
			if path == existing {
				o = origin
			}
			err := a.connect(t.name, path, o)
			if err == nil || !isCLIUnusable(err) {
				return err
			}
			failures = append(failures, err)
		}
		fmt.Fprintf(a.err, "%v\n改为安装到官方位置。\n", errors.Join(failures...))
		existing, origin = "", "gate"
		if entry, err := t.entry(); err == nil {
			if st, err := os.Stat(entry); err == nil && !st.IsDir() && t.native(entry) {
				existing = entry
			}
		}
	}
	if update && existing == "" && !legacy {
		return fmt.Errorf("%s 尚未安装；请先执行 gate %s install", t.label, t.name)
	}
	if update && existing != "" && !t.native(existing) {
		return a.delegateUpdate(t, existing, origin)
	}
	if err := a.requireDevice(); err != nil {
		return err
	}
	entry, err := t.install(a, existing)
	if err != nil {
		return err
	}
	return a.connect(t.name, entry, origin)
}

// delegateUpdate 让其他渠道的安装按它自己的 update 命令升级，再重新关联以刷新版本。
func (a *app) delegateUpdate(t officialTool, path, origin string) error {
	a.printf("%s 不在官方位置，改由它自己的 %s update 升级…\n", path, t.name)
	cmd := exec.Command(path, "update")
	cmd.Env = officialInstallerEnv()
	cmd.Stdout, cmd.Stderr = a.out, a.err
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s update: %w", t.name, err)
	}
	return a.connect(t.name, path, origin)
}

// officialInstallerEnv 是执行工具自己的安装 / 升级命令的环境：去掉 gate 与其他中转的
// 凭据，保留使用者自己的配置目录变量（安装状态记在使用者配置里）。
func officialInstallerEnv() []string {
	return appendWithout(os.Environ(),
		"LLMGATE_API_KEY", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL",
		"CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_CUSTOM_HEADERS", "OPENAI_API_KEY", "CODEX_API_KEY", "XAI_API_KEY")
}

// retireLegacyProgram 在改用其他安装后删除旧版受管副本；删不掉只提示，不影响关联。
func (a *app) retireLegacyProgram(t officialTool) {
	err := func() error {
		s, err := readInstallState(a.root)
		if err != nil {
			return err
		}
		if _, ok := s.Programs[t.name]; !ok {
			path := a.legacyProgramPath(t.name)
			if path == "" {
				return nil
			}
			if err := a.recordProgram(t.name, path); err != nil {
				return err
			}
			if s, err = readInstallState(a.root); err != nil {
				return err
			}
		}
		p := &uninstallPlan{state: s}
		if err := a.planPrograms(p, t.name); err != nil {
			return err
		}
		if len(p.blocked) > 0 {
			return errors.New(strings.Join(p.blocked, "；"))
		}
		if err := p.applyFiles(); err != nil {
			return err
		}
		return p.state.save()
	}()
	if err != nil {
		fmt.Fprintf(a.err, "提示：旧版 gate 受管的 %s 副本未能删除（%v）；可稍后执行 gate %s uninstall。\n", t.label, err, t.name)
		return
	}
	fmt.Fprintf(a.out, "已删除旧版 gate 受管的 %s 副本。\n", t.label)
}

// legacyProgramPath 是旧版受管副本仍在盘上的入口；没有返回空串。
func (a *app) legacyProgramPath(name string) string {
	path := a.managedBinaryPath(name)
	if name == "codex" {
		path = a.managedCodexPath()
	}
	if path == "" {
		return ""
	}
	if st, err := os.Stat(path); err != nil || st.IsDir() {
		return ""
	}
	return path
}

// linkEntry 让 link 成为指向 target 的符号链接：不存在或本来就是符号链接时原子替换；
// 是其他文件时拒绝覆盖。
func linkEntry(link, target string) error {
	if st, err := os.Lstat(link); err == nil && st.Mode()&os.ModeSymlink == 0 {
		return fmt.Errorf("%s 已存在且不是符号链接，拒绝覆盖", link)
	}
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(filepath.Dir(link), "."+filepath.Base(link)+".gate-link")
	_ = os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, link); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// dirOnPath 报告 dir 是否在当前 PATH 里。
func dirOnPath(dir string) bool {
	for _, p := range filepath.SplitList(os.Getenv("PATH")) {
		if p != "" && sameFile(p, dir) {
			return true
		}
	}
	return false
}
