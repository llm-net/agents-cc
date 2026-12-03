//go:build linux

package devd

// 文件监视的平台后端：inotify，只用 syscall（守护进程保持纯标准库）。一个监视会话一个 inotify 实例，
// 每个目录一个 watch、只看这一层，递归由会话自己展开。fd 开成非阻塞再交给 os.NewFile，读走 Go 的
// netpoller：关掉文件即唤醒阻塞中的读，会话结束时不会有 goroutine 卡在 read 上。

import (
	"encoding/binary"
	"errors"
	"os"
	"syscall"
)

// watchMask 只订结构变化与写完关闭：IN_MODIFY 不订——一直开着往里追加的日志会每次写都报一次，
// 写完关闭（IN_CLOSE_WRITE）与改名落地（IN_MOVED_TO）已经覆盖编辑器、开发工具与 git 的写法。
const watchMask = syscall.IN_CREATE | syscall.IN_DELETE | syscall.IN_MOVED_FROM | syscall.IN_MOVED_TO |
	syscall.IN_CLOSE_WRITE | syscall.IN_ATTRIB | syscall.IN_DELETE_SELF | syscall.IN_MOVE_SELF |
	syscall.IN_ONLYDIR | syscall.IN_EXCL_UNLINK

type inotify struct {
	fd int
	f  *os.File
}

func newNotifier() (notifier, error) {
	fd, err := syscall.InotifyInit1(syscall.IN_CLOEXEC | syscall.IN_NONBLOCK)
	if err != nil {
		return nil, &Error{Code: CodeWatchUnavailable, Msg: "主机不能创建 inotify 实例：" + err.Error()}
	}
	return &inotify{fd: fd, f: os.NewFile(uintptr(fd), "inotify")}, nil
}

func (n *inotify) add(dir string) (int, error) {
	wd, err := syscall.InotifyAddWatch(n.fd, dir, watchMask)
	if errors.Is(err, syscall.ENOSPC) {
		return 0, errWatchLimit
	}
	return wd, err
}

func (n *inotify) remove(wd int) {
	syscall.InotifyRmWatch(n.fd, uint32(wd))
}

func (n *inotify) read(buf []byte) ([]rawEvent, error) {
	size, err := n.f.Read(buf)
	if err != nil {
		return nil, err
	}
	var out []rawEvent
	for off := 0; off+syscall.SizeofInotifyEvent <= size; {
		wd := int32(binary.NativeEndian.Uint32(buf[off:]))
		mask := binary.NativeEndian.Uint32(buf[off+4:])
		nameLen := int(binary.NativeEndian.Uint32(buf[off+12:]))
		start := off + syscall.SizeofInotifyEvent
		off = start + nameLen
		if off > size {
			break
		}
		name := buf[start:off]
		for len(name) > 0 && name[len(name)-1] == 0 {
			name = name[:len(name)-1]
		}
		ev := rawEvent{wd: int(wd), name: string(name), dir: mask&syscall.IN_ISDIR != 0}
		switch {
		case mask&syscall.IN_Q_OVERFLOW != 0:
			ev.op = opOverflow
		case mask&(syscall.IN_IGNORED|syscall.IN_DELETE_SELF|syscall.IN_MOVE_SELF|syscall.IN_UNMOUNT) != 0:
			ev.op = opGone
		case mask&syscall.IN_CREATE != 0:
			ev.op = opCreate
		case mask&syscall.IN_MOVED_TO != 0:
			ev.op = opMoveTo
		case mask&syscall.IN_DELETE != 0:
			ev.op = opDelete
		case mask&syscall.IN_MOVED_FROM != 0:
			ev.op = opMoveFrom
		default:
			ev.op = opChange
		}
		out = append(out, ev)
	}
	return out, nil
}

func (n *inotify) close() { n.f.Close() }

// maxUserWatches 读这台主机给每个用户的 inotify watch 上限（读不到回 0）。
func maxUserWatches() int {
	b, err := os.ReadFile("/proc/sys/fs/inotify/max_user_watches")
	if err != nil {
		return 0
	}
	n := 0
	for _, c := range b {
		if c < '0' || c > '9' {
			break
		}
		n = n*10 + int(c-'0')
	}
	return n
}
