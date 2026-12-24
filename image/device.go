package image

import (
	"errors"
	"fmt"
	"io"
	"os"
)

// SizeReaderAt 是镜像源/目标需要的最小能力：随机读写 + 已知大小。
// 常规文件天然满足；裸设备由平台相关代码包装（读取需扇区对齐，
// 我们的采集按扇区对齐区域、以扇区对齐长度读取，天然满足）。
type SizeReaderAt interface {
	io.ReaderAt
	Size() int64
}

// deviceSize 返回裸设备/文件的大小（字节）。
// 常规文件用 Stat；裸设备走平台 ioctl。未知类型返回错误。
func deviceSize(f *os.File) (int64, error) {
	fi, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if fi.Mode().IsRegular() {
		return fi.Size(), nil
	}
	return rawDeviceSize(f)
}

// OpenSource 打开镜像源：常规文件或裸设备（如 /dev/sda、\\.\PhysicalDrive1）。
func OpenSource(path string) (*os.File, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, fmt.Errorf("image: 打开源失败 %s: %w", path, err)
	}
	size, err := deviceSize(f)
	if err != nil {
		f.Close()
		return nil, 0, fmt.Errorf("image: 获取源大小失败 %s: %w", path, err)
	}
	if size <= 0 {
		f.Close()
		return nil, 0, fmt.Errorf("image: 源大小非法 %s: %d", path, size)
	}
	return f, size, nil
}

// OpenTarget 打开镜像目标（整体覆盖语义，由调用方确保目标设备/文件可安全覆写）。
// 常规文件不使用 O_TRUNC：恢复流程会按需 Truncate 到镜像大小，
// 保留未覆盖区域的原有内容正是 thin 恢复的语义。
func OpenTarget(path string) (*os.File, error) {
	fi, err := os.Stat(path)
	switch {
	case err == nil && fi.Mode().IsRegular():
		return os.OpenFile(path, os.O_WRONLY, 0)
	case err == nil:
		// 已存在的裸设备/非常规文件：只写打开（裸设备不可截断）
		return os.OpenFile(path, os.O_WRONLY, 0)
	case errors.Is(err, os.ErrNotExist):
		// 新文件
		return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	default:
		return nil, err
	}
}
