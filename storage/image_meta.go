package storage

import (
	"fmt"
)

// 块级镜像（系统备份）的元数据模型。
//
// 镜像按"区域"组织：磁盘 = 头部区（保护性 MBR + GPT 头 + 分区表）+ 各分区
// + 未分区空隙（不采集，恢复时保持不动）+ 尾部区（GPT 备份头/表）。
// 每个采集到的区域内部按固定块切分，全零块直接丢弃（恢复时按零处理），
// 其余块进入仓库去重；连续的非零块合并为 Extent（一段连续字节 + 有序块清单）。
// 元数据同样走"临时文件 → fsync → rename"与整体加密，与快照一致。

// ImageBlockSize 是镜像备份的固定块长（对齐设计见 docs/design.md）。
const ImageBlockSize = 4 << 20

// ImageVersion 是镜像元数据的格式版本。
const ImageVersion = 1

// ImageExtent 一段连续的已存储字节：从 Offset 起，按块顺序引用 Chunks。
// 各块 RawLen 之和即该段长度；末块可短于 ImageBlockSize。
type ImageExtent struct {
	Offset int64      `json:"offset"` // 磁盘内绝对偏移（字节）
	Chunks []ChunkRef `json:"chunks"`
}

// ImagePartition 分区记录（来自 GPT/MBR 解析，用于展示与排布理解）。
type ImagePartition struct {
	Index     int    `json:"index"` // 1 起的分区序号
	StartLBA  uint64 `json:"start_lba"`
	EndLBA    uint64 `json:"end_lba"` // 闭区间
	Type      string `json:"type"`    // 类型名或 GUID/类型字节
	Name      string `json:"name,omitempty"`
	Bootable  bool   `json:"bootable,omitempty"`
	Extended  bool   `json:"extended,omitempty"` // MBR 扩展分区（其 EBR 链在空隙中，v1 不单独采集）
	StartByte int64  `json:"start_byte"`
	EndByte   int64  `json:"end_byte"`
	Collector string `json:"collector,omitempty"` // 位图采集器名（空=整区采集兜底）
}

// ImageLayout 磁盘分区布局摘要。
type ImageLayout struct {
	Style          string           `json:"style"` // "gpt" | "mbr" | "none"
	SectorSize     uint32           `json:"sector_size"`
	DiskGUID       string           `json:"disk_guid,omitempty"`
	Partitions     []ImagePartition `json:"partitions,omitempty"`
	FirstUsableLBA uint64           `json:"first_usable_lba,omitempty"`
	LastUsableLBA  uint64           `json:"last_usable_lba,omitempty"`
	FullDiskScan   bool             `json:"full_disk_scan,omitempty"` // 无法可靠解析布局时退化为全盘扫描（仅零块检测跳空）
}

// ByteRange 一段字节区间（含头不含尾）。
type ByteRange struct {
	Offset int64 `json:"offset"`
	Length int64 `json:"length"`
}

// ImageStats 一次镜像备份的过程统计。
type ImageStats struct {
	BytesRead        int64 `json:"bytes_read"`         // 实际读取的分区/结构字节
	BytesUploaded    int64 `json:"bytes_uploaded"`     // 新块的原始字节数
	BytesStored      int64 `json:"bytes_stored"`       // 新块落盘字节数（压缩后）
	BytesDedupSaved  int64 `json:"bytes_dedup_saved"`  // 命中去重的原始字节数
	ZeroBytes        int64 `json:"zero_bytes"`         // 分区内全零块字节（未存储）
	SkippedGapBytes  int64 `json:"skipped_gap_bytes"`  // 未采集的未分区空隙字节
	SkippedFreeBytes int64 `json:"skipped_free_bytes"` // 位图采集器跳过的分区内空闲簇字节
	ChunksNew        int64 `json:"chunks_new"`         // 新写入仓库的块数
	ChunksReused     int64 `json:"chunks_reused"`      // 命中去重复用的块数
}

