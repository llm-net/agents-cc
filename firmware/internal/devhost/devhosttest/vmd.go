package devhosttest

// The Firecracker-node side of a fake Host: when the device installs llmgate-vmd (the privileged install script),
// the fake runs the real vmd.Install against a vmdtest.FakeSystem and serves a real in-process vmd.Server; the
// forward channel to /run/llmgate-vmd/vmd.sock reaches it. When a VM boots on the fake node (the fake Firecracker in
// vmdtest), a nested fake Host is started with the identity vmd seeded on the VM's data disk — the device-generated
// host key and the authorized_keys line, user dev with passwordless sudo — and the node's direct-tcpip forward to
// <VM IP>:22 connects to it. The nested host behaves like any worker fake (devd install, tools, workspaces), so the
// whole "create VM -> provision via the node -> install devd -> ..." flow runs offline.
//
// Strings in this file are English (see fake.go).

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/llm-net/llm-gate/firmware/internal/vmd"
	"github.com/llm-net/llm-gate/firmware/internal/vmd/vmdtest"
)

// VMNode is the fake Firecracker node behind a Host (see Host.VMNode).
type VMNode struct {
	h   *Host
	sys *vmdtest.FakeSystem

	mu        sync.Mutex
	srv       *vmd.Server
	ln        net.Listener
	hs        *http.Server
	installed bool
	user      string
	binary    []byte
	vms       map[string]*Host
	vmOpts    func(id string, opt Options) Options
}

var (
	vmNodesMu  sync.Mutex
	vmNodes    = map[*Host]*VMNode{}
	vmNodeOpts = map[*Host]vmdtest.Options{}
)

// SetVMNodeOptions sets the node facts (CPU, memory, KVM, routes ...) of the fake Firecracker node; call it before
// the first VMNode / install.
func (h *Host) SetVMNodeOptions(o vmdtest.Options) {
	vmNodesMu.Lock()
	vmNodeOpts[h] = o
	vmNodesMu.Unlock()
}

// VMNode returns the fake Firecracker node side of this host, creating it on first use.
func (h *Host) VMNode() *VMNode {
	vmNodesMu.Lock()
	defer vmNodesMu.Unlock()
	if n := vmNodes[h]; n != nil {
		return n
	}
	n := &VMNode{h: h, sys: vmdtest.New(h.t, vmNodeOpts[h]), vms: map[string]*Host{}}
	n.sys.OnBoot = n.boot
	vmNodes[h] = n
	h.t.Cleanup(func() {
		n.stopServer()
		vmNodesMu.Lock()
		delete(vmNodes, h)
		delete(vmNodeOpts, h)
		vmNodesMu.Unlock()
	})
	return n
}

// HasVMNode reports whether the fake Firecracker node side of this host was ever created.
func (h *Host) HasVMNode() bool { return h.existingVMNode() != nil }

func (h *Host) existingVMNode() *VMNode {
	vmNodesMu.Lock()
	defer vmNodesMu.Unlock()
	return vmNodes[h]
}

// System is the fake node OS (drive guests with Reboot / Poweroff / Crash / Hang, inspect commands and files).
func (n *VMNode) System() *vmdtest.FakeSystem { return n.sys }

// Server is the in-process vmd (nil until installed).
func (n *VMNode) Server() *vmd.Server {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.srv
}

// Installed reports whether llmgate-vmd is installed on the fake node.
func (n *VMNode) Installed() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.installed
}

// InstalledAs is the --user vmd was installed for; InstalledBinary the uploaded binary.
func (n *VMNode) InstalledAs() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.user
}

// InstalledBinary is the binary the device uploaded for vmd.
func (n *VMNode) InstalledBinary() []byte {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.binary
}

// VMHost is the nested fake host of a VM (nil until that VM first booted).
func (n *VMNode) VMHost(id string) *Host {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.vms[id]
}

// SetVMOptions customises the nested fake hosts started for VMs (tools, repos, gate ...). The identity fields
// (Username, HostKey, AuthorizedKeys, SudoNoPasswd) are filled in before fn sees opt.
func (n *VMNode) SetVMOptions(fn func(id string, opt Options) Options) {
	n.mu.Lock()
	n.vmOpts = fn
	n.mu.Unlock()
}

// Provision installs a Firecracker release and a complete VM image on the installed fake node (straight through the
// in-process vmd, as if they had been uploaded).
func (n *VMNode) Provision(fcVersion, imageVersion string) {
	srv := n.Server()
	if srv == nil {
		n.h.t.Fatal("devhosttest: vmd is not installed on the fake node")
	}
	vmdtest.Provision(n.h.t, srv.Handler(), fcVersion, imageVersion)
}

func (n *VMNode) install(user string, bin []byte) error {
	if _, err := vmd.Install(context.Background(), n.sys, vmd.InstallOptions{User: user}); err != nil {
		return err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.installed, n.user, n.binary = true, user, bin
	if n.srv != nil {
		return nil
	}
	srv, err := vmd.New(vmd.Options{
		Sys: n.sys, Version: "fake", BootTimeout: 5 * time.Second, StopTimeout: 2 * time.Second,
		PollInterval: 10 * time.Millisecond, WatchdogInterval: -1,
	})
	if err != nil {
		return err
	}
	srv.Start()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		srv.Stop()
		return err
	}
	n.srv, n.ln = srv, ln
	n.hs = &http.Server{Handler: srv.Handler(), ErrorLog: log.New(io.Discard, "", 0)}
	go n.hs.Serve(ln)
	return nil
}

