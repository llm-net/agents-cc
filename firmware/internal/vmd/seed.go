package vmd

// 数据盘种子（docs/firmware/hosts.md#vm-主机行）：vmd 用 `mke2fs -t ext4 -d <种子目录>` 直接生成数据盘，不需要挂载。数据盘根目录就是 VM 里的
// /home，种子预置：
//
//	.llmgate-vm/                      root、0700
//	  ssh_host_ed25519_key            root、0600：设备生成的主机私钥（OpenSSH 格式），sshd 的 HostKey 指向它
//	  ssh_host_ed25519_key.pub        root、0644
//	  hostname                        root、0644
//	dev/                              uid/gid 1000、0700（VM 里的 /home/dev）
//	  .ssh/                           1000、0700
//	    authorized_keys               1000、0600：与设备证书公钥逐字相同的那一行
//
// 身份放在数据盘上，重建系统盘后主机公钥不变。主机私钥只随建 VM 的请求到这里一次：种子建在 tmpfs（运行目录）
// 下一个 root、0700 的临时目录里（seed-<id>-*/home）——种子里的 dev/ 属 uid 1000，节点上恰好是 1000 的账号若能
// 走到它，就能在 mke2fs 之前往 VM 的家目录里塞东西；外层 0700 挡住任何非 root 账号。mke2fs 之后先覆写私钥再删掉；
// 私钥不进日志、错误与参数（§15.1）。

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// validateIdentity 校验建 VM 请求里的三样身份材料的形状，并确认私钥与公钥是一对（不回显任何内容）。
func validateIdentity(req CreateVMRequest) error {
	pub := strings.Fields(req.HostKeyPublic)
	if len(pub) != 2 || pub[0] != "ssh-ed25519" || strings.ContainsAny(req.HostKeyPublic, "\r\n") {
		return newErr(CodeInvalid, "主机公钥须是一行不带注释的 ssh-ed25519 公钥")
	}
	pubBlob, err := base64.StdEncoding.DecodeString(pub[1])
	if err != nil {
		return newErr(CodeInvalid, "主机公钥不是合法的 base64")
	}
	privPub, err := openSSHPrivatePublic(req.HostKeyPrivate)
	if err != nil {
		return err
	}
	if !bytes.Equal(pubBlob, privPub) {
		return newErr(CodeInvalid, "主机私钥与主机公钥不是一对")
	}
	ak := req.AuthorizedKey
	if ak == "" || len(ak) > 16<<10 || strings.ContainsAny(ak, "\r\n") || len(strings.Fields(ak)) < 2 {
		return newErr(CodeInvalid, "授权公钥须是一行 authorized_keys")
	}
	if f := strings.Fields(ak)[0]; !strings.HasPrefix(f, "ssh-") && !strings.HasPrefix(f, "ecdsa-") && !strings.HasPrefix(f, "sk-") {
		return newErr(CodeInvalid, "授权公钥须是一行 authorized_keys")
	}
	return nil
}

// openSSHPrivatePublic 解 OpenSSH 格式私钥（openssh-key-v1、不加密、一把 ed25519），回其中的公钥 blob。
func openSSHPrivatePublic(pemText string) ([]byte, error) {
	bad := newErr(CodeInvalid, "主机私钥须是未加密的 OpenSSH 格式 ed25519 私钥")
	block, rest := pem.Decode([]byte(pemText))
	if block == nil || block.Type != "OPENSSH PRIVATE KEY" || len(bytes.TrimSpace(rest)) != 0 {
		return nil, bad
	}
	const magic = "openssh-key-v1\x00"
	b := block.Bytes
	if !bytes.HasPrefix(b, []byte(magic)) {
		return nil, bad
	}
	b = b[len(magic):]
	next := func() ([]byte, bool) {
		if len(b) < 4 {
			return nil, false
		}
		n := binary.BigEndian.Uint32(b)
		if uint64(n) > uint64(len(b)-4) {
			return nil, false
		}
		out := b[4 : 4+n]
		b = b[4+n:]
		return out, true
	}
	cipher, ok1 := next()
	kdf, ok2 := next()
	_, ok3 := next()
	if !ok1 || !ok2 || !ok3 || string(cipher) != "none" || string(kdf) != "none" || len(b) < 4 {
		return nil, bad
	}
	if binary.BigEndian.Uint32(b) != 1 {
		return nil, bad
	}
	b = b[4:]
	pub, ok := next()
	if !ok {
		return nil, bad
	}
	// 公钥 blob 自己以 string "ssh-ed25519" 开头。
	if len(pub) < 4+11 || string(pub[4:4+11]) != "ssh-ed25519" {
		return nil, bad
	}
	return pub, nil
}

