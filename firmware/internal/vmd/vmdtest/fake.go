// Package vmdtest is an offline fake Firecracker node for internal/vmd: a vmd.System whose filesystem root is a
// temporary directory (fake /proc, /sys, /etc, /dev/kvm), whose commands (ip, bridge, nft, cp, mke2fs, systemctl,
// uname, firecracker/jailer --version) are interpreted in memory, whose systemd runs the real run-vm wrapper
// (vmd.RunVM) in goroutines with the template unit's restart policy, and whose "jailer" is a fake Firecracker process
// that serves the API socket inside the chroot, boots a fake guest (the VM's port 22 becomes reachable), and honours
// SendCtrlAltDel, signals, guest reboot / poweroff / crash / hang driven by the test.
//
// Nothing here touches the real network, systemd or KVM. Strings in this package are English on purpose: Chinese
// strings in test-support packages would be picked up by the i18n extractor.
package vmdtest

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/vmd"
)

// Options describes the fake node.
type Options struct {
	Arch         string // uname -m (default x86_64)
	Kernel       string // uname -r (default 6.1.102)
	CPUs         int    // default 16
	MemoryMiB    int64  // default 64 GiB
	CPUVendor    string // default GenuineIntel
	CPUFamily    int    // default 6
	CPUModel     int    // default 0x6a (Ice Lake)
	CPUModelName string
	Hypervisor   bool
	SMT          bool
	KSM          bool
	Swap         bool
	Docker       bool
	// IPForward is the original net.ipv4.ip_forward ("0" by default).
	IPForward    string
	NoKVM        bool
	CgroupV1     bool
	NoSystemd    bool
	MissingTools []string
	DiskTotal    int64 // default 500 GiB
	DiskFree     int64 // default 400 GiB
	// Routes are CIDRs routed via eth0 (besides the default route).
	Routes []string
	// DNS are the upstream resolvers systemd-resolved reports (default 10.0.0.53, 1.1.1.1).
	DNS []string
	// GateReachable decides the node -> gate probe (nil = every URL answers 200).
	GateReachable func(url string) bool
	// Downloads maps artifact URLs to their bodies (anything else answers 404).
	Downloads map[string][]byte
	// NFTChains is what `nft list chains` prints for the node's other firewall tables (default: nothing).
	NFTChains string
	// UFWForwardPolicy, when set, enables ufw with that DEFAULT_FORWARD_POLICY (e.g. "DROP").
	UFWForwardPolicy string
	// LegacyForwardPolicy, when set, loads the legacy iptables filter table with that FORWARD policy.
	LegacyForwardPolicy string
	// ListeningPorts are TCP ports some other program on the node listens on (/proc/net/tcp).
	ListeningPorts []int
	// KVMGuest puts kvm-clock among the clock sources; Grub adds /etc/default/grub (update-grub is always on PATH);
	// Cmdline is /proc/cmdline (default: no no-kvmapf).
	KVMGuest bool
	Grub     bool
	Cmdline  string
	// IngressUserUID is the uid of an account named vmd.IngressUser that already exists on the node (0 = none);
	// systemd-sysusers leaves an existing account alone, like the real one.
	IngressUserUID int
}

// SelfCgroup is the cgroup (relative to the cgroup2 root) every run-vm of the fake node reports it runs in; the fake
// jailer insists on it as --parent-cgroup.
const SelfCgroup = "llmgate.slice/llmgate-vm.slice/vmdtest.service"

// SeedEntry is one entry of a data-disk seed as mke2fs -d saw it.
type SeedEntry struct {
	Path string
	Dir  bool
	Mode os.FileMode
	UID  int
	GID  int
	Data string
}

// Identity is what the fake mke2fs captured from a VM's data-disk seed.
type Identity struct {
	Hostname       string
	HostKeyPrivate string
	HostKeyPublic  string
	AuthorizedKeys string
	Entries        []SeedEntry
	// SeedParentMode / SeedParentUID describe the directory holding the seed (it must be root's, 0700).
	SeedParentMode os.FileMode
	SeedParentUID  int
}

// FakeSystem implements vmd.System.
type FakeSystem struct {
	t    testing.TB
	root string
	opt  Options

	// ConfigDir is the vmd config dir the fake systemd passes to run-vm (default vmd.DefaultConfigDir).
	ConfigDir string
	// OnBoot is called (outside locks) when a fake guest has booted; the returned address is where its sshd
	// listens (see SSHAddr). OnHalt is called when its Firecracker process ends.
	OnBoot func(id, ip string, ident Identity) (sshAddr string)
	OnHalt func(id string)

	mu       sync.Mutex
	cmds     []string
	nft      map[string]string // first line ("table <family> <name>") -> last script loaded
	neigh    map[string]string // ip -> "lladdr <mac> nud permanent"
	halts    map[string][]string
	noCAD    map[string]bool
	chowns   map[string][2]int
	units    map[string]*unit
	daemon   string
	ingress  IngressUnit
	procs    map[int]*Process
	byVM     map[string]*Process
	nextPID  int
	disks    map[string]Identity
	booted   map[string]string // ip -> vm id
	sshAddr  map[string]string // vm id -> address
	noBoot   map[string]bool
	fail     []string
	restarts map[string][]time.Time

	// stopGrace / clearAfter are passed to each run-vm launch (0 = vmd's defaults); see SetRunTimings.
	stopGrace  time.Duration
	clearAfter time.Duration

	// ingressUID is the uid of the vmd.IngressUser account (0 = no such account): systemd-sysusers creates it,
	// userdel removes it, and the fake ingress unit only starts while it resolves to vmd.IngressUID.
	ingressUID int
}

// IngressUnit is the fake state of llmgate-vm-ingress.service: what vmd asked systemd to do with it.
type IngressUnit struct {
	Active   string // ActiveState ("inactive" until started)
	Enabled  bool
	Starts   int // start / restart (incl. reload-or-restart of a stopped unit)
	Reloads  int // reload-or-restart of a running unit
	Restarts int // restart / try-restart of a running unit
}

type unit struct {
	active  string
	sub     string
	result  string
	enabled bool
	cancel  context.CancelFunc
	done    chan struct{}
	starts  int
}

