//go:build darwin || dragonfly || freebsd || netbsd || openbsd

package backup

import (
	"os"
	"syscall"
	"time"
)

// ctimeOf 返回文件的 inode 变更时间（UnixNano），取不到时返回 0。
func ctimeOf(info os.FileInfo) int64 {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0
	}
	return time.Unix(st.Ctimespec.Sec, st.Ctimespec.Nsec).UnixNano()
}
