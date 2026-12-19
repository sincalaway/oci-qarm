//go:build !windows

package main

import (
	"fmt"
	"os"
	"strings"
	"syscall"
)

// acquireLock 用 flock 保证同一台机器只跑一个 hunter（两个循环互相抢只会触发更多 429）。
// 进程退出/崩溃时内核自动释放锁，不会留下僵尸锁。
func acquireLock(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		b := make([]byte, 32)
		n, _ := f.ReadAt(b, 0)
		f.Close()
		return nil, fmt.Errorf("已有另一个 oci-hunter 在运行（pid %s）。同一租户只应运行一个实例", strings.TrimSpace(string(b[:n])))
	}
	_ = f.Truncate(0)
	_, _ = f.WriteAt([]byte(fmt.Sprintf("%d\n", os.Getpid())), 0)
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, nil
}
