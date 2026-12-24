//go:build !linux && !windows

package image

import (
	"errors"
	"os"
)

// rawDeviceSize 在未支持的平台上不可用。
func rawDeviceSize(*os.File) (int64, error) {
	return 0, errors.New("image: 当前平台不支持裸设备备份（可备份常规文件镜像）")
}
