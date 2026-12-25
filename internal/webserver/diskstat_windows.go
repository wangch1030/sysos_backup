//go:build windows

package webserver

import (
	"fmt"

	"golang.org/x/sys/windows"
)

// fsUsage 返回 path 所在磁盘的总字节与可用字节。
// Windows：GetDiskFreeSpaceEx（x/sys/windows，免 cgo）。
func fsUsage(path string) (total, free uint64, err error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, 0, err
	}
	var freeAvail, totalBytes, totalFree uint64
	if err := windows.GetDiskFreeSpaceEx(p, &freeAvail, &totalBytes, &totalFree); err != nil {
		return 0, 0, fmt.Errorf("GetDiskFreeSpaceEx %s: %w", path, err)
	}
	return totalBytes, freeAvail, nil
}
