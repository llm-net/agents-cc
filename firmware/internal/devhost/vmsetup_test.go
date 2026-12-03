package devhost

// 补跑 VM 里仓库的 .llmgate/setup.sh：
//   - 设备脚本交本机 /bin/sh 跑一遍（标记与日志路径换到临时目录；sudo / systemctl / journalctl / date / sleep 用假的，
//     单元的状态按用例推进），逐种核对报出的 absent / ok / failed / running：已有标记时不再触发、直接报标记里的
//     结果；单元没把脚本跑起来时带 systemctl 的报错与 journal；到点还在跑报 running 并带日志尾段；
//   - 经假 Firecracker 节点上的 VM（嵌套假主机的 Options.VMSetup）走一遍 RunVMSetup：结果解析、每次只触发一次、
//     命令是 sh -c '<脚本>' 且脚本里没有单引号；非 VM 主机与认不出的结果都答错误。

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/agenthost"
	"github.com/llm-net/llm-gate/firmware/internal/devhost/devhosttest"
	"github.com/llm-net/llm-gate/firmware/internal/store"
	"github.com/llm-net/llm-gate/firmware/internal/vmd"
	"github.com/llm-net/llm-gate/firmware/internal/vmd/vmdtest"
)

// vmSetupFakeSystemctl 是假 systemctl：状态在 $FAKE 下。start 在没有标记时把单元置为 active（有 $FAKE/start-error
// 时把它的内容写 stderr 并失败）；is-active 在 active 时每问一次减一次 $FAKE/polls，减到 0 按 $FAKE/finish 收尾：
// rc=<n> 写标记与日志末行、退出码 0 为 inactive 否则 failed；early 不写标记、failed；vanish 删掉 setup.sh、inactive；
// never 一直 active。
const vmSetupFakeSystemctl = `#!/bin/sh
echo "$*" >> "$FAKE/calls"
state=$(cat "$FAKE/state" 2>/dev/null || echo inactive)
case "$1" in
start)
	if [ -e "$FAKE/start-error" ]; then cat "$FAKE/start-error" >&2; exit 1; fi
	[ -e "$FAKE_MARK" ] || echo active > "$FAKE/state"
	exit 0 ;;
is-active)
	if [ "$state" = active ]; then
		n=$(cat "$FAKE/polls" 2>/dev/null || echo 0)
		n=$((n - 1))
		echo "$n" > "$FAKE/polls"
		finish=$(cat "$FAKE/finish" 2>/dev/null || echo never)
		if [ "$n" -le 0 ]; then
			case "$finish" in
			rc=*)
				rc=${finish#rc=}
				printf "rc=%s\nstarted=x\nfinished=y\n" "$rc" > "$FAKE_MARK"
				echo "== finished, exit code $rc" >> "$FAKE_LOG"
				if [ "$rc" = 0 ]; then state=inactive; else state=failed; fi ;;
			early) state=failed ;;
			vanish) rm -f "$HOME/workspace/.llmgate/setup.sh"; state=inactive ;;
			esac
			echo "$state" > "$FAKE/state"
		fi
	fi
	echo "$state"
	[ "$state" = active ] ;;
esac
`

// vmSetupFakeDate 只认 date +%s：报 $FAKE/now，之后每问一次往后走 $FAKE/step 秒。
const vmSetupFakeDate = `#!/bin/sh
n=$(cat "$FAKE/now")
echo "$n"
echo $((n + $(cat "$FAKE/step"))) > "$FAKE/now"
`

type vmSetupCase struct {
	name      string
	script    bool   // 仓库里有 setup.sh
	mark      string // 触发前已有的标记（空 = 没有）
	finish    string // 单元跑完时的收尾（见 vmSetupFakeSystemctl）
	polls     int    // 单元在 is-active 里还答几次 active
	step      int    // 假时钟每问一次走几秒
	startErr  string // systemctl start 的报错（非空即失败）
	wantState string
	wantStart bool     // 触发了单元
	wantLog   []string // LogTail 里要有的行
}

