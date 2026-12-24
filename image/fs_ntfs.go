package image

import (
	"encoding/binary"
	"errors"
	"fmt"

	"sysos_backup/storage"
)

// NTFS 纯逻辑部分：MFT 记录 fixup、$DATA 属性的 runlist 解码、
// 分配位图 → 字节范围折算。平台无关，单元测试覆盖。
// Windows 侧的卷句柄/FSCTL 胶水见 fs_ntfs_windows.go。

// ErrCollectorNotSupported 表示"该源不是本采集器支持的文件系统（或无法访问）"，
// 调用方应继续尝试下一个采集器，而不是退化为整区采集。
var ErrCollectorNotSupported = errors.New("collector: 不支持此源")

// ntfsAttrData 是 $DATA（0x80）非驻留属性的运行列表。
const ntfsAttrData = 0x80

// vcnRun 一段连续分配：从 LCN start 起、长 lengthLCN 个簇。
type vcnRun struct {
	StartLCN int64 // 可为负：稀疏/压缩的空洞（无物理簇）
	Length   uint64
}

// applyMFTFixup 应用 MFT 记录的更新序列数组（USA）：
// 每个扇区末 2 字节在写盘时被替换为 USN，真实值保存在 USA 里，
// 读取后必须换回。record 为完整记录；usaOffset 是 USA 偏移；
// usaCount 是 USA 项数（含首个 USN 字）；sectorSize 是卷扇区大小。
func applyMFTFixup(record []byte, usaOffset, usaCount uint16, sectorSize int) error {
	if usaCount == 0 {
		return nil
	}
	usaLen := int(usaCount) * 2
	if int(usaOffset)+usaLen > len(record) {
		return fmt.Errorf("ntfs: USA 超出记录边界")
	}
	usa := record[usaOffset : usaOffset+uint16(usaLen)]
	if sectorSize <= 0 || usaLen != (len(record)/sectorSize+1)*2 {
		return fmt.Errorf("ntfs: USA 项数 %d 与记录 %d 字节/扇区 %d 不符", usaCount, len(record), sectorSize)
	}
	for i := 1; i < int(usaCount); i++ {
		secEnd := i * sectorSize
		if secEnd > len(record) || secEnd-2 < 0 {
			return fmt.Errorf("ntfs: fixup 扇区边界越界")
		}
		if !bytesEqual(record[secEnd-2:secEnd], usa[0:2]) {
			return fmt.Errorf("ntfs: USN 不匹配，记录已损坏")
		}
		copy(record[secEnd-2:secEnd], usa[i*2:i*2+2])
	}
	return nil
}

func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// decodeRunlist 解码 NTFS runlist（变长编码）：
// 头字节低 4 位=偏移字段长度 m，高 4 位=长度字段长度 n；
// 长度为无符号变长，偏移为有符号变长（沿用上一段的 LCN 增量）；
// 0x00 结束。
func decodeRunlist(runs []byte) ([]vcnRun, error) {
	var out []vcnRun
	prev := int64(0)
	i := 0
	for i < len(runs) {
		head := runs[i]
		if head == 0 {
			break // 结束
		}
		m := int(head & 0x0F)
		n := int(head >> 4)
		i++
		if m == 0 || n == 0 || i+m+n > len(runs) {
			return nil, errors.New("ntfs: runlist 编码非法")
		}
		length := uint64(0)
		for k := 0; k < n; k++ {
			length |= uint64(runs[i+k]) << (8 * k)
		}
		i += n
		offset := int64(0)
		for k := 0; k < m; k++ {
			offset |= int64(runs[i+k]) << (8 * k)
		}
		i += m
		// 符号扩展（m 字节补码）
		if m < 8 && offset&(1<<(8*m-1)) != 0 {
			offset -= int64(1) << (8 * m)
		}
		prev += offset
		out = append(out, vcnRun{StartLCN: prev, Length: length})
	}
	if len(out) == 0 {
		return nil, errors.New("ntfs: runlist 为空")
	}
	return out, nil
}

