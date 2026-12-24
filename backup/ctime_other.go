//go:build !linux && !darwin && !dragonfly && !freebsd && !netbsd && !openbsd

package backup

import "os"

// ctimeOf 在没有 inode 变更时间的平台（如 Windows）上返回 0，
// 变化检测随之退化为只比较大小、修改时间与权限位。
func ctimeOf(os.FileInfo) int64 { return 0 }