func TestVMSetupScriptLocalShell(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("本机没有 /bin/sh")
	}
	if strings.Contains(vmSetupScript, "'") {
		t.Fatalf("脚本里有单引号，放不进 sh -c '…'：\n%s", vmSetupScript)
	}
	wait := strconv.Itoa(int(vmSetupWait / time.Second))
	if !strings.Contains(vmSetupScript, "+ "+wait+" ))") || vmSetupWait <= 0 || vmSetupRunTimeout > agenthost.MaxRunTimeout {
		t.Fatalf("等待上限 %v / 命令上限 %v 与脚本不符", vmSetupWait, vmSetupRunTimeout)
	}
	for _, p := range []string{vmSetupMarkPath, vmSetupLogPath} {
		if !strings.Contains(vmSetupScript, p) {
			t.Fatalf("脚本里没有 %s", p)
		}
	}
	cases := []vmSetupCase{
		{name: "仓库里没有 setup.sh", wantState: VMSetupAbsent},
		{name: "跑完退出码 0", script: true, finish: "rc=0", polls: 2, wantState: VMSetupOK, wantStart: true},
		{name: "跑完退出码非零", script: true, finish: "rc=3", polls: 1, wantState: VMSetupFailed, wantStart: true,
			wantLog: []string{"E: nope", "== finished, exit code 3"}},
		{name: "到点还在跑", script: true, finish: "never", polls: 1000, step: 400, wantState: VMSetupRunning, wantStart: true,
			wantLog: []string{"E: nope"}},
		{name: "已有成功的标记：不再触发", mark: "rc=0\nstarted=a\nfinished=b\n", wantState: VMSetupOK},
		{name: "已有失败的标记：不再触发", script: true, mark: "rc=2\nstarted=a\nfinished=b\n", wantState: VMSetupFailed,
			wantLog: []string{"E: nope"}},
		{name: "单元没把脚本跑起来", script: true, finish: "early", polls: 1, wantState: VMSetupFailed, wantStart: true,
			wantLog: []string{"journal: llmgate-vm-setup.service failed"}},
		{name: "systemctl start 失败", script: true, startErr: "A dependency job for llmgate-vm-setup.service failed.",
			wantState: VMSetupFailed, wantStart: true,
			wantLog: []string{"A dependency job for llmgate-vm-setup.service failed.", "journal: llmgate-vm-setup.service failed"}},
		{name: "跑的时候 setup.sh 没了", script: true, finish: "vanish", polls: 1, wantState: VMSetupAbsent, wantStart: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, calls := runVMSetupScriptLocally(t, tc)
			if res.Status != tc.wantState {
				t.Fatalf("结果 = %q（%+v），期望 %q", res.Status, res, tc.wantState)
			}
			if started := strings.Contains(calls, "start llmgate-vm-setup.service"); started != tc.wantStart {
				t.Fatalf("触发了单元 = %v，期望 %v；systemctl 调用：\n%s", started, tc.wantStart, calls)
			}
			for _, want := range tc.wantLog {
				if !strings.Contains(res.LogTail, want) {
					t.Fatalf("日志尾段 %q 里没有 %q", res.LogTail, want)
				}
			}
			if len(tc.wantLog) == 0 && res.LogTail != "" {
				t.Fatalf("不该带日志尾段：%q", res.LogTail)
			}
		})
	}
}