// ntfsDataRuns 从一条 MFT 记录里取未命名 $DATA 属性的运行列表。
// 返回按 VCN 排序的运行段与初始化大小（字节）。
func ntfsDataRuns(record []byte) (runs []vcnRun, initialized int64, err error) {
	off := 0
	for {
		if off+8 > len(record) {
			return nil, 0, errors.New("ntfs: 属性区越界")
		}
		attrType := binary.LittleEndian.Uint32(record[off : off+4])
		attrLen := int(binary.LittleEndian.Uint32(record[off+4 : off+8]))
		if attrType == 0xFFFFFFFF || attrLen == 0 {
			return nil, 0, errors.New("ntfs: 未找到 $DATA 属性")
		}
		if off+attrLen > len(record) {
			return nil, 0, errors.New("ntfs: 属性长度越界")
		}
		if attrType == ntfsAttrData && record[off+9] == 0 { // 未命名（$Bitmap 本体）
			nonResident := record[off+8]
			if nonResident == 0 {
				return nil, 0, errors.New("ntfs: $DATA 为驻留属性（$Bitmap 不应如此）")
			}
			startVCN := binary.LittleEndian.Uint64(record[off+16 : off+24])
			runsOffset := int(binary.LittleEndian.Uint16(record[off+32 : off+34]))
			initialized = int64(binary.LittleEndian.Uint64(record[off+56 : off+64]))
			if startVCN != 0 {
				return nil, 0, fmt.Errorf("ntfs: $DATA 从 VCN %d 开始（本实现要求单一属性覆盖全部数据）", startVCN)
			}
			if runsOffset <= 0 || off+runsOffset >= off+attrLen {
				return nil, 0, errors.New("ntfs: runlist 偏移非法")
			}
			runs, err = decodeRunlist(record[off+runsOffset : off+attrLen])
			if err != nil {
				return nil, 0, err
			}
			return runs, initialized, nil
		}
		off += attrLen
	}
}

// runBytes 把运行列表折算成"簇号 → 是否已分配"的总量：
// 返回覆盖的簇数（所有 run 的 Length 合计）。
func runClusters(runs []vcnRun) uint64 {
	var n uint64
	for _, r := range runs {
		if r.StartLCN >= 0 {
			n += r.Length
		}
	}
	return n
}

// bitmapRanges 把分配位图折算为字节范围：位 i ↔ 簇 baseCluster+i，
// 已分配簇 → baseByte + i*clusterSize 起的一个簇。结果排序合并。
func bitmapRanges(bitmap []byte, baseByte int64, clusterSize int64, limit int64) []storage.ByteRange {
	var ranges []storage.ByteRange
	start := int64(-1)
	for i := int64(0); i < int64(len(bitmap))*8; i++ {
		if bitmap[i/8]&(1<<(i%8)) == 0 {
			if start >= 0 {
				ranges = appendRangeClamped(ranges, start, i, baseByte, clusterSize, limit)
				start = -1
			}
			continue
		}
		if start < 0 {
			start = i
		}
	}
	if start >= 0 {
		ranges = appendRangeClamped(ranges, start, int64(len(bitmap))*8, baseByte, clusterSize, limit)
	}
	return ranges
} // appendRangeClamped 追加一段连续簇范围（簇 [from,to)），裁剪到 limit 字节内。
func appendRangeClamped(ranges []storage.ByteRange, from, to, baseByte, clusterSize, limit int64) []storage.ByteRange {
	start := baseByte + from*clusterSize
	end := baseByte + to*clusterSize
	if start < 0 || end <= start {
		return ranges
	}
	if end > limit {
		end = limit
	}
	if start >= end {
		return ranges
	}
	// 合并相邻
	if n := len(ranges); n > 0 && start <= ranges[n-1].Offset+ranges[n-1].Length {
		if end > ranges[n-1].Offset+ranges[n-1].Length {
			ranges[n-1].Length = end - ranges[n-1].Offset
		}
		return ranges
	}
	return append(ranges, storage.ByteRange{Offset: start, Length: end - start})
}
