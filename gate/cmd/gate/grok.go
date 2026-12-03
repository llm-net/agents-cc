package main

// grok.go 是 Grok Build 的程序部分：只有官方安装位置这一份（见 official.go）。
//
// 官方布局：<GROK_HOME，缺省 ~/.grok>/downloads/ 下是各版本单文件程序，bin/grok 与 bin/agent
// 以相对符号链接指向当前版本（Windows 为同名副本），config.toml 的 [cli] 记 installer =
// "internal"；~/.grok/bin 不在 PATH 时官方安装器把链接放进 PATH 上的 ~/.local/bin。
// `grok update` 把新版本写成 downloads/grok-<版本>-<平台> 并改指 bin/ 链接、保留旧版本；
// gate 安装与升级都按这个形态落盘，官方地址不可达时改从设备 /grok-helper/cli/* 取同一份
// 字节。官方不发布校验清单，版本自检是唯一的完整性闸门。
//
// gate grok 启动仍用 gate 的独立 GROK_HOME（设备受管配置在那里）：Grok Build 没有命令行
// 注入模型与凭据的能力，独立配置根也天然隔离使用者自己的 xAI 登录态。grok 的自动更新
// 按 GROK_HOME 落盘，gate 会话里关掉它，升级统一走官方位置。

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// grokOfficialHome 是官方安装与 grok update 使用的目录：使用者的 GROK_HOME，缺省 ~/.grok。
func grokOfficialHome() (string, error) {
	if v := strings.TrimSpace(os.Getenv("GROK_HOME")); filepath.IsAbs(v) {
		return filepath.Clean(v), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".grok"), nil
}

func grokOfficialEntry() (string, error) {
	home, err := grokOfficialHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "bin", toolBinaryName("grok")), nil
}

// isOfficialGrok 报告 path 是否属于官方布局：解析到 downloads/ 下，或是 Windows 的
// bin\grok.exe 副本。
func isOfficialGrok(path string) bool {
	home, err := grokOfficialHome()
	if err != nil {
		return false
	}
	if runtime.GOOS == "windows" {
		return pathUnder(path, filepath.Join(home, "bin")) || pathUnder(path, filepath.Join(home, "downloads"))
	}
	return pathUnder(path, filepath.Join(home, "downloads"))
}

func (a *app) isLegacyGrok(path string) bool {
	return path != "" && filepath.Clean(path) == filepath.Clean(a.managedBinaryPath("grok"))
}

func grokVersionOf(line string) string {
	for _, f := range strings.Fields(line) {
		if v := strings.TrimPrefix(f, "v"); grokVersionRE.MatchString(v) {
			return v
		}
	}
	return ""
}

func grokPlatform() (string, error) {
	osName := map[string]string{"darwin": "macos", "linux": "linux", "windows": "windows"}[runtime.GOOS]
	arch := map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[runtime.GOARCH]
	if osName == "" || arch == "" {
		return "", fmt.Errorf("Grok 没有 %s/%s 的官方安装物", runtime.GOOS, runtime.GOARCH)
	}
	return osName + "-" + arch, nil
}

// installGrokOfficial 把官方 stable 版本装进官方布局并返回命令入口。
func (a *app) installGrokOfficial(current string) (string, error) {
	platform, err := grokPlatform()
	if err != nil {
		return "", err
	}
	home, err := grokOfficialHome()
	if err != nil {
		return "", err
	}
	entry := filepath.Join(home, "bin", toolBinaryName("grok"))
	src := a.grokOrigins()
	a.printf("正在从%s读取 Grok 官方通道指针…\n", src.label())
	b, err := src.get("stable", 4096)
	if err != nil {
		return "", fmt.Errorf("读取 Grok 最新版本: %w", err)
	}
	ver := strings.TrimSpace(string(b))
	if !grokVersionRE.MatchString(ver) {
		return "", errors.New("取回的 Grok 版本形态未知")
	}
	asset := "grok-" + ver + "-" + platform
	if runtime.GOOS == "windows" {
		asset += ".exe"
	}
	downloads := filepath.Join(home, "downloads")
	// 全新安装同官方安装器落成不带版本号的 grok-<平台>；升级同 grok update 落成
	// grok-<版本>-<平台>，旧版本保留。
	local := asset
	if current == "" {
		local = strings.Replace(asset, "grok-"+ver+"-", "grok-", 1)
	}
	program := filepath.Join(downloads, local)
	if current != "" && grokVersionOf(detectVersionWithEnv(current, installerEnv())) == ver {
		a.printf("Grok %s 已是最新版本。\n", ver)
		if resolved, err := filepath.EvalSymlinks(current); err == nil && pathUnder(resolved, downloads) {
			program, local = resolved, filepath.Base(resolved)
		}
	}
	if grokVersionOf(detectVersionWithEnv(program, installerEnv())) != ver {
		a.printf("正在从%s下载 Grok %s…\n", src.label(), ver)
		if err := a.stageGrokBinary(src, asset, program); err != nil {
			return "", err
		}
	}
	for _, name := range []string{"grok", "agent"} {
		link := filepath.Join(home, "bin", toolBinaryName(name))
		if runtime.GOOS == "windows" {
			err = copyProgram(program, link)
		} else {
			err = linkEntry(link, filepath.Join("..", "downloads", local))
		}
		if err != nil {
			return "", fmt.Errorf("建立 Grok 入口 %s: %w", link, err)
		}
	}
	if err := markGrokInstaller(filepath.Join(home, "config.toml")); err != nil {
		return "", err
	}
	if got := grokVersionOf(detectVersionWithEnv(entry, installerEnv())); got != ver {
		return "", fmt.Errorf("%s 的版本为 %q，期望 %s", entry, got, ver)
	}
	a.linkGrokIntoPath(filepath.Join(home, "bin"))
	if current == "" {
		writeGrokCompletions(entry, home)
	}
	return entry, nil
}

