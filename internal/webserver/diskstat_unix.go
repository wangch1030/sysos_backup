//go:build !windows

package webserver

import (
	"fmt"
	"syscall"
)

// fsUsage 返回 path 所在文件系统的总字节与可用字节。
// Unix：statfs（Bavail 对 root 保留块更保守，口径合适）。
func fsUsage(path string) (total, free uint64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, fmt.Errorf("statfs %s: %w", path, err)
	}
	bs := uint64(st.Bsize)
	return bs * uint64(st.Blocks), bs * uint64(st.Bavail), nil
}