// ImageMeta 一次块级镜像备份的恢复点元数据。
type ImageMeta struct {
	Version    int           `json:"version"` // ImageVersion
	ID         string        `json:"id"`
	Time       int64         `json:"time"` // UnixNano
	Host       string        `json:"host"`
	Source     string        `json:"source"` // 设备路径或镜像文件路径
	DiskSize   int64         `json:"disk_size"`
	SectorSize uint32        `json:"sector_size"`
	Tag        string        `json:"tag,omitempty"`
	Layout     ImageLayout   `json:"layout"`
	Head       ByteRange     `json:"head"` // 保护性 MBR + GPT 头 + 分区表
	Tail       ByteRange     `json:"tail"` // GPT 备份头/表（MBR 布局为空）
	Extents    []ImageExtent `json:"extents,omitempty"`
	Notes      []string      `json:"notes,omitempty"` // 采集注记（位图变化、退化原因等）
	Stats      ImageStats    `json:"stats"`
}

// ImageExtentsBytes 返回镜像实际存储的字节合计（不含零块与空隙）。
func (m *ImageMeta) ImageExtentsBytes() (sum int64) {
	for i := range m.Extents {
		for _, c := range m.Extents[i].Chunks {
			sum += int64(c.RawLen)
		}
	}
	return sum
}

// Validate 校验镜像元数据是否自洽、安全（元数据属不可信输入，加载后必检）。
func (m *ImageMeta) Validate() error {
	if m.Version != ImageVersion {
		return fmt.Errorf("storage: 镜像格式版本不兼容 want=%d got=%d", ImageVersion, m.Version)
	}
	if !ValidSnapshotID(m.ID) {
		return fmt.Errorf("storage: 非法镜像 ID %.64q", m.ID)
	}
	if m.DiskSize <= 0 {
		return fmt.Errorf("storage: 镜像 %s 的磁盘大小非法 %d", m.ID, m.DiskSize)
	}
	if m.SectorSize != 512 && m.SectorSize != 1024 && m.SectorSize != 2048 && m.SectorSize != 4096 {
		return fmt.Errorf("storage: 镜像 %s 的扇区大小非法 %d", m.ID, m.SectorSize)
	}
	for _, r := range []ByteRange{m.Head, m.Tail} {
		if r.Length == 0 {
			continue
		}
		if r.Offset < 0 || r.Length < 0 || r.Offset+r.Length > m.DiskSize {
			return fmt.Errorf("storage: 镜像 %s 的结构区越界 [%d,+%d)", m.ID, r.Offset, r.Length)
		}
	}

	// Extents 必须有序、不重叠、不越界，块长合法且指纹合法（镜像不含零块指纹）。
	var prevEnd int64
	for i := range m.Extents {
		e := &m.Extents[i]
		if e.Offset < 0 {
			return fmt.Errorf("storage: 镜像 %s 的区域 %d 偏移非法 %d", m.ID, i, e.Offset)
		}
		if len(e.Chunks) == 0 {
			return fmt.Errorf("storage: 镜像 %s 的区域 %d 没有块", m.ID, i)
		}
		var length int64
		for j, c := range e.Chunks {
			if IsZeroDigest(c.Digest) || !ValidDigest(c.Digest) {
				return fmt.Errorf("storage: 镜像 %s 区域 %d 块 %d 指纹非法", m.ID, i, j)
			}
			if c.RawLen <= 0 || c.RawLen > ImageBlockSize {
				return fmt.Errorf("storage: 镜像 %s 区域 %d 块 %d 长度非法 %d", m.ID, i, j, c.RawLen)
			}
			length += int64(c.RawLen)
		}
		if e.Offset < prevEnd {
			return fmt.Errorf("storage: 镜像 %s 的区域 %d 与前一个区域重叠", m.ID, i)
		}
		if e.Offset+length > m.DiskSize {
			return fmt.Errorf("storage: 镜像 %s 的区域 %d 越出磁盘", m.ID, i)
		}
		prevEnd = e.Offset + length
	}
	return nil
}