// writeGrokCompletions 同官方安装器尽力生成 shell 补全；失败不影响安装。
func writeGrokCompletions(entry, home string) {
	targets := map[string]string{
		"bash": filepath.Join(home, "completions", "bash", "grok.bash"),
		"zsh":  filepath.Join(home, "completions", "zsh", "_grok"),
	}
	if user, err := os.UserHomeDir(); err == nil && runtime.GOOS != "windows" {
		targets["fish"] = filepath.Join(user, ".config", "fish", "completions", "grok.fish")
	}
	for shell, path := range targets {
		out, err := exec.Command(entry, "completions", shell).Output()
		if err != nil || len(out) == 0 {
			continue
		}
		if os.MkdirAll(filepath.Dir(path), 0o755) == nil {
			_ = atomicWrite(path, out, 0o644)
		}
	}
}

// stageGrokBinary 把官方单文件制品取进目标目录内的续传件（链路被掐时保留断点，见
// fetch.go），完成版本自检后再原子替换 target。
func (a *app) stageGrokBinary(src *originChain, asset, target string) error {
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmpPath, err := src.fetch(asset, artifactFetch{
		label:  "Grok",
		dir:    dir,
		prefix: ".grok-download",
		max:    grokCLIMaxBytes,
		mode:   0o755,
	})
	if err != nil {
		return err
	}
	if detectVersionWithEnv(tmpPath, installerEnv()) == "unknown" {
		// 官方没给 grok 发 SHA-256 清单，跑不跑得起来是这条链上唯一的完整性
		// 闸门；没过的件不能留着当下次的续传起点。
		_ = os.Remove(tmpPath)
		return errors.New("取回的 Grok 程序无法运行")
	}
	return replaceFile(tmpPath, target)
}

// copyProgram 原子复制程序文件（Windows 的官方布局用副本而非链接）。
func copyProgram(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".tmp-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := io.Copy(tmp, in); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o755); err != nil {
		return err
	}
	return replaceFile(tmp.Name(), dst)
}

// markGrokInstaller 同官方安装器，在 config.toml 的 [cli] 记 installer = "internal"；
// 已有 installer 值时不动。
func markGrokInstaller(path string) error {
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(b) > 4<<20 {
		return fmt.Errorf("%s 超过 4 MiB，拒绝修改", path)
	}
	text := string(b)
	start, end := tomlSectionBounds(text, "[cli]")
	if start >= 0 {
		for _, line := range strings.Split(text[start:end], "\n") {
			if tomlKeyLine(line, "installer") {
				return nil
			}
		}
		header := text[start:]
		nl := strings.Index(header, "\n")
		if nl < 0 {
			text += "\ninstaller = \"internal\"\n"
		} else {
			at := start + nl + 1
			text = text[:at] + "installer = \"internal\"\n" + text[at:]
		}
	} else {
		if text != "" && !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		if text != "" {
			text += "\n"
		}
		text += "[cli]\ninstaller = \"internal\"\n"
	}
	mode := os.FileMode(0o644)
	if st, err := os.Stat(path); err == nil {
		mode = st.Mode().Perm()
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return atomicWrite(path, []byte(text), mode)
}

// linkGrokIntoPath 同官方安装器：bin 目录不在 PATH 时，把 grok / agent 链接放进已在 PATH
// 上的 ~/.local/bin；那里已有同名的其他程序则不覆盖。
func (a *app) linkGrokIntoPath(bin string) {
	if runtime.GOOS == "windows" || dirOnPath(bin) {
		if !dirOnPath(bin) {
			a.printf("提示：%s 不在 PATH 中；直接运行 grok 前请把它加入 PATH。\n", bin)
		}
		return
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	local := filepath.Join(home, ".local", "bin")
	if st, err := os.Stat(local); err != nil || !st.IsDir() || !dirOnPath(local) {
		a.printf("提示：%s 不在 PATH 中；直接运行 grok 前请把它加入 PATH。\n", bin)
		return
	}
	for _, name := range []string{"grok", "agent"} {
		link := filepath.Join(local, name)
		if _, err := os.Lstat(link); err == nil {
			// 已有的（包括别的程序的同名 agent）一律不动。
			continue
		}
		if err := linkEntry(link, filepath.Join(bin, name)); err != nil {
			a.printf("提示：未能建立 %s：%v\n", link, err)
		}
	}
}

// cleanGrokDerivedPrograms 删除旧版会话里 grok 自动更新按 gate 的 GROK_HOME 落下的程序。
func (a *app) cleanGrokDerivedPrograms() {
	for _, name := range []string{"downloads", "bin"} {
		dir := filepath.Join(a.derivedDir("grok"), name)
		if st, err := os.Lstat(dir); err == nil && st.IsDir() {
			_ = os.RemoveAll(dir)
		}
	}
}
