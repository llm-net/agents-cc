package main

// antigravity.go 是 Google Antigravity CLI（程序名 agy）的适配器。
//
// 程序：受管安装落 tools/antigravity/bin/agy（Windows agy.exe）。官方安装脚本读更新服务的
// manifests/<平台>.json（{"version","url","sha512"}），包在 GCS 的 antigravity-cli 前缀下：
// 非 Windows 是只含一个 antigravity 可执行文件的 tar.gz，Windows 是 .exe 本体。gate 先直连
// 官方源，失败再经设备 /antigravity-helper/cli/* 取同一份字节（source.go）；SHA-512、大小
// 上限与 --version 自检三道闸都过了才原子替换。PATH 上已有 agy 时只关联为 external。
//
// 启动：agy 的隐藏参数 --gemini_dir 把全部状态（设置、会话、缓存、更新器记录）收进 gate 的
// 派生目录，使用者自己的 ~/.gemini 不被读写。派生 antigravity-cli/settings.json 写
// modelProvider = "gemini" 与账号非内置型号的 customModelsConfig；Key 只进子进程环境
// GEMINI_API_KEY，GOOGLE_GEMINI_BASE_URL 指向设备的 /agents/antigravity。

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

const (
	antigravityCLIBasePath = "/antigravity-helper/cli"
	antigravityCLIMaxBytes = 512 << 20
	antigravityCLITimeout  = 60 * time.Minute
	// antigravityPackagePrefix 是清单里包地址唯一允许的前缀（不随测试改基址）。
	antigravityPackagePrefix = "https://storage.googleapis.com/antigravity-public/antigravity-cli/"
	// antigravitySettingsRel 是派生目录内 agy 读取的设置文件。
	antigravitySettingsRel = "antigravity-cli/settings.json"
)

