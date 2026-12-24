//go:build windows

package image

import (
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ioctlDiskGetLengthInfo 返回设备容量（64 位字节数，随 GET_LENGTH_INFORMATION）。
const ioctlDiskGetLengthInfo = 0x0007405C

// rawDeviceSize 用 IOCTL_DISK_GET_LENGTH_INFO 读取裸设备容量（字节）。
func rawDeviceSize(f *os.File) (int64, error) {
	var lengthInfo struct {
		Length        int64
		PartitionSize int64 // 若打开的是卷，则为分区大小
	}
	var returned uint32
	err := windows.DeviceIoControl(windows.Handle(f.Fd()), ioctlDiskGetLengthInfo,
		nil, 0,
		(*byte)(unsafe.Pointer(&lengthInfo)), uint32(unsafe.Sizeof(lengthInfo)),
		&returned, nil)
	if err != nil {
		return 0, fmt.Errorf("image: IOCTL_DISK_GET_LENGTH_INFO 失败: %w", err)
	}
	return lengthInfo.Length, nil
}
