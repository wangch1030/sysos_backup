package image

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sort"

	"sysos_backup/storage"
)

// ext4 块分配位图解析：读取超级块与块组描述符，逐块组读位图，
// 把"已分配块"折算成字节范围交给采集管线。
//
// 安全设计：
//   - 位图本身包含全部已用块（文件数据、元数据、inode 表、日志、
//     以及位图/描述符自身——mke2fs 建盘时已把这些块标记为已分配），
//     因此按位图采集不会漏掉文件系统结构；
//   - bigalloc（簇分配）直接拒绝（退化为整区采集），避免粒度换算出错；
//   - 只解析、不校验校验和（metadata_csum 下的描述符校验和只用于写端）；
//   - 任何解析失败都返回错误，由调用方退化为整区采集（零块检测兜底）。
//
// 注意：位图是读取时刻的瞬时视图，采集期间不应有活跃写入
// （采集结束后由 Verify 复核）。生产环境建议对只读/离线源或 LVM 快照采集。

const (
	ext4SuperOffset = 1024 // 主超级块固定位于第 1024 字节
	ext4Magic       = 0xEF53

	// 特性位（不全部列出，只关心影响解析的）
	ext4FeatureFlexBG       = 0x00000200 // compat：柔性块组（描述符集中存放，不影响本实现）
	ext4Feature64Bit        = 0x00000080 // incompat：64 位块号（组描述符内含高位字）
	ext4FeatureBigalloc     = 0x00000200 // incompat：簇分配，拒绝
	ext4FeatureMetadataCsum = 0x00000400 // ro_compat：元数据校验和（描述符尺寸为 64）

	ext4Compat64DescSize = 64
	ext4LegacyDescSize   = 32
)

// ext4Collector 实现 ext2/ext3/ext4 的位图采集。
type ext4Collector struct{}

func (c *ext4Collector) Name() string { return "ext4 位图" }

// ext4Super 是解析后的超级块要点。
type ext4Super struct {
	BlockSize      int64
	BlocksCount    uint64
	BlocksPerGroup uint64
	FirstDataBlock uint64
	GroupCount     uint64
	DescSize       int
	Has64Bit       bool
	GDTBlock       uint64 // 组描述符表起始块
	UUID           [16]byte
}

func (c *ext4Collector) UsedRanges(region storage.ByteRange, src SizeReaderAt) ([]storage.ByteRange, error) {
	sb, err := readExt4Super(src, region.Offset)
	if err != nil {
		if errors.Is(err, errNotExt4) {
			return nil, ErrCollectorNotSupported // 不是 ext4：换下一个采集器
		}
		return nil, err // 是 ext4 但解析失败：整区兜底
	}
	return ext4UsedRanges(sb, region, src)
}

func (c *ext4Collector) Verify(region storage.ByteRange, before []storage.ByteRange, src SizeReaderAt) bool {
	sb, err := readExt4Super(src, region.Offset)
	if err != nil {
		return false
	}
	after, err := ext4UsedRanges(sb, region, src)
	if err != nil {
		return false
	}
	return rangesEqual(before, after)
}

var errNotExt4 = errors.New("不是 ext2/3/4（魔数不符）")

// readExt4Super 读取并校验超级块。base 是文件系统所在的分区起点
// （ext4 的所有内部偏移都是分区相对的）；魔数不符返回 errNotExt4。
func readExt4Super(src SizeReaderAt, base int64) (*ext4Super, error) {
	sb := make([]byte, 1024)
	if _, err := src.ReadAt(sb, base+ext4SuperOffset); err != nil && err != io.EOF {
		return nil, fmt.Errorf("ext4: 读取超级块失败: %w", err)
	}
	if binary.LittleEndian.Uint16(sb[56:58]) != ext4Magic {
		return nil, errNotExt4
	}
	logBlockSize := binary.LittleEndian.Uint32(sb[24:28])
	if logBlockSize > 6 { // 最大 1<<(10+6) = 64KiB
		return nil, fmt.Errorf("ext4: 块大小字段非法 %d", logBlockSize)
	}
	incompat := binary.LittleEndian.Uint32(sb[100:104])
	if incompat&ext4FeatureBigalloc != 0 {
		return nil, errors.New("ext4: 不支持 bigalloc 簇分配，退化为整区采集")
	}

	blockSize := int64(1) << (10 + logBlockSize)
	firstDataBlock := uint64(binary.LittleEndian.Uint32(sb[20:24]))
	if logBlockSize > 0 && firstDataBlock != 0 {
		// 块大小 >1KiB 时 first_data_block 必为 0
		return nil, errors.New("ext4: first_data_block 与块大小矛盾")
	}
	blocksPerGroup := uint64(binary.LittleEndian.Uint32(sb[32:36]))
	if blocksPerGroup == 0 {
		return nil, errors.New("ext4: blocks_per_group 为 0")
	}
	blocksCount := uint64(binary.LittleEndian.Uint32(sb[4:8])) |
		uint64(binary.LittleEndian.Uint32(sb[336:340]))<<32 // s_blocks_count_hi @0x150
	if blocksCount == 0 {
		return nil, errors.New("ext4: blocks_count 为 0")
	}

	// 组描述符：64bit 或 metadata_csum 特性下为 64 字节，否则 32 字节
	roCompat := binary.LittleEndian.Uint32(sb[104:108])
	descSize := ext4LegacyDescSize
	if incompat&ext4Feature64Bit != 0 || roCompat&ext4FeatureMetadataCsum != 0 {
		s := binary.LittleEndian.Uint16(sb[0xFE:0x100]) // s_desc_size @0xFE
		if s >= ext4Compat64DescSize && s <= 1024 {
			descSize = int(s)
		} else {
			descSize = ext4Compat64DescSize
		}
	}
	groupCount := (blocksCount - firstDataBlock + blocksPerGroup - 1) / blocksPerGroup
	gdtBlock := firstDataBlock + 1 // 超级块所在块的下一块

	return &ext4Super{
		BlockSize:      blockSize,
		BlocksCount:    blocksCount,
		BlocksPerGroup: blocksPerGroup,
		FirstDataBlock: firstDataBlock,
		GroupCount:     groupCount,
		DescSize:       descSize,
		Has64Bit:       incompat&ext4Feature64Bit != 0,
		GDTBlock:       gdtBlock,
		UUID:           [16]byte(sb[112:128]),
	}, nil
}

