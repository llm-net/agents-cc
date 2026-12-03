// llmgate-vmd 是 Firecracker 节点上运行的守护进程 vmd：为工作空间起 microVM（internal/vmd）。管理面只在本机
// Unix socket 上监听（设备凭访问证书经 SSH 连到它）。它以 root 运行——KVM、tap、nftables、jailer、cgroup 都要——
// 这是与 devd / modeld 不同的有意例外；socket 属纳管用的 SSH 用户、0600。同一个二进制兼作每台 VM 的运行包装
// （run-vm，由实例单元 llmgate-vm@<id>.service 调用）与 HTTP 入口（ingress，由单元 llmgate-vm-ingress.service 以
// install 建的系统账号 llmgate-vm-ingress 拉起：唯一不以 root 运行、也拒绝以 root 运行的子命令）。独立的纯标准库二进制，固件只内嵌
// linux/amd64 一份（Firecracker 节点必须是 x86-64）。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/llm-net/llm-gate/firmware/internal/buildinfo"
	"github.com/llm-net/llm-gate/firmware/internal/vmd"
)

const usageText = `llmgate-vmd — Agents Gate Firecracker 节点守护进程 vmd

用法:
  llmgate-vmd serve     [--config-dir /etc/llmgate-vmd]
  llmgate-vmd install   --user <SSH 用户> [--socket /run/llmgate-vmd/vmd.sock] [--state-dir /var/lib/llmgate-vmd]
                        [--config-dir DIR] [--bin /usr/local/bin/llmgate-vmd] [--no-systemd]
  llmgate-vmd uninstall [--config-dir DIR] [--no-systemd]
  llmgate-vmd run-vm    [--config-dir DIR] <VM id>
  llmgate-vmd ingress   [--table /var/lib/llmgate-vm-ingress/table.json]
  llmgate-vmd --version
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usageText)
		os.Exit(2)
	}
	switch os.Args[1] {
	case "serve":
		os.Exit(runServe(os.Args[2:]))
	case "install":
		os.Exit(runInstall(os.Args[2:]))
	case "uninstall":
		os.Exit(runUninstall(os.Args[2:]))
	case "run-vm":
		os.Exit(runVM(os.Args[2:]))
	case "ingress":
		os.Exit(runIngress(os.Args[2:]))
	case "--version", "version":
		fmt.Println("llmgate-vmd " + buildinfo.Version)
	case "--help", "-h", "help":
		fmt.Print(usageText)
	default:
		fmt.Fprintf(os.Stderr, "llmgate-vmd: 未知子命令 %q\n\n%s", os.Args[1], usageText)
		os.Exit(2)
	}
}

func requireRoot(what string) bool {
	if os.Geteuid() != 0 {
		fmt.Fprintf(os.Stderr, "llmgate-vmd %s: %v\n", what, vmd.ErrNotRoot)
		return false
	}
	return true
}

func runServe(args []string) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	dir := fs.String("config-dir", vmd.DefaultConfigDir, "配置目录")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if !requireRoot("serve") {
		return 1
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	srv, err := vmd.New(vmd.Options{ConfigDir: *dir, Version: buildinfo.Version, Logger: logger})
	if err != nil {
		logger.Error("初始化失败", "error", err.Error())
		return 1
	}
	cfg, err := vmd.ReadConfig(vmd.OSSystem{}, *dir)
	if err != nil {
		logger.Error("读取配置失败", "error", err.Error())
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := srv.ListenAndServe(ctx, cfg.Socket); err != nil {
		logger.Error("服务退出", "error", err.Error())
		return 1
	}
	return 0
}

func runInstall(args []string) int {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	dir := fs.String("config-dir", vmd.DefaultConfigDir, "配置目录")
	username := fs.String("user", "", "纳管用的 SSH 用户（socket 属它）")
	socket := fs.String("socket", vmd.DefaultSocket, "管理面监听的 Unix socket 路径")
	stateDir := fs.String("state-dir", vmd.DefaultStateDir, "状态目录（Firecracker、镜像、VM 盘）")
	bin := fs.String("bin", vmd.DefaultBinPath, "二进制路径（写进 unit）")
	noSystemd := fs.Bool("no-systemd", false, "只落文件，不调用 systemctl")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if !requireRoot("install") {
		return 1
	}
	if *username == "" {
		*username = os.Getenv("SUDO_USER")
	}
	res, err := vmd.Install(context.Background(), vmd.OSSystem{}, vmd.InstallOptions{
		ConfigDir: *dir, BinPath: *bin, User: *username, Socket: *socket, StateDir: *stateDir, NoSystemd: *noSystemd,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "llmgate-vmd install: %v\n", err)
		return 1
	}
	fmt.Printf("socket=%s\nunit=%s\nvm_unit=%s\nstate_dir=%s\n", res.Socket, res.UnitPath, res.VMUnitPath, res.StateDir)
	if res.BootConfig != "" {
		fmt.Printf("boot_config=%s\n", res.BootConfig)
	}
	if res.BootConfigError != "" {
		fmt.Fprintf(os.Stderr, "llmgate-vmd install: 没能写入 no-kvmapf 启动参数：%s\n", res.BootConfigError)
	}
	return 0
}

func runUninstall(args []string) int {
	fs := flag.NewFlagSet("uninstall", flag.ContinueOnError)
	dir := fs.String("config-dir", vmd.DefaultConfigDir, "配置目录")
	noSystemd := fs.Bool("no-systemd", false, "只删文件，不调用 systemctl")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if !requireRoot("uninstall") {
		return 1
	}
	err := vmd.Uninstall(context.Background(), vmd.OSSystem{}, vmd.UninstallOptions{ConfigDir: *dir, NoSystemd: *noSystemd})
	if err != nil {
		var has *vmd.ErrHasVMs
		if errors.As(err, &has) {
			fmt.Fprintf(os.Stderr, "llmgate-vmd uninstall: %v\n", err)
			return 1
		}
		fmt.Fprintf(os.Stderr, "llmgate-vmd uninstall: %v\n", err)
		return 1
	}
	return 0
}

func runVM(args []string) int {
	fs := flag.NewFlagSet("run-vm", flag.ContinueOnError)
	dir := fs.String("config-dir", vmd.DefaultConfigDir, "配置目录")
	if err := fs.Parse(args); err != nil || fs.NArg() != 1 {
		fmt.Fprint(os.Stderr, usageText)
		return vmd.ExitConfig
	}
	if !requireRoot("run-vm") {
		return vmd.ExitConfig
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	return vmd.RunVM(ctx, vmd.RunOptions{ConfigDir: *dir, ID: fs.Arg(0), Logger: logger})
}

func runIngress(args []string) int {
	fs := flag.NewFlagSet("ingress", flag.ContinueOnError)
	table := fs.String("table", vmd.IngressTableFile, "路由表（vmd 写）")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if os.Geteuid() == 0 {
		fmt.Fprintln(os.Stderr, "llmgate-vmd ingress: 不以 root 运行（由单元 "+vmd.IngressUnitName+" 以专用身份拉起）")
		return 1
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	reload := make(chan os.Signal, 1)
	signal.Notify(reload, syscall.SIGHUP)
	if err := vmd.RunIngress(ctx, vmd.IngressOptions{TablePath: *table, Logger: logger, Reload: reload, Ready: vmd.NotifyReady}); err != nil {
		logger.Error("HTTP 入口退出", "error", err.Error())
		return 1
	}
	return 0
}
