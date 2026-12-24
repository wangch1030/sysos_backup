//go:build !windows

package image

import "sysos_backup/storage"

// ntfsCollector 在非 Windows 平台不支持（NTFS 卷原始访问依赖 Win32 FSCTL）。
type ntfsCollector struct{}

func (c *ntfsCollector) Name() string { return "NTFS 位图" }

func (c *ntfsCollector) UsedRanges(storage.ByteRange, SizeReaderAt) ([]storage.ByteRange, error) {
	return nil, ErrCollectorNotSupported
}

func (c *ntfsCollector) Verify(storage.ByteRange, []storage.ByteRange, SizeReaderAt) bool {
	return false
}