// runVMSetupScriptLocally 在临时目录里摆好用例，用本机 /bin/sh 跑设备脚本，回解析结果与假 systemctl 的调用记录。
func runVMSetupScriptLocally(t *testing.T, tc vmSetupCase) (*VMSetupResult, string) {
	t.Helper()
	home, fake, bin := t.TempDir(), t.TempDir(), t.TempDir()
	mark, logPath := filepath.Join(fake, "setup.done"), filepath.Join(fake, "setup.log")
	write := func(p, body string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(bin, "sudo"), "#!/bin/sh\n[ \"$1\" = -n ] && shift\nexec \"$@\"\n", 0o755)
	write(filepath.Join(bin, "systemctl"), vmSetupFakeSystemctl, 0o755)
	write(filepath.Join(bin, "journalctl"), "#!/bin/sh\necho \"journal: llmgate-vm-setup.service failed\"\n", 0o755)
	write(filepath.Join(bin, "date"), vmSetupFakeDate, 0o755)
	write(filepath.Join(bin, "sleep"), "#!/bin/sh\nexit 0\n", 0o755)
	write(filepath.Join(fake, "now"), "1000\n", 0o644)
	write(filepath.Join(fake, "step"), strconv.Itoa(tc.step)+"\n", 0o644)
	write(filepath.Join(fake, "polls"), strconv.Itoa(tc.polls)+"\n", 0o644)
	write(filepath.Join(fake, "calls"), "", 0o644)
	write(logPath, "== started\nE: nope\n", 0o644)
	if tc.finish != "" {
		write(filepath.Join(fake, "finish"), tc.finish+"\n", 0o644)
	}
	if tc.startErr != "" {
		write(filepath.Join(fake, "start-error"), tc.startErr+"\n", 0o644)
	}
	if tc.mark != "" {
		write(mark, tc.mark, 0o644)
		if strings.HasPrefix(tc.mark, "rc=0") {
			write(filepath.Join(fake, "state"), "inactive\n", 0o644)
		} else {
			write(filepath.Join(fake, "state"), "failed\n", 0o644)
		}
	}
	if tc.script {
		write(filepath.Join(home, "workspace", ".llmgate", "setup.sh"), "#!/bin/sh\napt-get install -y nope\n", 0o755)
	}
	script := strings.ReplaceAll(strings.ReplaceAll(vmSetupScript, vmSetupMarkPath, mark), vmSetupLogPath, logPath)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", script)
	cmd.Env = []string{"HOME=" + home, "PATH=" + bin + ":/usr/bin:/bin", "FAKE=" + fake, "FAKE_MARK=" + mark, "FAKE_LOG=" + logPath}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("脚本失败：%v\nstdout:\n%s\nstderr:\n%s", err, out, stderr.String())
	}
	res, err := parseVMSetup(string(out), stderr.String())
	if err != nil {
		t.Fatalf("解析 %q：%v", out, err)
	}
	calls, _ := os.ReadFile(filepath.Join(fake, "calls"))
	return res, string(calls)
}

func TestParseVMSetup(t *testing.T) {
	res, err := parseVMSetup("noise\nsetup=failed\n\nE: x\n== done\n", "")
	if err != nil || res.Status != VMSetupFailed || res.LogTail != "E: x\n== done" {
		t.Fatalf("failed = %+v %v", res, err)
	}
	if res, err = parseVMSetup("setup=ok\nleftover\n", ""); err != nil || res.Status != VMSetupOK || res.LogTail != "" {
		t.Fatalf("ok = %+v %v", res, err)
	}
	for _, out := range []string{"", "setup=bogus\n"} {
		if _, err := parseVMSetup(out, "boom"); errCode(err) != CodeCommandFailed {
			t.Fatalf("%q：错误 = %v", out, err)
		}
	}
}