// New builds a fake node rooted in a short temporary directory (unix socket paths must stay under 108 bytes).
func New(t testing.TB, opt Options) *FakeSystem {
	t.Helper()
	if opt.Arch == "" {
		opt.Arch = "x86_64"
	}
	if opt.Kernel == "" {
		opt.Kernel = "6.1.102"
	}
	if opt.CPUs == 0 {
		opt.CPUs = 16
	}
	if opt.MemoryMiB == 0 {
		opt.MemoryMiB = 64 << 10
	}
	if opt.CPUVendor == "" {
		opt.CPUVendor, opt.CPUFamily, opt.CPUModel = "GenuineIntel", 6, 0x6a
	}
	if opt.CPUModelName == "" {
		opt.CPUModelName = "Intel(R) Xeon(R) Platinum 8375C CPU @ 2.90GHz"
	}
	if opt.IPForward == "" {
		opt.IPForward = "0"
	}
	if opt.DiskTotal == 0 {
		opt.DiskTotal = 500 << 30
	}
	if opt.DiskFree == 0 {
		opt.DiskFree = 400 << 30
	}
	if opt.DNS == nil {
		opt.DNS = []string{"10.0.0.53", "1.1.1.1"}
	}
	root, err := os.MkdirTemp("", "vmd")
	if err != nil {
		t.Fatal(err)
	}
	f := &FakeSystem{
		t: t, root: root, opt: opt, ConfigDir: vmd.DefaultConfigDir,
		chowns: map[string][2]int{}, units: map[string]*unit{}, procs: map[int]*Process{}, byVM: map[string]*Process{},
		nextPID: 4000, disks: map[string]Identity{}, booted: map[string]string{}, sshAddr: map[string]string{},
		noBoot: map[string]bool{}, restarts: map[string][]time.Time{},
		nft: map[string]string{}, neigh: map[string]string{}, halts: map[string][]string{}, noCAD: map[string]bool{},
		ingressUID: opt.IngressUserUID,
	}
	f.populate()
	t.Cleanup(func() {
		f.StopAll()
		os.RemoveAll(root)
	})
	return f
}

func (f *FakeSystem) write(p, data string) {
	full := filepath.Join(f.root, p)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(data), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *FakeSystem) populate() {
	o := f.opt
	var cpu strings.Builder
	flags := "fpu vme de pse tsc msr pae mce cx8 apic sep mtrr vmx"
	if o.Hypervisor {
		flags += " hypervisor"
	}
	for i := 0; i < o.CPUs; i++ {
		fmt.Fprintf(&cpu, "processor\t: %d\nvendor_id\t: %s\ncpu family\t: %d\nmodel\t\t: %d\nmodel name\t: %s\nflags\t\t: %s\n\n",
			i, o.CPUVendor, o.CPUFamily, o.CPUModel, o.CPUModelName, flags)
	}
	f.write("/proc/cpuinfo", cpu.String())
	f.write("/proc/meminfo", fmt.Sprintf("MemTotal:       %d kB\nMemFree:        1024 kB\n", o.MemoryMiB*1024))
	swaps := "Filename\t\t\t\tType\t\tSize\t\tUsed\t\tPriority\n"
	if o.Swap {
		swaps += "/swap.img                               file\t\t4194300\t\t0\t\t-2\n"
	}
	f.write("/proc/swaps", swaps)
	f.write("/proc/sys/net/ipv4/ip_forward", o.IPForward+"\n")
	f.write("/proc/1/comm", "systemd\n")
	cmdline := o.Cmdline
	if cmdline == "" {
		cmdline = "BOOT_IMAGE=/vmlinuz-" + o.Kernel + " root=/dev/vda1 ro"
	}
	f.write("/proc/cmdline", cmdline+"\n")
	clocks := "tsc hpet acpi_pm"
	if o.KVMGuest {
		clocks = "kvm-clock " + clocks
	}
	f.write("/sys/devices/system/clocksource/clocksource0/available_clocksource", clocks+"\n")
	if o.Grub {
		f.write("/etc/default/grub", "GRUB_DEFAULT=0\nGRUB_CMDLINE_LINUX_DEFAULT=\"\"\nGRUB_CMDLINE_LINUX=\"\"\n")
	}
	f.write("/proc/self/cgroup", "0::/"+SelfCgroup+"\n")
	if o.UFWForwardPolicy != "" {
		f.write("/etc/ufw/ufw.conf", "# /etc/ufw/ufw.conf\nENABLED=yes\nLOGLEVEL=low\n")
		f.write("/etc/default/ufw", "IPV6=yes\nDEFAULT_INPUT_POLICY=\"DROP\"\nDEFAULT_FORWARD_POLICY=\""+o.UFWForwardPolicy+"\"\n")
	}
	if o.LegacyForwardPolicy != "" {
		f.write("/proc/net/ip_tables_names", "filter\nnat\n")
	}
	route := "Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\n" +
		"eth0\t00000000\t0100000A\t0003\t0\t0\t100\t00000000\t0\t0\t0\n"
	for _, r := range o.Routes {
		_, n, err := net.ParseCIDR(r)
		if err != nil {
			f.t.Fatalf("bad route %q", r)
		}
		ip, m := n.IP.To4(), n.Mask
		route += fmt.Sprintf("eth0\t%02X%02X%02X%02X\t00000000\t0001\t0\t0\t100\t%02X%02X%02X%02X\t0\t0\t0\n",
			ip[3], ip[2], ip[1], ip[0], m[3], m[2], m[1], m[0])
	}
	f.write("/proc/net/route", route)
	tcp := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"
	for i, p := range o.ListeningPorts {
		tcp += fmt.Sprintf("%4d: 00000000:%04X 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 %d 1 0000000000000000 100 0 0 10 0\n", i, p, 1000+i)
	}
	f.write("/proc/net/tcp", tcp)
	if !o.NoKVM {
		f.write("/dev/kvm", "")
	}
	if !o.CgroupV1 {
		f.write("/sys/fs/cgroup/cgroup.controllers", "cpuset cpu io memory pids\n")
	}
	if !o.NoSystemd {
		os.MkdirAll(filepath.Join(f.root, "/run/systemd/system"), 0o755)
	}
	f.write("/sys/devices/system/cpu/smt/active", map[bool]string{true: "1\n", false: "0\n"}[o.SMT])
	f.write("/sys/kernel/mm/ksm/run", map[bool]string{true: "1\n", false: "0\n"}[o.KSM])
	os.MkdirAll(filepath.Join(f.root, "/sys/class/net/eth0"), 0o755)
	os.MkdirAll(filepath.Join(f.root, "/proc/sys/net/ipv6/conf/"+vmd.BridgeName), 0o755)
	var dns strings.Builder
	for _, d := range o.DNS {
		fmt.Fprintf(&dns, "nameserver %s\n", d)
	}
	f.write("/run/systemd/resolve/resolv.conf", dns.String())
	f.write("/etc/resolv.conf", "nameserver 127.0.0.53\noptions edns0\n")
	f.write("/etc/os-release", "PRETTY_NAME=\"Ubuntu 24.04.1 LTS\"\n")
	if o.Docker {
		f.write("/run/docker.sock", "")
	}
	if o.Hypervisor {
		f.write("/sys/class/dmi/id/sys_vendor", "QEMU\n")
		f.write("/sys/class/dmi/id/product_name", "Standard PC (Q35 + ICH9, 2009)\n")
	}
}

