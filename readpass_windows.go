//go:build windows

package main

import (
	"os"

	"golang.org/x/sys/windows"
)

// setupConsoleCodePage 把 Windows 控制台输入/输出切到 UTF-8（65001）。
//
// 启动器 start.bat 是 GBK/CP936，Go 里的中文提示按 UTF-8 写进去会乱码；
// 更糟的是从 CP936 控制台读到的中文密码是 GBK 字节，直接喂给 bcrypt
// 就与网页端 UTF-8 密码哈希对不上。启动时切一次代码页两头都解决。
func setupConsoleCodePage() {
	_ = windows.SetConsoleOutputCP(65001)
	_ = windows.SetConsoleCP(65001) // 控制台输入代码页（Win32 名 SetConsoleCP）
}

// tryLockFile 对文件取独占、立即失败的文件锁（Windows LockFileEx）。
// 用于启动时确认 db 没有别的活实例占用。
func tryLockFile(f *os.File) bool {
	var ov windows.Overlapped
	err := windows.LockFileEx(
		windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, &ov,
	)
	return err == nil
}

// unlockFile 释放 tryLockFile 取得的锁。
func unlockFile(f *os.File) {
	var ov windows.Overlapped
	_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ov)
}

// readPasswordTTY 关掉控制台回显读一行；非控制台（管道）回退到普通读行。
func readPasswordTTY() (string, error) {
	h := windows.Handle(os.Stdin.Fd())
	var old uint32
	if err := windows.GetConsoleMode(h, &old); err != nil {
		return readLine() // 不是控制台，按管道处理
	}
	// 去掉回显位；Ctrl+C 仍然有效
	if err := windows.SetConsoleMode(h, old&^windows.ENABLE_ECHO_INPUT); err != nil {
		return readLine()
	}
	defer windows.SetConsoleMode(h, old)
	return readLine()
}