// buildSeed 在 dir 下摆出数据盘种子。dir 须已存在（root、0700）。
func buildSeed(sys System, dir string, req CreateVMRequest) error {
	type entry struct {
		rel  string
		dir  bool
		data string
		mode os.FileMode
		uid  int
	}
	key := req.HostKeyPrivate
	if !strings.HasSuffix(key, "\n") {
		key += "\n"
	}
	entries := []entry{
		{rel: GuestStateDir, dir: true, mode: 0o700},
		{rel: GuestStateDir + "/" + GuestHostKeyFile, data: key, mode: 0o600},
		{rel: GuestStateDir + "/" + GuestHostKeyFile + ".pub", data: req.HostKeyPublic + "\n", mode: 0o644},
		{rel: GuestStateDir + "/" + GuestHostnameFile, data: req.Hostname + "\n", mode: 0o644},
		{rel: GuestUser, dir: true, mode: 0o700, uid: GuestUID},
		{rel: GuestUser + "/.ssh", dir: true, mode: 0o700, uid: GuestUID},
		{rel: GuestUser + "/.ssh/authorized_keys", data: req.AuthorizedKey + "\n", mode: 0o600, uid: GuestUID},
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		return err
	}
	if err := sys.Chown(dir, 0, 0); err != nil {
		return err
	}
	for _, e := range entries {
		p := filepath.Join(dir, filepath.FromSlash(e.rel))
		if e.dir {
			if err := os.Mkdir(p, e.mode); err != nil {
				return err
			}
		} else if err := os.WriteFile(p, []byte(e.data), e.mode); err != nil {
			return err
		}
		if err := os.Chmod(p, e.mode); err != nil {
			return err
		}
		if err := sys.Chown(p, e.uid, e.uid); err != nil {
			return err
		}
	}
	return nil
}

// wipeSeed 覆写种子里的私钥再删掉整个目录。
func wipeSeed(dir string) {
	p := filepath.Join(dir, GuestStateDir, GuestHostKeyFile)
	if f, err := os.OpenFile(p, os.O_WRONLY, 0); err == nil {
		if st, err := f.Stat(); err == nil {
			f.Write(make([]byte, st.Size()))
			f.Sync()
		}
		f.Close()
	}
	os.RemoveAll(dir)
}

// seedHome 是种子临时目录里真正交给 mke2fs -d 的那一层（数据盘根目录，VM 里的 /home）。
const seedHome = "home"

// makeDataDisk 建数据盘：diskGiB 的稀疏文件，mke2fs -d 按种子生成 ext4。seedParent 是种子临时目录的上级（tmpfs）。
func makeDataDisk(ctx context.Context, sys System, seedParent, disk string, diskGiB int, req CreateVMRequest) error {
	if err := os.MkdirAll(seedParent, 0o711); err != nil {
		return err
	}
	// MkdirTemp 建出的目录是 0700、属 root（vmd 以 root 运行）；再显式收紧一次，不依赖 umask。
	wrap, err := os.MkdirTemp(seedParent, "seed-"+req.ID+"-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(wrap)
	if err := os.Chmod(wrap, 0o700); err != nil {
		return err
	}
	seed := filepath.Join(wrap, seedHome)
	if err := os.Mkdir(seed, 0o700); err != nil {
		return err
	}
	defer wipeSeed(seed)
	if err := buildSeed(sys, seed, req); err != nil {
		return fmt.Errorf("摆种子目录：%w", err)
	}
	f, err := os.OpenFile(disk, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	err = f.Truncate(int64(diskGiB) << 30)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(disk)
		return err
	}
	if _, err := sys.Run(ctx, nil, "mke2fs", MkfsArgs(seed, disk)...); err != nil {
		os.Remove(disk)
		var ce *CommandError
		if errors.As(err, &ce) {
			return fmt.Errorf("mke2fs 失败（退出码 %d）", ce.Code)
		}
		return fmt.Errorf("mke2fs 失败")
	}
	return nil
}

// MkfsArgs 是生成数据盘的 mke2fs 参数：稀疏文件上 lazy 初始化（新文件读出来本就是零），不留 root 保留块，
// 根目录属 root。
func MkfsArgs(seed, disk string) []string {
	return []string{"-t", "ext4", "-F", "-q", "-m", "0", "-L", "llmgate-data",
		"-E", "lazy_itable_init=1,lazy_journal_init=1,root_owner=0:0", "-d", seed, disk}
}
