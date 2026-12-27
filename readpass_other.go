//go:build !windows

package main

import (
	"os"
	"os/exec"
	"syscall"
)

// setupConsoleCodePage 非 Windows 无需切换控制台代码页。
func setupConsoleCodePage() {}

// tryLockFile 对文件取独占、立即失败的 advisory 锁（Unix flock）。
func tryLockFile(f *os.File) bool {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil
}

// unlockFile 释放 tryLockFile 取得的锁。
func unlockFile(f *os.File) {
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}

// readPasswordTTY 用 stty 关回显；非终端直接读一行。
func readPasswordTTY() (string, error) {
	if fi, err := os.Stdin.Stat(); err == nil && (fi.Mode()&os.ModeCharDevice) == 0 {
		return readLine() // 管道输入
	}
	// stty 不可用时退化为回显读取，但至少能走通
	if err := exec.Command("stty", "-echo").Run(); err == nil {
		defer exec.Command("stty", "echo").Run()
	}
	return readLine()
}