// Path maps a node path into the fake root.
func (f *FakeSystem) Path(p string) string { return filepath.Join(f.root, p) }

func (f *FakeSystem) rel(p string) string {
	if r, ok := strings.CutPrefix(p, f.root); ok {
		if r == "" {
			return "/"
		}
		return r
	}
	return p
}

// ---- vmd.System ----

// Root implements vmd.System.
func (f *FakeSystem) Root() string { return f.root }

// Now implements vmd.System.
func (f *FakeSystem) Now() time.Time { return time.Now() }

// LookPath implements vmd.System.
func (f *FakeSystem) LookPath(name string) (string, error) {
	for _, m := range f.opt.MissingTools {
		if m == name {
			return "", errors.New("executable file not found in $PATH")
		}
	}
	return "/usr/sbin/" + name, nil
}

// LookupUser implements vmd.System: every user exists as 1000:1000 except "missing"; vmd.IngressUser exists once
// systemd-sysusers created it (or Options.IngressUserUID put it there).
func (f *FakeSystem) LookupUser(name string) (int, int, string, error) {
	if name == vmd.IngressUser {
		f.mu.Lock()
		uid := f.ingressUID
		f.mu.Unlock()
		if uid == 0 {
			return 0, 0, "", errors.New("unknown user " + name)
		}
		return uid, uid, "/", nil
	}
	if name == "" || name == "missing" {
		return 0, 0, "", errors.New("unknown user " + name)
	}
	return 1000, 1000, "/home/" + name, nil
}

// DropIngressUser removes the vmd.IngressUser account behind vmd's back (a node set up by a vmd that predates it).
func (f *FakeSystem) DropIngressUser() {
	f.mu.Lock()
	f.ingressUID = 0
	f.mu.Unlock()
}

// Statfs implements vmd.System.
func (f *FakeSystem) Statfs(string) (int64, int64, error) {
	return f.opt.DiskTotal, f.opt.DiskFree, nil
}

// Chown implements vmd.System (recorded, not applied).
func (f *FakeSystem) Chown(path string, uid, gid int) error {
	if _, err := os.Lstat(path); err != nil {
		return err
	}
	f.mu.Lock()
	f.chowns[f.rel(path)] = [2]int{uid, gid}
	f.mu.Unlock()
	return nil
}

// Owner reports the last chown recorded for a node path.
func (f *FakeSystem) Owner(nodePath string) (uid, gid int, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.chowns[nodePath]
	return o[0], o[1], ok
}

// Mkfifo implements vmd.System (a real FIFO inside the fake root).
func (f *FakeSystem) Mkfifo(path string, mode uint32) error { return syscall.Mkfifo(path, mode) }

// DialTCP implements vmd.System: <VM IP>:22 answers once that VM's fake guest has booted.
func (f *FakeSystem) DialTCP(ctx context.Context, addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	f.mu.Lock()
	_, up := f.booted[host]
	f.mu.Unlock()
	if port == "22" && up {
		return nil
	}
	return errors.New("connect: connection refused")
}

// DialAPI implements vmd.System: the socket must be a socket (a symlink is refused, like on a real node); ownership is
// not checked (the fake's chowns are recorded, not applied).
func (f *FakeSystem) DialAPI(ctx context.Context, socket string, uid int) (net.Conn, error) {
	st, err := os.Lstat(socket)
	if err != nil {
		return nil, err
	}
	if st.Mode()&os.ModeSocket == 0 {
		return nil, fmt.Errorf("%s is not a unix socket", socket)
	}
	var d net.Dialer
	return d.DialContext(ctx, "unix", socket)
}

// RunUntrusted implements vmd.System (same interpretation as Run).
func (f *FakeSystem) RunUntrusted(ctx context.Context, path string, args ...string) ([]byte, error) {
	return f.Run(ctx, nil, path, args...)
}

// ProbeHTTP implements vmd.System.
func (f *FakeSystem) ProbeHTTP(ctx context.Context, url string) (int, error) {
	if f.opt.GateReachable != nil && !f.opt.GateReachable(url) {
		return 0, errors.New("dial tcp: connect: no route to host")
	}
	return 200, nil
}

// Download implements vmd.System.
func (f *FakeSystem) Download(ctx context.Context, url string) (io.ReadCloser, error) {
	f.mu.Lock()
	f.cmds = append(f.cmds, "GET "+url)
	f.mu.Unlock()
	body, ok := f.opt.Downloads[url]
	if !ok {
		return nil, errors.New("HTTP 404")
	}
	return io.NopCloser(bytes.NewReader(body)), nil
}

