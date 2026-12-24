//go:build linux

package image

import (
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// rawDeviceSize 用 BLKGETSIZE64 读取裸设备容量（字节）。
// 直接走 ioctl syscall：BLKGETSIZE64 的请求码按架构各不相同，
// x/sys 已按 GOOS/GOARCH 生成正确的常量。
func rawDeviceSize(f *os.File) (int64, error) {
	var n uint64
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), unix.BLKGETSIZE64, uintptr(unsafe.Pointer(&n)))
	if errno != 0 {
		return 0, fmt.Errorf("image: BLKGETSIZE64 失败: %w", errno)
	}
	return int64(n), nil
}
