// Package sitefiles 给固件测试定位官网发布给设备的静态文件，如组件清单及其签名。
//
// 这些文件的源码在源码仓库根的 website/public/：目录与 agents.cc 的 URL 根一一对应，官网构建时
// 原样复制发布。于是缺省目录是固件模块根的 ../website/public；环境变量 LLMGATE_SITE_PUBLIC
// 可改指别处。公开源码仓库 github.com/llm-net/agents-cc 不带 website/，那里这些测试按「文件
// 不在场」跳过。
package sitefiles

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// Env 是覆盖发布目录的环境变量名。
const Env = "LLMGATE_SITE_PUBLIC"

// Dir 返回发布目录（对应 agents.cc 的 URL 根）：设了 LLMGATE_SITE_PUBLIC 就用它，
// 否则是固件模块根的 ../website/public。
func Dir() string {
	if d := os.Getenv(Env); d != "" {
		return d
	}
	return filepath.Join(firmwareRoot(), "..", "website", "public")
}

// Path 把 URL 路径的各段拼成发布目录下的完整路径，如 Path("updates", "firmware", "stable.json")。
func Path(elem ...string) string {
	return filepath.Join(append([]string{Dir()}, elem...)...)
}

// Read 读发布目录下的文件；文件不在场时跳过测试并说明怎么接上发布目录，其他读错直接失败。
func Read(t testing.TB, elem ...string) []byte {
	t.Helper()
	path := Path(elem...)
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		Skip(t, path)
	}
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// Skip 以统一说明跳过测试：path 是没找到的发布文件。
func Skip(t testing.TB, path string) {
	t.Helper()
	t.Skipf("官网发布文件不在场（%s）：这些文件在源码仓库根的 website/public/（firmware/ 对应 ../website/public），别的位置设 %s 指向它；公开源码仓库不带 website/，跳过属预期", path, Env)
}

// firmwareRoot 返回固件模块根。正常构建下本文件的编译期路径是绝对路径，所在目录
// internal/sitefiles 向上两级就是模块根；
// -trimpath 构建拿不到绝对路径，改从工作目录向上找固件的 go.mod。
func firmwareRoot() string {
	if _, file, _, ok := runtime.Caller(0); ok && filepath.IsAbs(file) {
		return filepath.Dir(filepath.Dir(filepath.Dir(file)))
	}
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}