// Signal implements vmd.System.
func (f *FakeSystem) Signal(pid int, sig syscall.Signal) error {
	f.mu.Lock()
	p := f.procs[pid]
	f.mu.Unlock()
	if p == nil {
		return syscall.ESRCH
	}
	return p.Signal(sig)
}

// FailCommand makes every later command whose text contains match fail with exit code 1.
func (f *FakeSystem) FailCommand(match string) {
	f.mu.Lock()
	f.fail = append(f.fail, match)
	f.mu.Unlock()
}

// Commands returns the commands run so far (root prefix stripped); ResetCommands clears the log.
func (f *FakeSystem) Commands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.cmds...)
}

// ResetCommands clears the command log.
func (f *FakeSystem) ResetCommands() {
	f.mu.Lock()
	f.cmds = nil
	f.mu.Unlock()
}

// NFTScript is the last inet llmgate_vm ruleset loaded with nft -f -.
func (f *FakeSystem) NFTScript() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.nft["table inet "+vmd.NFTTable]
}

// NFTBridgeScript is the last bridge llmgate_vm (anti-spoofing) ruleset loaded with nft -f -.
func (f *FakeSystem) NFTBridgeScript() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.nft["table bridge "+vmd.NFTTable]
}

// Neighbours lists the permanent neighbour entries on the VM bridge ("<ip> lladdr <mac> nud permanent"), sorted.
func (f *FakeSystem) Neighbours() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for ip, v := range f.neigh {
		out = append(out, ip+" "+v)
	}
	sort.Strings(out)
	return out
}

// ClearFailures undoes FailCommand.
func (f *FakeSystem) ClearFailures() {
	f.mu.Lock()
	f.fail = nil
	f.mu.Unlock()
}

// Run implements vmd.System.
func (f *FakeSystem) Run(ctx context.Context, stdin io.Reader, name string, args ...string) ([]byte, error) {
	text := f.rel(name)
	for _, a := range args {
		text += " " + strings.ReplaceAll(a, f.root, "")
	}
	f.mu.Lock()
	f.cmds = append(f.cmds, text)
	for _, m := range f.fail {
		if strings.Contains(text, m) {
			f.mu.Unlock()
			return nil, &vmd.CommandError{Name: name, Code: 1, Stderr: "injected failure"}
		}
	}
	f.mu.Unlock()
	switch filepath.Base(name) {
	case "uname":
		if len(args) == 1 && args[0] == "-r" {
			return []byte(f.opt.Kernel + "\n"), nil
		}
		return []byte(f.opt.Arch + "\n"), nil
	case "ip":
		return nil, f.ip(args)
	case "bridge":
		return nil, nil
	case "nft":
		if len(args) == 2 && args[0] == "-f" && args[1] == "-" && stdin != nil {
			raw, _ := io.ReadAll(stdin)
			first, _, _ := strings.Cut(string(raw), "\n")
			f.mu.Lock()
			f.nft[first] = string(raw)
			f.mu.Unlock()
		}
		if len(args) == 2 && args[0] == "list" && args[1] == "chains" {
			return []byte(f.opt.NFTChains), nil
		}
		return nil, nil
	case "iptables", "iptables-legacy":
		if len(args) == 2 && args[0] == "-S" && args[1] == "FORWARD" && f.opt.LegacyForwardPolicy != "" {
			return []byte("-P FORWARD " + f.opt.LegacyForwardPolicy + "\n"), nil
		}
		return nil, &vmd.CommandError{Name: name, Code: 1}
	case "cp":
		if len(args) != 4 {
			return nil, &vmd.CommandError{Name: name, Code: 1, Stderr: "bad cp"}
		}
		return nil, copyFile(args[2], args[3])
	case "mke2fs":
		return nil, f.mke2fs(args)
	case "systemctl":
		return f.systemctl(args)
	case "update-grub":
		return nil, nil
	case "systemd-sysusers":
		if len(args) != 1 || f.ReadFile(strings.TrimPrefix(args[0], f.root)) != vmd.IngressSysusers() {
			return nil, &vmd.CommandError{Name: name, Code: 1, Stderr: "unexpected sysusers.d declaration"}
		}
		f.mu.Lock()
		if f.ingressUID == 0 {
			f.ingressUID = vmd.IngressUID
		}
		f.mu.Unlock()
		return nil, nil
	case "userdel":
		f.mu.Lock()
		if len(args) == 1 && args[0] == vmd.IngressUser {
			f.ingressUID = 0
		}
		f.mu.Unlock()
		return nil, nil
	case "groupdel":
		return nil, nil
	}
	if len(args) == 1 && args[0] == "--version" {
		raw, err := os.ReadFile(name)
		if err != nil {
			return nil, &vmd.CommandError{Name: name, Code: -1, Err: err}
		}
		i := bytes.Index(raw, []byte(fakeMarker))
		if i < 0 {
			return nil, &vmd.CommandError{Name: name, Code: 126, Stderr: "exec format error"}
		}
		kind, version, _ := strings.Cut(strings.TrimSpace(string(raw[i+len(fakeMarker):])), ":")
		return []byte(strings.ToUpper(kind[:1]) + kind[1:] + " v" + version + "\n"), nil
	}
	f.t.Errorf("vmdtest: unexpected command %q", text)
	return nil, &vmd.CommandError{Name: name, Code: 127}
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func (f *FakeSystem) ip(args []string) error {
	link := func(name string) string { return filepath.Join(f.root, "/sys/class/net", name) }
	j := strings.Join(args, " ")
	switch {
	case strings.HasPrefix(j, "link add name ") && strings.HasSuffix(j, " type bridge"):
		return os.MkdirAll(link(args[3]), 0o755)
	case strings.HasPrefix(j, "tuntap add dev "):
		if _, err := os.Stat(link(args[3])); err == nil {
			return &vmd.CommandError{Name: "ip", Code: 1, Stderr: "ioctl(TUNSETIFF): Device or resource busy"}
		}
		return os.MkdirAll(link(args[3]), 0o755)
	case strings.HasPrefix(j, "link del dev "):
		if _, err := os.Stat(link(args[3])); err != nil {
			return &vmd.CommandError{Name: "ip", Code: 1, Stderr: "Cannot find device"}
		}
		return os.RemoveAll(link(args[3]))
	case strings.HasPrefix(j, "link set dev "), strings.HasPrefix(j, "addr replace "), strings.HasPrefix(j, "-4 addr flush dev "):
		return nil
	case len(args) == 9 && args[0] == "neigh" && args[1] == "replace" && args[3] == "lladdr" && args[5] == "dev" && args[7] == "nud":
		f.mu.Lock()
		f.neigh[args[2]] = "lladdr " + args[4] + " nud " + args[8]
		f.mu.Unlock()
		return nil
	case len(args) == 5 && args[0] == "neigh" && args[1] == "del" && args[3] == "dev":
		f.mu.Lock()
		_, ok := f.neigh[args[2]]
		delete(f.neigh, args[2])
		f.mu.Unlock()
		if !ok {
			return &vmd.CommandError{Name: "ip", Code: 2, Stderr: "RTNETLINK answers: No such file or directory"}
		}
		return nil
	}
	f.t.Errorf("vmdtest: unexpected ip command %q", j)
	return &vmd.CommandError{Name: "ip", Code: 1}
}

// mke2fs captures the seed (-d) of a data disk as that disk's identity.
func (f *FakeSystem) mke2fs(args []string) error {
	seed, disk := "", args[len(args)-1]
	for i, a := range args {
		if a == "-d" && i+1 < len(args) {
			seed = args[i+1]
		}
	}
	if seed == "" {
		return &vmd.CommandError{Name: "mke2fs", Code: 1, Stderr: "no -d"}
	}
	if _, err := os.Stat(disk); err != nil {
		return &vmd.CommandError{Name: "mke2fs", Code: 1, Stderr: "no such file"}
	}
	var ident Identity
	if st, err := os.Stat(filepath.Dir(seed)); err == nil {
		ident.SeedParentMode = st.Mode().Perm()
		if sys, ok := st.Sys().(*syscall.Stat_t); ok {
			ident.SeedParentUID = int(sys.Uid)
		}
	}
	err := filepath.WalkDir(seed, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(seed, p)
		info, err := d.Info()
		if err != nil {
			return err
		}
		f.mu.Lock()
		own, ok := f.chowns[f.rel(p)]
		f.mu.Unlock()
		if !ok {
			own = [2]int{-1, -1}
		}
		e := SeedEntry{Path: filepath.ToSlash(rel), Dir: d.IsDir(), Mode: info.Mode().Perm(), UID: own[0], GID: own[1]}
		if !d.IsDir() {
			raw, _ := os.ReadFile(p)
			e.Data = string(raw)
			switch e.Path {
			case vmd.GuestStateDir + "/" + vmd.GuestHostKeyFile:
				ident.HostKeyPrivate = e.Data
			case vmd.GuestStateDir + "/" + vmd.GuestHostKeyFile + ".pub":
				ident.HostKeyPublic = strings.TrimSpace(e.Data)
			case vmd.GuestStateDir + "/" + vmd.GuestHostnameFile:
				ident.Hostname = strings.TrimSpace(e.Data)
			case vmd.GuestUser + "/.ssh/authorized_keys":
				ident.AuthorizedKeys = e.Data
			}
		}
		ident.Entries = append(ident.Entries, e)
		return nil
	})
	if err != nil {
		return &vmd.CommandError{Name: "mke2fs", Code: 1, Stderr: err.Error()}
	}
	f.mu.Lock()
	f.disks[f.rel(disk)] = ident
	f.mu.Unlock()
	return nil
}

