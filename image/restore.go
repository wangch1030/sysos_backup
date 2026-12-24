package image

import (
	"fmt"
	"os"

	"sysos_backup/storage"
)

// RestoreOptions 镜像恢复的可选参数。
type RestoreOptions struct {
	// ZeroFill 为 true 时，分区范围内未存储的区域显式写零。
	// 默认 false（thin 恢复）：只写存储过的块，未写区域保留目标现状。
	// 功能正确性两者一致（文件系统不读取未分配簇的内容），thin 更快；
	// 对"必须清零残留数据"的场景（安全要求/老系统挑剔）开启 ZeroFill。
	ZeroFill bool

	// Progress 进度回调（可为 nil），按 500ms 节流，结束必再调一次。
	Progress func(written int64, total int64)
}

// Restore 把镜像恢复点写入 targetPath（裸设备或文件），返回写入字节数。
//
// 结构保真：头部/尾部结构区（保护性 MBR、GPT 头/表、备份头/表）按原始字节回放；
// 分区数据按块清单顺序重写；未存储区域默认不写（thin），保持目标现状。
// 目标必须 ≥ 镜像磁盘大小。
//
// 注意：本工具只负责字节级回放与结构回写。BMR 的最后一步是"能启动"——
// Windows 的 BCD/驱动注入、Linux 的 GRUB 重装需按 docs/design.md 的
// 裸机恢复清单执行（恢复介质里程碑）。
func Restore(repo *storage.Repo, id, targetPath string, opts RestoreOptions) (int64, error) {
	meta, err := repo.LoadImage(id)
	if err != nil {
		return 0, err
	}
	return RestoreImage(repo, meta, targetPath, opts)
}

// RestoreImage 与 Restore 相同，但恢复一个已加载的镜像元数据。
func RestoreImage(repo *storage.Repo, meta *storage.ImageMeta, targetPath string, opts RestoreOptions) (int64, error) {
	f, err := OpenTarget(targetPath)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	// 目标容量检查：常规文件按需扩展即可；裸设备不能小于镜像。
	if fi, err := f.Stat(); err == nil {
		switch {
		case fi.Mode().IsRegular():
			if err := f.Truncate(meta.DiskSize); err != nil {
				return 0, fmt.Errorf("image: 无法把目标扩展到镜像大小: %w", err)
			}
		case fi.Size() > 0 && fi.Size() < meta.DiskSize:
			return 0, fmt.Errorf("image: 目标 %s（%d 字节）小于镜像磁盘大小 %d", targetPath, fi.Size(), meta.DiskSize)
		}
	}

	var written int64
	writeRange := func(r storage.ByteRange) error {
		if r.Length == 0 {
			return nil
		}
		data, err := readRange(repo, meta, r)
		if err != nil {
			return err
		}
		if _, err := f.WriteAt(data, r.Offset); err != nil {
			return fmt.Errorf("image: 写入结构区 [%d,+%d) 失败: %w", r.Offset, r.Length, err)
		}
		written += int64(len(data))
		return nil
	}
	if err := writeRange(meta.Head); err != nil {
		return written, err
	}
	if err := writeRange(meta.Tail); err != nil {
		return written, err
	}

	for i := range meta.Extents {
		e := &meta.Extents[i]
		off := e.Offset
		for j := range e.Chunks {
			data, err := repo.GetChunk(e.Chunks[j].Digest)
			if err != nil {
				return written, err
			}
			if int64(len(data)) != int64(e.Chunks[j].RawLen) {
				return written, fmt.Errorf("image: 块 %s 长度与元数据不符 got=%d want=%d",
					e.Chunks[j].Digest[:8], len(data), e.Chunks[j].RawLen)
			}
			if _, err := f.WriteAt(data, off); err != nil {
				return written, fmt.Errorf("image: 写入数据失败 @%d: %w", off, err)
			}
			off += int64(len(data))
			written += int64(len(data))
		}
		if opts.Progress != nil {
			opts.Progress(written, meta.ImageExtentsBytes())
		}
	}

	if opts.ZeroFill {
		n, err := zeroFillPartitions(f, meta)
		if err != nil {
			return written, err
		}
		written += n
	}

	if err := f.Sync(); err != nil {
		return written, err
	}
	if opts.Progress != nil {
		opts.Progress(written, meta.ImageExtentsBytes())
	}
	return written, nil
}

// readRange 重建一段结构区：区域内按块清单（存于 Extents）读取。
// 结构区在元数据里就是普通 Extents（采集时与分区同路），这里按区间拼装。
func readRange(repo *storage.Repo, meta *storage.ImageMeta, r storage.ByteRange) ([]byte, error) {
	out := make([]byte, 0, r.Length)
	for i := range meta.Extents {
		e := &meta.Extents[i]
		if e.Offset+extentLen(e) <= r.Offset || e.Offset >= r.Offset+r.Length {
			continue // 与结构区无交集
		}
		if e.Offset < r.Offset || e.Offset+extentLen(e) > r.Offset+r.Length {
			return nil, fmt.Errorf("image: 区域 %v 与数据区重叠（元数据异常）", r)
		}
		for j := range e.Chunks {
			data, err := repo.GetChunk(e.Chunks[j].Digest)
			if err != nil {
				return nil, err
			}
			out = append(out, data...)
		}
	}
	if int64(len(out)) != r.Length {
		return nil, fmt.Errorf("image: 结构区 [%d,+%d) 不完整（got %d 字节）", r.Offset, r.Length, len(out))
	}
	return out, nil
}

// zeroFillPartitions 把分区范围内未被 Extents 覆盖的部分显式写零。
func zeroFillPartitions(f *os.File, meta *storage.ImageMeta) (int64, error) {
	covered := make([]storage.ByteRange, 0, len(meta.Extents))
	for i := range meta.Extents {
		e := &meta.Extents[i]
		covered = append(covered, storage.ByteRange{Offset: e.Offset, Length: extentLen(e)})
	}
	zeroBuf := make([]byte, storage.ImageBlockSize)
	var written int64
	for _, p := range meta.Layout.Partitions {
		if p.Extended {
			continue
		}
		for off := p.StartByte; off < p.EndByte; {
			var n int64 = storage.ImageBlockSize
			if off+n > p.EndByte {
				n = p.EndByte - off
			}
			if overlapsAny(covered, off, n) {
				off += n
				continue
			}
			if _, err := f.WriteAt(zeroBuf[:n], off); err != nil {
				return written, fmt.Errorf("image: 分区清零失败 @%d: %w", off, err)
			}
			written += n
			off += n
		}
	}
	return written, nil
}

func overlapsAny(ranges []storage.ByteRange, off, n int64) bool {
	for _, r := range ranges {
		if off < r.Offset+r.Length && r.Offset < off+n {
			return true
		}
	}
	return false
}

func extentLen(e *storage.ImageExtent) int64 {
	var n int64
	for _, c := range e.Chunks {
		n += int64(c.RawLen)
	}
	return n
}
