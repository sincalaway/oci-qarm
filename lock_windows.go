//go:build windows

package main

import (
	"fmt"
	"os"
)

// Windows 下用独占创建文件实现简单互斥。
func acquireLock(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return nil, fmt.Errorf("锁文件 %s 已存在：可能已有 oci-hunter 在运行（若确认没有，删除该文件后重试）", path)
	}
	fmt.Fprintf(f, "%d\n", os.Getpid())
	return func() { f.Close(); _ = os.Remove(path) }, nil
}