// ext4UsedRanges 逐块组读位图，返回分区数据区内"已分配块"的字节范围。
// 结果按偏移排序、合并；相邻已分配块会合并成大段，减少碎 Extent。
func ext4UsedRanges(sb *ext4Super, region storage.ByteRange, src SizeReaderAt) ([]storage.ByteRange, error) {
	// 组描述符表
	base := region.Offset // ext4 内部偏移以分区起点为 0
	gdtBytes := int64(sb.GroupCount) * int64(sb.DescSize)
	gdt := make([]byte, gdtBytes)
	if _, err := src.ReadAt(gdt, base+int64(sb.GDTBlock)*sb.BlockSize); err != nil && err != io.EOF {
		return nil, fmt.Errorf("ext4: 读取组描述符表失败: %w", err)
	}

	var ranges []storage.ByteRange
	bitmap := make([]byte, sb.BlockSize)
	for g := uint64(0); g < sb.GroupCount; g++ {
		desc := gdt[int(g)*sb.DescSize:]
		bgBlockBitmap := uint64(binary.LittleEndian.Uint32(desc[0:4]))
		// 高位字仅存在于 64bit 特性下（描述符偏移 48：__le32 bg_block_bitmap_hi）
		if sb.Has64Bit && sb.DescSize >= ext4Compat64DescSize {
			bgBlockBitmap |= uint64(binary.LittleEndian.Uint32(desc[48:52])) << 32
		}
		if bgBlockBitmap == 0 {
			return nil, fmt.Errorf("ext4: 组 %d 的位图块号为 0", g)
		}
		if _, err := src.ReadAt(bitmap, base+int64(bgBlockBitmap)*sb.BlockSize); err != nil && err != io.EOF {
			return nil, fmt.Errorf("ext4: 读取组 %d 位图失败: %w", g, err)
		}

		// 组 g 覆盖块 [g*bpg + fdb, (g+1)*bpg + fdb)，位 n ↔ 块 g*bpg + fdb + n
		first := g*sb.BlocksPerGroup + sb.FirstDataBlock
		last := first + sb.BlocksPerGroup // 开区间
		if last > sb.BlocksCount {
			last = sb.BlocksCount
		}
		for b := first; b < last; b++ {
			bit := b - first
			if bitmap[bit/8]&(1<<(bit%8)) == 0 {
				continue // 空闲块
			}
			// 块号 → 分区内字节偏移，再加分区基点得全盘绝对偏移
			start := base + int64(b)*sb.BlockSize
			end := start + sb.BlockSize
			// 与 region 求交（分区数据区可能小于文件系统全长——比如镜像源是
			// 含该文件系统的整盘时 region 是分区区；位图是文件系统自己的视角）
			if end <= region.Offset || start >= region.Offset+region.Length {
				continue
			}
			if start < region.Offset {
				start = region.Offset
			}
			if end > region.Offset+region.Length {
				end = region.Offset + region.Length
			}
			ranges = append(ranges, storage.ByteRange{Offset: start, Length: end - start})
		}
	}

	// 范围已在读取时裁剪进 region；这里把逐块范围合并为连续段
	sort.Slice(ranges, func(i, j int) bool { return ranges[i].Offset < ranges[j].Offset })
	merged := make([]storage.ByteRange, 0, len(ranges)/8+1)
	for _, r := range ranges {
		if n := len(merged); n > 0 && r.Offset == merged[n-1].Offset+merged[n-1].Length {
			merged[n-1].Length += r.Length
			continue
		}
		merged = append(merged, r)
	}

	// 安全校验：已用合计不应超过分区本身大小
	if rangesBytes(merged) > region.Length {
		return nil, fmt.Errorf("ext4: 位图已用字节 %d 超过分区大小 %d", rangesBytes(merged), region.Length)
	}
	return merged, nil
}

// ext4FSUUID 返回文件系统 UUID（展示用，仅诊断）。base 为分区起点。
func ext4FSUUID(src SizeReaderAt, base int64) string {
	sb := make([]byte, 256)
	if _, err := src.ReadAt(sb, base+ext4SuperOffset); err != nil {
		return ""
	}
	if !bytes.Equal(sb[56:58], []byte{0x53, 0xEF}) {
		return ""
	}
	return fmt.Sprintf("%x-%x-%x-%x-%x", sb[112:116], sb[116:118], sb[118:120], sb[120:122], sb[122:128])
}