// Identity is the seed captured for a VM's data disk (ok is false before it was built).
func (f *FakeSystem) Identity(id string) (Identity, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ident, ok := f.disks[filepath.Join(vmd.DefaultStateDir, "vms", id, "data.ext4")]
	return ident, ok
}

// ---- systemd ----

const vmUnitPrefix = "llmgate-vm@"

func unitID(u string) (string, bool) {
	id, ok := strings.CutPrefix(u, vmUnitPrefix)
	if !ok {
		return "", false
	}
	return strings.TrimSuffix(id, ".service"), true
}

func (f *FakeSystem) unitLocked(id string) *unit {
	u := f.units[id]
	if u == nil {
		u = &unit{active: "inactive", sub: "dead", result: "success"}
		f.units[id] = u
	}
	return u
}

func (f *FakeSystem) systemctl(args []string) ([]byte, error) {
	if len(args) == 0 {
		return nil, nil
	}
	switch args[0] {
	case "daemon-reload", "reset-failed":
		return nil, nil
	case "show":
		return f.show(args[1:]), nil
	}
	target := args[len(args)-1]
	if target == vmd.IngressUnitName {
		return nil, f.ingressCtl(args)
	}
	id, isVM := unitID(target)
	if !isVM {
		if target == vmd.UnitName {
			f.mu.Lock()
			f.daemon = args[0]
			f.mu.Unlock()
			return nil, nil
		}
		f.t.Errorf("vmdtest: unexpected systemctl %v", args)
		return nil, &vmd.CommandError{Name: "systemctl", Code: 1}
	}
	switch args[0] {
	case "enable", "disable":
		f.mu.Lock()
		f.unitLocked(id).enabled = args[0] == "enable"
		f.mu.Unlock()
		if len(args) == 3 && args[1] == "--now" {
			if args[0] == "enable" {
				f.startUnit(id)
			} else {
				f.stopUnit(id)
			}
		}
		return nil, nil
	case "start":
		f.startUnit(id)
		return nil, nil
	case "stop":
		f.stopUnit(id)
		return nil, nil
	}
	f.t.Errorf("vmdtest: unexpected systemctl %v", args)
	return nil, &vmd.CommandError{Name: "systemctl", Code: 1}
}

