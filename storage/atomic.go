package storage

import (
	"os"
	"path/filepath"
	"runtime"
)

// writeFileAtomic 原子落盘：写入目标所在目录的临时文件 → fsync → rename 到目标名。
// 目标已存在时被替换。临时文件与目标在同一目录、同一文件系统上，rename 是原子的：
// 任意时刻看到的要么是完整的旧文件，要么是完整的新文件，不会出现半截内容。
func writeFileAtomic(dir, name string, data []byte) error {
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // rename 成功后临时文件已不存在，此为空操作

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, filepath.Join(dir, name))
}

// syncDir 对目录做 fsync，把"文件已 rename 进该目录"这一元数据变更持久化到磁盘。
// 只有 POSIX 支持（且需要）；Windows 上目录不支持 fsync，返回 nil。
func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