func (n *VMNode) uninstall() error {
	if err := vmd.Uninstall(context.Background(), n.sys, vmd.UninstallOptions{}); err != nil {
		return err
	}
	n.stopServer()
	n.mu.Lock()
	n.installed = false
	n.mu.Unlock()
	return nil
}

func (n *VMNode) stopServer() {
	n.sys.StopAll()
	n.mu.Lock()
	srv, hs := n.srv, n.hs
	n.srv, n.hs, n.ln = nil, nil, nil
	n.mu.Unlock()
	if hs != nil {
		hs.Close()
	}
	if srv != nil {
		srv.Stop()
	}
}

// boot starts (once per VM) the nested fake host carrying the identity vmd seeded on the VM's data disk.
func (n *VMNode) boot(id, ip string, ident vmdtest.Identity) string {
	n.mu.Lock()
	vmh, fn := n.vms[id], n.vmOpts
	n.mu.Unlock()
	if vmh == nil {
		signer, err := ssh.ParsePrivateKey([]byte(ident.HostKeyPrivate))
		if err != nil {
			n.h.t.Errorf("devhosttest: VM %s has no usable seeded host key: %v", id, err)
			return ""
		}
		opt := Options{Username: vmd.GuestUser, SudoNoPasswd: true, Arch: "x86_64", HostKey: signer,
			AuthorizedKeys: []string{strings.TrimSpace(ident.AuthorizedKeys)}}
		if fn != nil {
			opt = fn(id, opt)
		}
		vmh = New(n.h.t, opt)
		n.mu.Lock()
		if existing := n.vms[id]; existing != nil {
			vmh = existing
		} else {
			n.vms[id] = vmh
		}
		n.mu.Unlock()
	}
	addr, port := vmh.Addr()
	return net.JoinHostPort(addr, strconv.Itoa(port))
}

// vmForward handles the node's forward channels that belong to the Firecracker node: the vmd socket and
// direct-tcpip to a running VM's port 22.
func (h *Host) vmForward(network, address string) (net.Conn, bool, error) {
	switch {
	case network == "unix" && address == vmd.DefaultSocket:
		h.mu.Lock()
		h.sockets = append(h.sockets, address)
		h.mu.Unlock()
		n := h.existingVMNode()
		if n == nil {
			return nil, true, errors.New("connect failed: No such file or directory")
		}
		n.mu.Lock()
		ln, installed := n.ln, n.installed
		n.mu.Unlock()
		if !installed || ln == nil {
			return nil, true, errors.New("connect failed: No such file or directory")
		}
		c, err := net.Dial("tcp", ln.Addr().String())
		return c, true, err
	case network == "tcp":
		host, port, err := net.SplitHostPort(address)
		n := h.existingVMNode()
		if err != nil || n == nil || port != strconv.Itoa(vmd.GuestSSHPort) {
			return nil, false, nil
		}
		addr := n.sys.SSHAddr(host)
		if addr == "" {
			return nil, true, errors.New("connect: connection refused")
		}
		c, err := net.Dial("tcp", addr)
		return c, true, err
	}
	return nil, false, nil
}

// vmdCommand interprets the privileged `llmgate-vmd install|uninstall` scripts (through sudo like the other daemons).
func (h *Host) vmdCommand(command, stdin string) (stdout, stderr string, code int, handled bool) {
	if !strings.Contains(command, vmd.DefaultBinPath) {
		return "", "", 0, false
	}
	script := command
	switch {
	case strings.HasPrefix(command, "sudo -S -p '' "):
		if h.opt.NoSudo {
			return "", "", 127, true
		}
		if line, _, _ := strings.Cut(stdin, "\n"); line != h.opt.Password {
			return "", "Sorry, try again.\n", 1, true
		}
		script = strings.TrimPrefix(command, "sudo -S -p '' ")
	case strings.HasPrefix(command, "sudo -n "):
		if h.opt.NoSudo {
			return "", "", 127, true
		}
		if !h.SSH.SudoNoPasswd() {
			return "", "sudo: a password is required\n", 1, true
		}
		script = strings.TrimPrefix(command, "sudo -n ")
	}
	script = strings.TrimSuffix(strings.TrimPrefix(script, "/bin/sh -c '"), "'")
	switch {
	case strings.Contains(script, vmd.DefaultBinPath+" install "):
		userM, binM := userRE.FindStringSubmatch(script), binRE.FindStringSubmatch(script)
		if userM == nil || binM == nil {
			return "", "bad install script\n", 2, true
		}
		h.mu.Lock()
		bin, ok := h.files[binM[1]]
		delete(h.files, binM[1])
		h.mu.Unlock()
		if !ok {
			return "", "install: cannot stat '" + binM[1] + "'\n", 1, true
		}
		if err := h.VMNode().install(userM[1], bin); err != nil {
			return "", "llmgate-vmd install: " + err.Error() + "\n", 1, true
		}
		return "socket=" + vmd.DefaultSocket + "\nunit=" + vmd.UnitPath + "\nvm_unit=" + vmd.VMUnitPath + "\nstate_dir=" + vmd.DefaultStateDir + "\n", "", 0, true
	case strings.Contains(script, vmd.DefaultBinPath+" uninstall"):
		n := h.existingVMNode()
		if n == nil {
			return "", "", 0, true
		}
		if err := n.uninstall(); err != nil {
			return "", "llmgate-vmd uninstall: " + err.Error() + "\n", 1, true
		}
		return "", "", 0, true
	}
	h.t.Errorf("fake host got an unrecognized vmd script: %q", script)
	return "", "", 127, true
}