func TestRunVMSetupOnFirecrackerVM(t *testing.T) {
	const password = "n0t-a-real-password"
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	nodeHost := devhosttest.New(t, devhosttest.Options{Password: password, Username: "dev", Arch: "x86_64"})
	hosts := agenthost.New(agenthost.Options{Store: st, Dial: nodeHost.SSH.Dial})
	m := New(Options{Store: st, Hosts: hosts, Binaries: devhosttest.FakeBinaries{}})
	if _, err := hosts.GenerateCertificate(ctx); err != nil {
		t.Fatal(err)
	}
	addr, port := nodeHost.Addr()
	node, err := hosts.Enroll(ctx, agenthost.EnrollRequest{Name: "fc-01", Kind: store.AgentHostKindVMNode, Address: addr, Port: port,
		Username: "dev", Password: password, ConfigureSudo: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Install(ctx, InstallRequest{ID: node.ID}); err != nil {
		t.Fatal(err)
	}
	fakeNode := nodeHost.VMNode()
	fakeNode.Provision("1.17.0", "2609291200-ab12")
	statuses := map[string]string{"vmsetab0": "", "vmsetok0": "ok", "vmsetfl0": "failed", "vmsetrn0": "running", "vmsetbd0": "bogus"}
	fakeNode.SetVMOptions(func(id string, opt devhosttest.Options) devhosttest.Options {
		opt.VMSetup = statuses[id]
		return opt
	})
	cert, err := hosts.CurrentCertificate(ctx)
	if err != nil || cert == nil {
		t.Fatalf("证书 = %v", err)
	}

	// Firecracker 节点自己不是 VM：不能补跑。
	if _, err := m.RunVMSetup(ctx, node.ID); errCode(err) != CodeKindNotAllowed {
		t.Fatalf("对节点补跑 = %v", err)
	}

	cases := []struct {
		id, want, log string
	}{
		{"vmsetab0", VMSetupAbsent, ""},
		{"vmsetok0", VMSetupOK, ""},
		{"vmsetfl0", VMSetupFailed, "E: Unable to locate package nope\n== setup.sh finished, exit code 100"},
		{"vmsetrn0", VMSetupRunning, "Reading package lists..."},
		{"vmsetbd0", "", ""},
	}
	for _, tc := range cases {
		ident := vmdtest.NewIdentity(t)
		vm, err := m.CreateVM(ctx, node.ID, vmd.CreateVMRequest{ID: tc.id, Hostname: "ws-" + tc.id, VCPUs: 1, MemoryMiB: vmd.MinMemoryMiB,
			DiskGiB: vmd.MinDiskGiB, HostKeyPrivate: ident.HostKeyPrivate, HostKeyPublic: ident.HostKeyPublic, AuthorizedKey: cert.PublicKey})
		if err != nil {
			t.Fatalf("%s：建 VM = %v", tc.id, err)
		}
		row, err := hosts.Provision(ctx, agenthost.ProvisionRequest{NodeID: node.ID, Name: tc.id, Address: vm.IP, Port: vmd.GuestSSHPort,
			Username: vmd.GuestUser, HostKey: ident.HostKeyPublic})
		if err != nil {
			t.Fatalf("%s：预置纳管 = %v", tc.id, err)
		}
		res, err := m.RunVMSetup(ctx, row.ID)
		if tc.want == "" {
			var de *Error
			if !errors.As(err, &de) || de.Code != CodeCommandFailed || !strings.Contains(de.Msg, "bogus") {
				t.Fatalf("%s：认不出的结果 = %+v %v", tc.id, res, err)
			}
		} else if err != nil || res.Status != tc.want || res.LogTail != tc.log {
			t.Fatalf("%s：结果 = %+v %v，期望 %q / %q", tc.id, res, err, tc.want, tc.log)
		}
		vmh := fakeNode.VMHost(tc.id)
		if runs := vmh.VMSetupRuns(); runs != 1 {
			t.Fatalf("%s：触发了 %d 次", tc.id, runs)
		}
		var sent string
		for _, ex := range vmh.SSH.Execs() {
			if strings.HasPrefix(ex.Command, "/bin/sh -c '"+vmSetupMarker+"\n") {
				sent = ex.Command
			}
		}
		body, ok := strings.CutSuffix(strings.TrimPrefix(sent, "/bin/sh -c '"), "'")
		if !ok || body != vmSetupScript || strings.Contains(body, "'") {
			t.Fatalf("%s：下发的命令 = %q", tc.id, sent)
		}
	}
}
