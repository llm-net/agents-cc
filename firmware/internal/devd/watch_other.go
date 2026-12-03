//go:build !linux

package devd

// 守护进程只交付 Linux；别的平台只保证包能编译，文件监视答「不支持」，界面退回手动刷新。

func newNotifier() (notifier, error) {
	return nil, &Error{Code: CodeWatchUnavailable, Msg: "此平台不支持文件监视"}
}

func maxUserWatches() int { return 0 }