// ingressCtl applies a systemctl verb to the fake ingress unit. Like systemd (217/USER), a unit that is not running
// cannot start while its numeric User= does not resolve to an account: the start fails and the unit keeps retrying.
func (f *FakeSystem) ingressCtl(args []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	u := &f.ingress
	running := u.Active == "active"
	verb := strings.Join(args[:len(args)-1], " ")
	switch verb {
	case "enable --now", "start", "restart", "reload-or-restart":
		if !running && f.ingressUID != vmd.IngressUID {
			u.Active = "activating"
			if verb == "enable --now" {
				u.Enabled = true
			}
			return &vmd.CommandError{Name: "systemctl", Code: 1,
				Stderr: "Job for " + vmd.IngressUnitName + " failed because the control process exited with error code."}
		}
	}
	switch verb {
	case "enable":
		u.Enabled = true
	case "disable":
		u.Enabled = false
	case "disable --now":
		u.Enabled, u.Active = false, "inactive"
	case "enable --now", "start":
		if !running {
			u.Active, u.Starts = "active", u.Starts+1
		}
	case "stop":
		u.Active = "inactive"
	case "restart":
		if running {
			u.Restarts++
		} else {
			u.Starts++
		}
		u.Active = "active"
	case "try-restart":
		if running {
			u.Restarts++
		}
	case "reload-or-restart":
		if running {
			u.Reloads++
		} else {
			u.Active, u.Starts = "active", u.Starts+1
		}
	default:
		f.t.Errorf("vmdtest: unexpected systemctl %v", args)
		return &vmd.CommandError{Name: "systemctl", Code: 1}
	}
	return nil
}

// Ingress reports the fake state of llmgate-vm-ingress.service.
func (f *FakeSystem) Ingress() IngressUnit {
	f.mu.Lock()
	defer f.mu.Unlock()
	u := f.ingress
	if u.Active == "" {
		u.Active = "inactive"
	}
	return u
}

// SetIngressActive overrides the fake ingress unit's ActiveState (e.g. "failed" after a bind error).
func (f *FakeSystem) SetIngressActive(active string) {
	f.mu.Lock()
	f.ingress.Active = active
	f.mu.Unlock()
}

func (f *FakeSystem) show(args []string) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	var blocks []string
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			continue
		}
		if a == vmd.IngressUnitName {
			active := f.ingress.Active
			if active == "" {
				active = "inactive"
			}
			blocks = append(blocks, fmt.Sprintf("ActiveState=%s\n", active))
			continue
		}
		id, ok := unitID(a)
		if !ok {
			continue
		}
		u := f.unitLocked(id)
		blocks = append(blocks, fmt.Sprintf("Id=%s\nActiveState=%s\nSubState=%s\nResult=%s\n", a, u.active, u.sub, u.result))
	}
	return []byte(strings.Join(blocks, "\n"))
}

// startUnit runs vmd.RunVM for the VM like the template unit does: exit 75 / 1 relaunch (start limit 10 per 300 s),
// 0 leaves it inactive, 78 leaves it failed.
func (f *FakeSystem) startUnit(id string) {
	f.mu.Lock()
	u := f.unitLocked(id)
	if u.cancel != nil {
		f.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	u.cancel, u.done, u.active, u.sub, u.result = cancel, done, "active", "running", "success"
	configDir := f.ConfigDir
	f.mu.Unlock()
	go func() {
		defer close(done)
		for {
			f.mu.Lock()
			u.starts++
			stopGrace, clearAfter := f.stopGrace, f.clearAfter
			f.mu.Unlock()
			code := vmd.RunVM(ctx, vmd.RunOptions{Sys: f, ConfigDir: configDir, ID: id, KillWait: 2 * time.Second,
				StopGrace: stopGrace, ClearErrorAfter: clearAfter})
			f.mu.Lock()
			finish := func(active, sub, result string) {
				u.active, u.sub, u.result, u.cancel = active, sub, result, nil
				f.mu.Unlock()
			}
			switch {
			case ctx.Err() != nil || code == vmd.ExitStopped:
				finish("inactive", "dead", "success")
				return
			case code == vmd.ExitConfig:
				finish("failed", "failed", "exit-code")
				return
			}
			now := time.Now()
			recent := f.restarts[id][:0]
			for _, at := range f.restarts[id] {
				if now.Sub(at) < 300*time.Second {
					recent = append(recent, at)
				}
			}
			f.restarts[id] = append(recent, now)
			if len(f.restarts[id]) > 10 {
				finish("failed", "failed", "start-limit-hit")
				return
			}
			u.active, u.sub = "activating", "auto-restart"
			f.mu.Unlock()
			select {
			case <-ctx.Done():
				f.mu.Lock()
				finish("inactive", "dead", "success")
				return
			case <-time.After(20 * time.Millisecond):
			}
			f.mu.Lock()
			u.active, u.sub = "active", "running"
			f.mu.Unlock()
		}
	}()
}

func (f *FakeSystem) stopUnit(id string) {
	f.mu.Lock()
	u := f.unitLocked(id)
	cancel, done := u.cancel, u.done
	f.mu.Unlock()
	if cancel == nil {
		f.mu.Lock()
		if u.active == "failed" {
			u.active, u.sub = "inactive", "dead"
		}
		f.mu.Unlock()
		return
	}
	cancel()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		f.t.Errorf("vmdtest: unit %s did not stop", id)
	}
}

// StopAll stops every running VM unit (test cleanup).
func (f *FakeSystem) StopAll() {
	f.mu.Lock()
	var ids []string
	for id, u := range f.units {
		if u.cancel != nil {
			ids = append(ids, id)
		}
	}
	f.mu.Unlock()
	for _, id := range ids {
		f.stopUnit(id)
	}
}

// SetRunTimings sets run-vm's StopGrace and ClearErrorAfter for later launches (0 = vmd's defaults).
func (f *FakeSystem) SetRunTimings(stopGrace, clearErrorAfter time.Duration) {
	f.mu.Lock()
	f.stopGrace, f.clearAfter = stopGrace, clearErrorAfter
	f.mu.Unlock()
}

// Unit reports a VM unit's ActiveState, whether it is enabled, and how many times run-vm was launched.
func (f *FakeSystem) Unit(id string) (active string, enabled bool, starts int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u := f.unitLocked(id)
	return u.active, u.enabled, u.starts
}

// DaemonUnit is the last systemctl verb applied to llmgate-vmd.service.
func (f *FakeSystem) DaemonUnit() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.daemon
}