var (
	antigravityVersionRE    = regexp.MustCompile(`^[0-9]{1,6}\.[0-9]{1,6}\.[0-9]{1,6}$`)
	antigravityReleaseDirRE = regexp.MustCompile(`^[0-9]{1,6}\.[0-9]{1,6}\.[0-9]{1,6}(?:-[0-9]{1,24})?$`)
	antigravitySHA512RE     = regexp.MustCompile(`^[0-9a-f]{128}$`)
	antigravityModelIDRE    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`)
	// antigravityOwnedFlagRE 匹配 gate 独占的目录参数（Go flag 单双横线、= 或空格取值都认）。
	antigravityOwnedFlagRE = regexp.MustCompile(`^--?(gemini_dir|app_data_dir)(=.*)?$`)
)

// antigravityAssets 是官方清单平台键到 GCS「平台目录/文件」的固定映射，与固件
// internal/antigravityhelper 的白名单逐条对应。
var antigravityAssets = map[string]string{
	"linux_amd64":      "linux-x64/cli_linux_x64.tar.gz",
	"linux_amd64_musl": "linux-x64-musl/cli_linux_x64_musl.tar.gz",
	"linux_arm64":      "linux-arm/cli_linux_arm64.tar.gz",
	"linux_arm64_musl": "linux-arm-musl/cli_linux_arm64_musl.tar.gz",
	"darwin_amd64":     "darwin-x64/cli_mac_x64.tar.gz",
	"darwin_arm64":     "darwin-arm/cli_mac_arm64.tar.gz",
	"windows_amd64":    "windows-x64/cli_windows_x64.exe",
	"windows_arm64":    "windows-arm/cli_windows_arm64.exe",
}

// antigravityClearedEnv 是 gate antigravity 会话里剥掉的变量。依据是 agy 1.2.11 程序内的
// 变量名与提示文本：
//   - GOOGLE_API_KEY：genai SDK 两者都在时用它而不是 GEMINI_API_KEY（"Both GOOGLE_API_KEY and
//     GEMINI_API_KEY are set. Using GOOGLE_API_KEY."），会把使用者自己的 Key 发给设备。
//   - GOOGLE_GENAI_USE_VERTEXAI / GOOGLE_GENAI_USE_ENTERPRISE / GOOGLE_VERTEX_BASE_URL 以及
//     Vertex 的 GOOGLE_CLOUD_PROJECT / GOOGLE_CLOUD_LOCATION / GOOGLE_CLOUD_QUOTA_PROJECT：把
//     SDK 切到 Vertex / Enterprise 后端或给它项目与区域，请求就不再走 GOOGLE_GEMINI_BASE_URL。
//   - AGY_ADC_AUTH：改用 Application Default Credentials 登录。
//   - AGY_GATEWAY_URL / AGY_GATEWAY_API_KEY / AGY_GATEWAY_HEADERS / AGY_GATEWAY_MODELS：
//     改走 Enterprise LLM Gateway。
//   - CLOUD_CODE_URL：改写 Code Assist 服务地址。
//   - ANTIGRAVITY_APP_DATA_DIR：应用数据目录由 gate 经 --gemini_dir 独占。
//   - LLMGATE_API_KEY：其他 gate 适配器的变量，不带进这个会话。
//
// GOOGLE_APPLICATION_CREDENTIALS 只在 ADC / Vertex 路径上生效（两者的开关都已剥掉），留给
// agy 代使用者执行的 gcloud 等命令。
var antigravityClearedEnv = []string{
	"GOOGLE_API_KEY", "GOOGLE_GENAI_USE_VERTEXAI", "GOOGLE_GENAI_USE_ENTERPRISE", "GOOGLE_VERTEX_BASE_URL",
	"GOOGLE_CLOUD_PROJECT", "GOOGLE_CLOUD_LOCATION", "GOOGLE_CLOUD_QUOTA_PROJECT",
	"AGY_ADC_AUTH", "AGY_GATEWAY_URL", "AGY_GATEWAY_API_KEY", "AGY_GATEWAY_HEADERS", "AGY_GATEWAY_MODELS",
	"CLOUD_CODE_URL", "ANTIGRAVITY_APP_DATA_DIR", "LLMGATE_API_KEY",
}

// antigravityEnv 给 agy 子进程的环境：Key 只在这里出现，不进 argv 或文件。
// AGY_CLI_DISABLE_AUTO_UPDATE=true 关掉后台自更新（它原地改写程序文件），升级统一走
// gate antigravity update；实测 agy 1.2.11 只认 true，1 不生效。
func (a *app) antigravityEnv(env []string) []string {
	env = appendWithout(env, antigravityClearedEnv...)
	env = envWith(env, "GEMINI_API_KEY", a.cfg.APIKey)
	env = envWith(env, "GOOGLE_GEMINI_BASE_URL", a.cfg.BaseURL+"/agents/antigravity")
	return envWith(env, "AGY_CLI_DISABLE_AUTO_UPDATE", "true")
}

// antigravityLaunchArgs 在使用者参数前恒注入 --gemini_dir；使用者自己改目录的参数拒绝。
// "--" 之后是位置参数，不再检查。
func (a *app) antigravityLaunchArgs(args []string) ([]string, error) {
	for _, arg := range args {
		if arg == "--" {
			break
		}
		if m := antigravityOwnedFlagRE.FindStringSubmatch(arg); m != nil {
			return nil, fmt.Errorf("gate antigravity 自行管理 agy 的状态目录，不接受 --%s", m[1])
		}
	}
	return append([]string{"--gemini_dir=" + a.derivedDir("antigravity")}, args...), nil
}

// ---------- 授权与派生设置 ----------

type antigravityModel struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	CLIBuiltin  bool   `json:"cli_builtin"`
	QuotaGroup  string `json:"quota_group"`
}

// prepareAntigravity 是授权门与派生设置生成器：订阅勾选且可用，设备模型发现非空，
// 再合并派生 settings.json。任何失败都保留旧派生文件。
func (a *app) prepareAntigravity(rc runtimeConfig) error {
	sub := findSubscription(rc, "antigravity")
	if !sub.Configured {
		return errors.New("这把 API Key 未勾选 Antigravity 订阅；请在管理台「API密钥 → 可用订阅」勾选")
	}
	if !sub.Available {
		return errors.New("Antigravity 订阅当前不可用；请在管理台「订阅接入」检查 Antigravity 账号（勾选入口在「API密钥 → 可用订阅」）")
	}
	models, err := a.fetchAntigravityModels()
	if err != nil {
		return err
	}
	// 条目形态以 agy 1.2.11 实测为准：显示名字段是 label（displayName 会被 agy 读设置时
	// 丢弃）；--model 与 /model 认 modelName 或 label，请求一律发 modelName。
	type customModel struct {
		ModelName   string `json:"modelName"`
		Label       string `json:"label"`
		APIProvider string `json:"apiProvider"`
	}
	custom := map[string]customModel{}
	for _, m := range models {
		if m.CLIBuiltin {
			continue
		}
		name := strings.TrimSpace(m.DisplayName)
		if name == "" || strings.ContainsAny(name, "\x00\r\n") {
			name = m.ID
		}
		custom[m.ID] = customModel{ModelName: m.ID, Label: name, APIProvider: "gemini"}
	}
	section, err := json.Marshal(map[string]any{"customModels": custom})
	if err != nil {
		return err
	}
	path := filepath.Join(a.derivedDir("antigravity"), filepath.FromSlash(antigravitySettingsRel))
	settings := map[string]json.RawMessage{}
	if existing, err := os.ReadFile(path); err == nil {
		if len(existing) > 4<<20 {
			return errors.New("现有 Antigravity 派生设置过大，拒绝覆盖")
		}
		if err := json.Unmarshal(existing, &settings); err != nil || settings == nil {
			return fmt.Errorf("现有 Antigravity 派生设置 %s 不是有效 JSON 对象，拒绝覆盖", path)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	settings["modelProvider"] = json.RawMessage(`"gemini"`)
	settings["customModelsConfig"] = section
	b, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	if a.cfg.APIKey != "" && bytes.Contains(b, []byte(a.cfg.APIKey)) {
		return errors.New("Antigravity 派生设置意外含有 Key")
	}
	return atomicWrite(path, append(b, '\n'), 0o600)
}

func (a *app) fetchAntigravityModels() ([]antigravityModel, error) {
	req, _ := http.NewRequest(http.MethodGet, a.cfg.BaseURL+"/agents/antigravity/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+a.cfg.APIKey)
	req.Header.Set("Accept", "application/json")
	resp, err := a.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("读取 Antigravity 模型: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("读取 Antigravity 模型返回 HTTP %d", resp.StatusCode)
	}
	var got struct {
		Data []antigravityModel `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&got); err != nil {
		return nil, fmt.Errorf("Antigravity 模型响应无效: %w", err)
	}
	if len(got.Data) == 0 {
		return nil, errors.New("这把 API Key 的 Antigravity 订阅账号当前没有可用模型")
	}
	for _, m := range got.Data {
		if !antigravityModelIDRE.MatchString(m.ID) {
			return nil, fmt.Errorf("设备返回的 Antigravity 模型 ID %q 形态未知", m.ID)
		}
	}
	return got.Data, nil
}

