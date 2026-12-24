package image

import (
	"errors"
	"fmt"
	"sort"

	"sysos_backup/storage"
)

// 采集器框架：把"分区内哪些范围是有效数据"的判断插件化。
//
// 0 号兜底策略是零块检测（整区读取、全零丢弃）；位图采集器（ext4/NTFS）
// 在读取之前就跳过未分配区域，把"已删除文件的残留垃圾"也排除在采集之外，
// 这是 500G 盘只走 100G 的完整形态。
//
// 位图是采集时刻的瞬时视图：采集期间文件系统的写入不会包含在镜像里
// （与"崩溃一致性"同级），采集结束后会复核位图，变化时在元数据里记注。

// Collector 判断一个分区数据区内"已用数据"的范围。
type Collector interface {
	// Name 返回采集器名称（记入镜像元数据用于展示）。
	Name() string
	// UsedRanges 返回 region 内已用数据的范围：绝对字节偏移，排序、合并、
	// 不重叠。返回 (nil, nil) 表示该分区不是本采集器支持的文件系统；
	// 返回错误表示识别了文件系统但读取失败，调用方应退化为整区采集。
	UsedRanges(region storage.ByteRange, src SizeReaderAt) ([]storage.ByteRange, error)
	// Verify 复核位图：采集结束后再次取范围并与采集前比较。
	// 返回 false 表示位图发生变化（有写入），镜像不含这些新写入。
	Verify(region storage.ByteRange, before []storage.ByteRange, src SizeReaderAt) bool
}

// collectors 是内置采集器，按序尝试（都失败则整区采集兜底）。
var collectors = []Collector{
	&ext4Collector{},
	&ntfsCollector{},
}

// collectForPartition 对单个分区选择采集器并取已用范围。
// 返回已用范围（nil 表示整区采集）、命中的采集器（可复核）与错误。
// 采集器返回 ErrCollectorNotSupported 表示"不是它支持的文件系统/无法访问"，
// 继续尝试下一个；其他错误表示识别成功但读取失败，退化为整区采集。
func collectForPartition(region storage.ByteRange, src SizeReaderAt) ([]storage.ByteRange, Collector, error) {
	for _, c := range collectors {
		ranges, err := c.UsedRanges(region, src)
		if errors.Is(err, ErrCollectorNotSupported) {
			continue
		}
		if err != nil {
			// 识别了文件系统但解析失败：宁可多读，退化为整区采集。
			return nil, nil, fmt.Errorf("%s: %w", c.Name(), err)
		}
		if ranges != nil {
			return ranges, c, nil
		}
	}
	return nil, nil, nil
}

// alignRanges 把范围对齐到扇区边界（向下取整起点、向上取整终点），
// 裁剪进 region 内部，合并相邻/重叠项，并保证排序。
// 裸设备读取要求扇区对齐；对齐只会扩大采集范围，不会丢数据。
func alignRanges(ranges []storage.ByteRange, region storage.ByteRange, sector uint32) []storage.ByteRange {
	sec := int64(sector)
	out := make([]storage.ByteRange, 0, len(ranges))
	for _, r := range ranges {
		start := r.Offset - r.Offset%sec
		end := r.Offset + r.Length
		if end%sec != 0 {
			end += sec - end%sec
		}
		// 夹取进分区数据区
		if start < region.Offset {
			start = region.Offset
		}
		if end > region.Offset+region.Length {
			end = region.Offset + region.Length
		}
		if end <= start {
			continue
		}
		out = append(out, storage.ByteRange{Offset: start, Length: end - start})
	}
	// 排序 + 合并
	sort.Slice(out, func(i, j int) bool { return out[i].Offset < out[j].Offset })
	merged := make([]storage.ByteRange, 0, len(out))
	for _, r := range out {
		if n := len(merged); n > 0 && r.Offset <= merged[n-1].Offset+merged[n-1].Length {
			if end := r.Offset + r.Length; end > merged[n-1].Offset+merged[n-1].Length {
				merged[n-1].Length = end - merged[n-1].Offset
			}
			continue
		}
		merged = append(merged, r)
	}
	return merged
}

// rangesEqual 判断两组范围是否相同（用于采集后位图复核）。
func rangesEqual(a, b []storage.ByteRange) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Offset != b[i].Offset || a[i].Length != b[i].Length {
			return false
		}
	}
	return true
}

// rangesBytes 返回范围合计字节数。
func rangesBytes(ranges []storage.ByteRange) (n int64) {
	for _, r := range ranges {
		n += r.Length
	}
	return n
}