// WaitUnit waits until a VM unit reaches the given ActiveState.
func (f *FakeSystem) WaitUnit(t testing.TB, id, active string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if a, _, _ := f.Unit(id); a == active {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	a, _, _ := f.Unit(id)
	t.Fatalf("unit %s is %s, want %s", id, a, active)
}

// ---- the fake jailer / Firecracker ----

const fakeMarker = "fake-firecracker:"

// Process is a fake jailer-exec'd Firecracker.
type Process struct {
	f      *FakeSystem
	pid    int
	id     string
	ip     string
	chroot string
	srv    *http.Server
	exit   chan vmd.ExitStatus
	once   sync.Once
	hang   chan struct{}
	hung   bool
	mu     sync.Mutex
	status *vmd.ExitStatus
}

// StartProcess implements vmd.System: only the jailer is ever started.
func (f *FakeSystem) StartProcess(name string, args []string, stdout, stderr io.Writer) (vmd.Process, error) {
	if filepath.Base(name) != "jailer" {
		return nil, fmt.Errorf("vmdtest: unexpected process %s", name)
	}
	flags := map[string]string{}
	for i := 0; i+1 < len(args); i++ {
		if strings.HasPrefix(args[i], "--") && args[i] != "--" && !strings.HasPrefix(args[i+1], "--") {
			flags[args[i]] = args[i+1]
		}
	}
	id, execFile, base := flags["--id"], flags["--exec-file"], flags["--chroot-base-dir"]
	if filepath.Base(execFile) != "firecracker" {
		return nil, fmt.Errorf("vmdtest: exec file must be named firecracker, got %s", execFile)
	}
	if flags["--parent-cgroup"] != SelfCgroup {
		return nil, fmt.Errorf("vmdtest: --parent-cgroup must be run-vm's own cgroup %s, got %q", SelfCgroup, flags["--parent-cgroup"])
	}
	chroot := filepath.Join(base, "firecracker", id, "root")
	f.mu.Lock()
	f.nextPID++
	p := &Process{f: f, pid: f.nextPID, id: id, chroot: chroot, exit: make(chan vmd.ExitStatus, 1), hang: make(chan struct{})}
	f.procs[p.pid] = p
	f.byVM[id] = p
	f.mu.Unlock()
	procDir := f.Path("/proc/" + strconv.Itoa(p.pid))
	os.MkdirAll(filepath.Join(procDir, "task", strconv.Itoa(p.pid)), 0o755)
	os.WriteFile(filepath.Join(procDir, "comm"), []byte("firecracker\n"), 0o644)
	os.WriteFile(filepath.Join(procDir, "cgroup"), []byte("0::/llmgate.slice/llmgate-vm.slice/llmgate-vm@"+id+".service\n"), 0o644)
	f.writeProcState(p.pid, 'S')
	if err := p.boot(flags["--config-file"], flags["--api-sock"]); err != nil {
		if stderr != nil {
			fmt.Fprintf(stderr, "fake jailer: %v\n", err)
		}
		go p.finish(vmd.ExitStatus{Code: 1})
	}
	return p, nil
}

// boot checks the chroot the wrapper prepared, serves the API socket, logs a line and boots the fake guest.
func (p *Process) boot(configFile, apiSock string) error {
	for _, name := range []string{"vmlinux", "system.ext4", "data.ext4", "config.json", "run", "firecracker.log"} {
		if _, err := os.Stat(filepath.Join(p.chroot, name)); err != nil {
			return fmt.Errorf("chroot is missing %s", name)
		}
	}
	raw, err := os.ReadFile(filepath.Join(p.chroot, strings.TrimPrefix(configFile, "/")))
	if err != nil {
		return err
	}
	var cfg struct {
		BootSource struct {
			BootArgs string `json:"boot_args"`
		} `json:"boot-source"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return err
	}
	for _, f := range strings.Fields(cfg.BootSource.BootArgs) {
		if v, ok := strings.CutPrefix(f, "ip="); ok {
			p.ip, _, _ = strings.Cut(v, ":")
		}
	}
	ln, err := net.Listen("unix", filepath.Join(p.chroot, strings.TrimPrefix(apiSock, "/")))
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		hung := p.hung
		p.mu.Unlock()
		if hung {
			<-p.hang
			return
		}
		w.Write([]byte(`{"id":"` + p.id + `","state":"Running","app_name":"Firecracker"}`))
	})
	mux.HandleFunc("PUT /actions", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ActionType string `json:"action_type"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		if body.ActionType != "SendCtrlAltDel" {
			http.Error(w, "bad action", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		f := p.f
		f.mu.Lock()
		f.halts[p.id] = append(f.halts[p.id], "ctrl-alt-del")
		ignore := f.noCAD[p.id]
		f.mu.Unlock()
		if ignore {
			return
		}
		// The guest takes the Ctrl+Alt+Del reboot path and Firecracker exits (reboot=k).
		go func() { time.Sleep(10 * time.Millisecond); p.finish(vmd.ExitStatus{}) }()
	})
	p.srv = &http.Server{Handler: mux}
	go p.srv.Serve(ln)
	if w, err := os.OpenFile(filepath.Join(p.chroot, "firecracker.log"), os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
		fmt.Fprintf(w, "[anonymous-instance:main] Running Firecracker for %s\n", p.id)
		w.Close()
	}
	f := p.f
	f.mu.Lock()
	noBoot := f.noBoot[p.id]
	f.mu.Unlock()
	if !noBoot {
		go func() {
			time.Sleep(5 * time.Millisecond)
			ident, _ := f.Identity(p.id)
			addr := ""
			if f.OnBoot != nil {
				addr = f.OnBoot(p.id, p.ip, ident)
			}
			f.mu.Lock()
			if f.byVM[p.id] == p {
				f.booted[p.ip] = p.id
				f.sshAddr[p.id] = addr
			}
			f.mu.Unlock()
		}()
	}
	return nil
}

func (p *Process) finish(st vmd.ExitStatus) {
	p.once.Do(func() {
		p.mu.Lock()
		p.status = &st
		p.mu.Unlock()
		close(p.hang)
		if p.srv != nil {
			p.srv.Close()
		}
		f := p.f
		f.mu.Lock()
		if f.byVM[p.id] == p {
			delete(f.byVM, p.id)
			if f.booted[p.ip] == p.id {
				delete(f.booted, p.ip)
			}
		}
		delete(f.procs, p.pid)
		f.mu.Unlock()
		os.RemoveAll(f.Path("/proc/" + strconv.Itoa(p.pid)))
		if f.OnHalt != nil {
			f.OnHalt(p.id)
		}
		p.exit <- st
	})
}

// Pid implements vmd.Process.
func (p *Process) Pid() int { return p.pid }

// Wait implements vmd.Process.
func (p *Process) Wait() vmd.ExitStatus { return <-p.exit }

// Signal implements vmd.Process.
func (p *Process) Signal(sig syscall.Signal) error {
	if sig == 0 {
		return nil
	}
	f := p.f
	f.mu.Lock()
	f.halts[p.id] = append(f.halts[p.id], "signal "+sig.String())
	f.mu.Unlock()
	go p.finish(vmd.ExitStatus{Signal: sig})
	return nil
}

// Halts lists what was done to a VM's fake Firecrackers, in order: "ctrl-alt-del" for each SendCtrlAltDel it was sent,
// "signal <name>" for each signal.
func (f *FakeSystem) Halts(id string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.halts[id]...)
}

// IgnoreCtrlAltDel makes the VM's guest ignore SendCtrlAltDel (a guest that never shuts down on its own).
func (f *FakeSystem) IgnoreCtrlAltDel(id string, ignore bool) {
	f.mu.Lock()
	f.noCAD[id] = ignore
	f.mu.Unlock()
}

func (f *FakeSystem) writeProcState(pid int, state byte) {
	line := strconv.Itoa(pid) + " (firecracker) " + string(state) + " 1 1 1 0 -1 4194560 0 0 0 0\n"
	dir := f.Path("/proc/" + strconv.Itoa(pid))
	os.WriteFile(filepath.Join(dir, "stat"), []byte(line), 0o644)
	os.WriteFile(filepath.Join(dir, "task", strconv.Itoa(pid), "stat"), []byte(line), 0o644)
}

// SetProcState sets the state letter ('S', 'D', ...) /proc reports for the VM's fake Firecracker.
func (f *FakeSystem) SetProcState(id string, state byte) bool {
	p := f.proc(id)
	if p == nil {
		return false
	}
	f.writeProcState(p.pid, state)
	return true
}

// SetProcCgroup overwrites /proc/<pid>/cgroup of the VM's fake Firecracker (e.g. to model a reused pid).
func (f *FakeSystem) SetProcCgroup(id, content string) bool {
	p := f.proc(id)
	if p == nil {
		return false
	}
	os.WriteFile(f.Path("/proc/"+strconv.Itoa(p.pid)+"/cgroup"), []byte(content), 0o644)
	return true
}

func (f *FakeSystem) proc(id string) *Process {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.byVM[id]
}

// Running reports whether a fake Firecracker is running for the VM, and its pid.
func (f *FakeSystem) Running(id string) (int, bool) {
	p := f.proc(id)
	if p == nil {
		return 0, false
	}
	return p.pid, true
}

// Booted reports whether the VM's fake guest is up (its port 22 answers).
func (f *FakeSystem) Booted(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, v := range f.booted {
		if v == id {
			return true
		}
	}
	return false
}

// SSHAddr is the address OnBoot returned for the VM that owns ip (empty when that VM is not up).
func (f *FakeSystem) SSHAddr(ip string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	id, ok := f.booted[ip]
	if !ok {
		return ""
	}
	return f.sshAddr[id]
}

// SetBoot makes later launches of a VM boot (default) or never bring port 22 up.
func (f *FakeSystem) SetBoot(id string, boots bool) {
	f.mu.Lock()
	f.noBoot[id] = !boots
	f.mu.Unlock()
}

// Reboot makes the guest reboot: Firecracker exits 0 (reboot=k).
func (f *FakeSystem) Reboot(id string) bool {
	p := f.proc(id)
	if p == nil {
		return false
	}
	p.finish(vmd.ExitStatus{})
	return true
}

// Crash makes Firecracker exit with the given code.
func (f *FakeSystem) Crash(id string, code int) bool {
	p := f.proc(id)
	if p == nil {
		return false
	}
	p.finish(vmd.ExitStatus{Code: code})
	return true
}

// Poweroff sends the guest shutdown hook's vsock message; Firecracker keeps running until the wrapper ends it.
func (f *FakeSystem) Poweroff(id string) error {
	p := f.proc(id)
	if p == nil {
		return errors.New("not running")
	}
	c, err := net.Dial("unix", filepath.Join(p.chroot, "v.sock_"+strconv.Itoa(vmd.VsockShutdownPort)))
	if err != nil {
		return err
	}
	defer c.Close()
	_, err = io.WriteString(c, vmd.ShutdownMessage+"\n")
	return err
}

// Hang makes the VM's Firecracker API stop answering (the watchdog's case).
func (f *FakeSystem) Hang(id string) bool {
	p := f.proc(id)
	if p == nil {
		return false
	}
	p.mu.Lock()
	p.hung = true
	p.mu.Unlock()
	return true
}

// ---- helpers ----

// Tree lists the files under a node path (sorted, relative), for assertions.
func (f *FakeSystem) Tree(nodePath string) []string {
	var out []string
	base := f.Path(nodePath)
	filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
		if err == nil && p != base {
			rel, _ := filepath.Rel(base, p)
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	sort.Strings(out)
	return out
}

// ReadFile reads a node path.
func (f *FakeSystem) ReadFile(nodePath string) string {
	raw, _ := os.ReadFile(f.Path(nodePath))
	return string(raw)
}

// Lines splits text into non-empty lines.
func Lines(s string) []string {
	var out []string
	sc := bufio.NewScanner(strings.NewReader(s))
	for sc.Scan() {
		if l := strings.TrimSpace(sc.Text()); l != "" {
			out = append(out, l)
		}
	}
	return out
}