// cleanAntigravitySettings 撤掉 gate 写进派生设置的两个键，agy 自己的偏好保留。
func cleanAntigravitySettings(b []byte) ([]byte, error) {
	settings := map[string]json.RawMessage{}
	if err := json.Unmarshal(b, &settings); err != nil || settings == nil {
		return nil, errors.New("Antigravity 派生设置损坏，无法安全移除接入字段")
	}
	delete(settings, "modelProvider")
	delete(settings, "customModelsConfig")
	if len(settings) == 0 {
		return nil, nil
	}
	out, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

// ---------- 受管安装 ----------

type antigravityManifest struct {
	Version string `json:"version"`
	URL     string `json:"url"`
	SHA512  string `json:"sha512"`
}

func currentAntigravityPlatform() (key, asset string, err error) {
	musl := false
	if runtime.GOOS == "linux" {
		// 同官方 install.sh：musl 动态库在位，或 ldd 自报 musl。
		for _, path := range []string{"/lib/libc.musl-x86_64.so.1", "/lib/libc.musl-aarch64.so.1"} {
			if _, err := os.Stat(path); err == nil {
				musl = true
				break
			}
		}
		if !musl {
			if body, err := exec.Command("ldd", "/bin/ls").CombinedOutput(); err == nil || len(body) > 0 {
				musl = bytes.Contains(bytes.ToLower(body), []byte("musl"))
			}
		}
	}
	return antigravityPlatform(runtime.GOOS, runtime.GOARCH, musl)
}

// antigravityPlatform 给出官方清单的平台键与 GCS 上的「平台目录/文件」。
func antigravityPlatform(goos, goarch string, musl bool) (key, asset string, err error) {
	if (goos != "linux" && goos != "darwin" && goos != "windows") || (goarch != "amd64" && goarch != "arm64") {
		return "", "", fmt.Errorf("Antigravity CLI 没有 %s/%s 的官方安装物", goos, goarch)
	}
	key = goos + "_" + goarch
	if goos == "linux" && musl {
		key += "_musl"
	}
	return key, antigravityAssets[key], nil
}

// parseAntigravityManifest 校验清单并返回包在来源链上的相对路径。包地址必须恰是官方前缀下
// <版本目录>/<本平台目录>/<本平台文件>，版本目录以清单版本开头。
func parseAntigravityManifest(body []byte, asset string) (antigravityManifest, string, error) {
	var m antigravityManifest
	if err := json.Unmarshal(body, &m); err != nil {
		return m, "", fmt.Errorf("解析 Antigravity CLI 官方清单: %w", err)
	}
	if !antigravityVersionRE.MatchString(m.Version) {
		return m, "", errors.New("Antigravity CLI 官方清单的版本形态未知")
	}
	if !antigravitySHA512RE.MatchString(m.SHA512) {
		return m, "", errors.New("Antigravity CLI 官方清单的 SHA-512 形态未知")
	}
	rest, ok := strings.CutPrefix(m.URL, antigravityPackagePrefix)
	if !ok {
		return m, "", errors.New("Antigravity CLI 官方清单的包地址不在官方存储前缀下，拒绝安装")
	}
	dir, file, ok := strings.Cut(rest, "/")
	if !ok || file != asset || !antigravityReleaseDirRE.MatchString(dir) ||
		(dir != m.Version && !strings.HasPrefix(dir, m.Version+"-")) {
		return m, "", errors.New("Antigravity CLI 官方清单的包路径形态未知，拒绝安装")
	}
	return m, "releases/" + rest, nil
}

func (a *app) antigravityHTTPClient() *http.Client {
	client := *a.hc
	client.Timeout = antigravityCLITimeout
	return &client
}

// installAntigravity 受管安装官方 Antigravity CLI；受管副本已是清单版本时不下载。
func (a *app) installAntigravity() (string, error) {
	key, asset, err := currentAntigravityPlatform()
	if err != nil {
		return "", err
	}
	src := a.antigravityOrigins()
	a.printf("正在从%s读取 Antigravity CLI 官方清单…\n", src.label())
	body, err := src.get("manifests/"+key+".json", 64<<10)
	if err != nil {
		return "", fmt.Errorf("读取 Antigravity CLI 官方清单: %w", err)
	}
	m, rel, err := parseAntigravityManifest(body, asset)
	if err != nil {
		return "", err
	}
	target := a.managedBinaryPath("antigravity")
	if detectVersionWithEnv(target, installerEnv()) == m.Version {
		a.printf("受管 Antigravity CLI 已是官方当前版本 %s。\n", m.Version)
		return target, nil
	}
	a.printf("正在从%s下载 Antigravity CLI %s…\n", src.label(), m.Version)
	if err := a.stageAntigravityBinary(src, rel, m, target); err != nil {
		return "", err
	}
	a.printf("Antigravity CLI %s 制品校验通过。\n", m.Version)
	return target, nil
}

// stageAntigravityBinary 取回包（续传件，SHA-512 与大小上限在 fetch.go 校验），取出程序写进
// 同目录暂存件，--version 与清单版本严格相等后原子替换 target；任何失败保留原程序。
func (a *app) stageAntigravityBinary(src *originChain, rel string, m antigravityManifest, target string) error {
	dir := filepath.Dir(target)
	archive := strings.HasSuffix(rel, ".tar.gz")
	mode := os.FileMode(0o600)
	if !archive {
		mode = 0o700
	}
	partPath, err := src.fetch(rel, artifactFetch{
		label:  "Antigravity CLI",
		dir:    dir,
		prefix: ".antigravity-download",
		sha512: m.SHA512,
		max:    antigravityCLIMaxBytes,
		mode:   mode,
	})
	if err != nil {
		return err
	}
	defer os.Remove(partPath)

	pattern := ".agy-staging-*"
	if runtime.GOOS == "windows" {
		pattern += ".exe"
	}
	tmp, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	committed := false
	defer func() {
		_ = tmp.Close()
		if !committed {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o700); err != nil {
		return err
	}
	if err := securePath(tmpPath, false); err != nil {
		return err
	}
	if archive {
		err = extractAntigravityBinary(partPath, tmp)
	} else {
		err = copyAntigravityExe(partPath, tmp)
	}
	if err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	got, err := probeVersion(tmpPath, installerEnv(), 30*time.Second)
	if err != nil {
		return fmt.Errorf("Antigravity CLI 制品自检失败（%v），已丢弃", err)
	}
	if got != m.Version {
		return fmt.Errorf("Antigravity CLI 制品自检版本 %q 与官方清单的 %q 不一致，已丢弃", got, m.Version)
	}
	if err := replaceFile(tmpPath, target); err != nil {
		return err
	}
	committed = true
	return nil
}

func copyAntigravityExe(path string, dst io.Writer) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	n, err := io.Copy(dst, io.LimitReader(f, antigravityCLIMaxBytes+1))
	if err != nil {
		return err
	}
	if n == 0 || n > antigravityCLIMaxBytes {
		return errors.New("Antigravity CLI 程序大小非法")
	}
	return nil
}

// extractAntigravityBinary 要求 tar.gz 恰好只有一个名为 antigravity 的普通文件条目；目录、
// 链接、其他文件或重复条目一律拒绝。
func extractAntigravityBinary(archivePath string, dst io.Writer) error {
	file, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer file.Close()
	gz, err := gzip.NewReader(file)
	if err != nil {
		return fmt.Errorf("打开 Antigravity CLI gzip: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	found := false
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("读取 Antigravity CLI tar: %w", err)
		}
		name := strings.TrimPrefix(header.Name, "./")
		if name != "antigravity" || header.Typeflag != tar.TypeReg || found {
			return fmt.Errorf("Antigravity CLI 归档含意外条目 %q，拒绝安装", header.Name)
		}
		found = true
		n, err := io.Copy(dst, io.LimitReader(tr, antigravityCLIMaxBytes+1))
		if err != nil {
			return err
		}
		if n == 0 || n > antigravityCLIMaxBytes {
			return errors.New("Antigravity CLI 归档中的程序大小非法")
		}
	}
	if !found {
		return errors.New("Antigravity CLI 归档缺少程序")
	}
	return nil
}
