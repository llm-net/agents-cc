package vmd

// 本机真跑（缺省 skip，LLMGATE_VMD_LIVE_LOCAL=1 且以 root 运行时才跑）：用真 OSSystem 走一遍不改本机网络、不碰
// systemd 的那几段——安装落文件（配置目录与状态目录都在临时目录里）、节点读数对真 /proc 与 /sys 的解析、真
// mke2fs 按种子生成数据盘（debugfs 核对属主与内容）、nft -c 只做语法检查（inet 表与 bridge 防伪造表）、
// cp --reflink 的稀疏拷贝、ELF 检查。
// 真节点上的端到端验收（装 vmd、Firecracker、镜像、建 VM）另行手工进行。

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

func TestLiveLocal(t *testing.T) {
	if os.Getenv("LLMGATE_VMD_LIVE_LOCAL") != "1" {
		t.Skip("设 LLMGATE_VMD_LIVE_LOCAL=1 才在本机真跑（只读本机网络与 systemd）")
	}
	if os.Geteuid() != 0 || runtime.GOOS != "linux" {
		t.Skip("要以 root 在 Linux 上跑（数据盘种子要 chown）")
	}
	ctx := context.Background()
	sys := OSSystem{}
	dir := t.TempDir()
	configDir, stateDir := filepath.Join(dir, "etc"), filepath.Join(dir, "state")
	if _, err := Install(ctx, sys, InstallOptions{ConfigDir: configDir, StateDir: stateDir, User: "root", NoSystemd: true}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(configDir, UnitName), filepath.Join(configDir, VMUnitTemplate), filepath.Join(configDir, "config.json")} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("安装没落下 %s", p)
		}
	}
	srv, err := New(Options{Sys: sys, ConfigDir: configDir, Version: "live", WatchdogInterval: -1})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/node?gate=http://127.0.0.1:1", nil))
	if rec.Code != 200 {
		t.Fatalf("节点读数 = %d %s", rec.Code, rec.Body)
	}
	t.Logf("节点读数：%s", rec.Body)
	rep, _ := srv.nodeReport(ctx, "")
	if rep.Capacity.CPUs <= 0 || rep.Capacity.MemoryMiB <= 0 || rep.Kernel == "" || len(rep.Checks) == 0 {
		t.Fatalf("读数不全：%+v", rep)
	}

	// 真 mke2fs：种子里的属主、权限与内容进了数据盘。
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	block, _ := ssh.MarshalPrivateKey(priv, "")
	sshPub, _ := ssh.NewPublicKey(pub)
	req := CreateVMRequest{ID: "live0001", Hostname: "ws-live", HostKeyPrivate: string(pem.EncodeToMemory(block)),
		HostKeyPublic: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))), AuthorizedKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))) + " llmgate-agent"}
	if err := validateIdentity(req); err != nil {
		t.Fatal(err)
	}
	disk := filepath.Join(dir, "data.ext4")
	if err := makeDataDisk(ctx, sys, filepath.Join(dir, "run"), disk, 16, req); err != nil {
		t.Fatal(err)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "run", "seed-*")); len(left) != 0 {
		t.Fatalf("种子目录没删：%v", left)
	}
	if _, err := exec.LookPath("debugfs"); err == nil {
		out, _ := exec.Command("debugfs", "-R", "ls -l /dev/.ssh", disk).CombinedOutput()
		if !strings.Contains(string(out), "1000") || !strings.Contains(string(out), "authorized_keys") {
			t.Fatalf("数据盘里的 authorized_keys：%s", out)
		}
		out, _ = exec.Command("debugfs", "-R", "cat /.llmgate-vm/hostname", disk).CombinedOutput()
		if !strings.Contains(string(out), "ws-live") {
			t.Fatalf("数据盘里的主机名：%s", out)
		}
	}

	// nft 只做语法检查（-c 不提交）：inet 表与 bridge 防伪造表（有 VM、没 VM 两种）。
	if _, err := sys.Run(ctx, strings.NewReader(NFTScript("10.231.250.0/24")), "nft", "-c", "-f", "-"); err != nil {
		t.Fatalf("nftables 规则集语法：%v", err)
	}
	for _, guests := range [][]NFTGuest{nil, {{ID: "live0001", IP: "10.231.250.2", MAC: "06:00:0a:e7:fa:02"}}} {
		if _, err := sys.Run(ctx, strings.NewReader(NFTBridgeScript(guests)), "nft", "-c", "-f", "-"); err != nil {
			t.Fatalf("防伪造表语法：%v", err)
		}
	}
	// 稀疏拷贝。
	src := filepath.Join(dir, "rootfs.ext4")
	f, _ := os.Create(src)
	f.Truncate(1 << 30)
	f.WriteAt([]byte("x"), 1<<20)
	f.Close()
	if _, err := sys.Run(ctx, nil, "cp", "--reflink=auto", "--sparse=always", src, filepath.Join(dir, "system.ext4")); err != nil {
		t.Fatal(err)
	}
	if runtime.GOARCH == "amd64" {
		if err := checkELFx86("/bin/ls", "ls"); err != nil {
			t.Fatalf("ELF 检查：%v", err)
		}
	}
}
