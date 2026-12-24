//go:build windows

package image

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
	"sysos_backup/storage"
)

// NTFS 位图采集器（Windows）：通过卷句柄的 FSCTL 取得 NTFS 卷参数，
// 读取 MFT 第 9 号记录（$Bitmap）的 $DATA 运行列表，再从卷上读出分配位图，
// 折算成"已分配簇 → 字节范围"。
//
// 权限：读取卷原始扇区需要管理员。无权限时返回 ErrCollectorNotSupported，
// 由上层退化为整区采集（零块检测兜底）。

const (
	fsctlGetNtfsVolumeData   = 0x00090064
	fsctlAllowExtendedDasdIo = 0x00090083

	ntfsBitmapMFTIndex = 9 // $Bitmap 在 MFT 中的记录号
)

// ntfsVolumeData 是 FSCTL_GET_NTFS_VOLUME_DATA 的返回结构（节选前 96 字节）。
type ntfsVolumeData struct {
	VolumeSerialNumber int64
	SerialNumberDiv    int64
	NumberOfSectors    int64
	TotalClusters      int64
	FreeClusters       int64
	TotalReserved      int64
	BytesPerSector     uint32
	BytesPerCluster    uint32
	BytesPerMftRecord  uint32
	ClustersPerMftRec  int32
	MftStartLcn        int64
	Mft2StartLcn       int64
	MftZoneStart       int64
	MftZoneEnd         int64
}

// fileSource 暴露底层句柄供 FSCTL 使用。
type fileSource interface {
	File() *os.File
}

type ntfsCollector struct{}

func (c *ntfsCollector) Name() string { return "NTFS 位图" }

// UsedRanges 返回卷的已分配簇范围。不是 NTFS 卷 / 无权限 / 解析失败时：
// 前两类返回 ErrCollectorNotSupported（上层换下一个采集器），后者返回普通错误
// （上层退化为整区采集）。
func (c *ntfsCollector) UsedRanges(region storage.ByteRange, src SizeReaderAt) ([]storage.ByteRange, error) {
	f, err := underlyingFile(src)
	if err != nil {
		return nil, ErrCollectorNotSupported
	}
	vd, err := queryNtfsVolumeData(f)
	if err != nil {
		return nil, ErrCollectorNotSupported // 打不开/非 NTFS/无权限
	}
	ranges, err := ntfsBitmapRanges(f, vd, region)
	if err != nil {
		return nil, err // 识别了 NTFS 但读取失败：整区兜底
	}
	return ranges, nil
}

// Verify 采集结束后复核位图是否变化。
func (c *ntfsCollector) Verify(region storage.ByteRange, before []storage.ByteRange, src SizeReaderAt) bool {
	f, err := underlyingFile(src)
	if err != nil {
		return false
	}
	vd, err := queryNtfsVolumeData(f)
	if err != nil {
		return false
	}
	after, err := ntfsBitmapRanges(f, vd, region)
	if err != nil {
		return false
	}
	return rangesEqual(before, after)
}

func underlyingFile(src SizeReaderAt) (*os.File, error) {
	fs, ok := src.(fileSource)
	if !ok || fs.File() == nil {
		return nil, fmt.Errorf("ntfs: 源不暴露卷句柄")
	}
	return fs.File(), nil
}

// queryNtfsVolumeData 发出 FSCTL_GET_NTFS_VOLUME_DATA。
func queryNtfsVolumeData(f *os.File) (*ntfsVolumeData, error) {
	var vd ntfsVolumeData
	var returned uint32
	if err := windows.DeviceIoControl(windows.Handle(f.Fd()), fsctlGetNtfsVolumeData,
		nil, 0,
		(*byte)(unsafe.Pointer(&vd)), uint32(unsafe.Sizeof(vd)),
		&returned, nil); err != nil {
		return nil, fmt.Errorf("ntfs: FSCTL_GET_NTFS_VOLUME_DATA 失败: %w", err)
	}
	if vd.BytesPerCluster == 0 || vd.BytesPerMftRecord == 0 || vd.TotalClusters <= 0 {
		return nil, fmt.Errorf("ntfs: 卷参数非法")
	}
	return &vd, nil
}

// ntfsBitmapRanges 读取 $Bitmap 并折算范围。
func ntfsBitmapRanges(f *os.File, vd *ntfsVolumeData, region storage.ByteRange) ([]storage.ByteRange, error) {
	// 1. 读 MFT 记录 #9（$Bitmap）
	recordSize := int64(vd.BytesPerMftRecord)
	if vd.ClustersPerMftRec < 0 { // 负值表示记录大小 = 1<<(-n)
		recordSize = int64(1) << -vd.ClustersPerMftRec
	}
	if recordSize < 1024 || recordSize > int64(vd.BytesPerCluster)*16 {
		return nil, fmt.Errorf("ntfs: MFT 记录大小异常 %d", recordSize)
	}
	record := make([]byte, recordSize)
	clusterSize := int64(vd.BytesPerCluster)
	mftOff := vd.MftStartLcn*clusterSize + ntfsBitmapMFTIndex*recordSize
	if _, err := f.ReadAt(record, mftOff); err != nil {
		return nil, fmt.Errorf("ntfs: 读取 $Bitmap 的 MFT 记录失败: %w", err)
	}
	if err := applyMFTFixup(record,
		binary.LittleEndian.Uint16(record[44:46]), // USA 偏移
		binary.LittleEndian.Uint16(record[42:44]), // USA 项数
		int(vd.BytesPerSector)); err != nil {
		return nil, err
	}

	// 2. 解析未命名 $DATA 的运行列表
	runs, initialized, err := ntfsDataRuns(record)
	if err != nil {
		return nil, err
	}
	need := (vd.TotalClusters + 7) / 8 // 位图字节数
	if initialized < int64(need) {
		return nil, fmt.Errorf("ntfs: $Bitmap 初始化大小 %d 小于所需 %d", initialized, need)
	}

	// 3. 按 run 从卷上读位图
	bitmap := make([]byte, 0, need)
	var vcn uint64
	for _, r := range runs {
		if r.StartLCN < 0 {
			return nil, fmt.Errorf("ntfs: $Bitmap 含稀疏段，无法解析")
		}
		seg := make([]byte, int64(r.Length)*clusterSize)
		if _, err := f.ReadAt(seg, region.Offset+r.StartLCN*clusterSize); err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("ntfs: 读取 $Bitmap 数据失败: %w", err)
		}
		bitmap = append(bitmap, seg...)
		vcn += r.Length
	}
	if int64(len(bitmap)) < need {
		return nil, fmt.Errorf("ntfs: $Bitmap 数据不足: got %d want %d", len(bitmap), need)
	}
	bitmap = bitmap[:need]

	// 4. 位图 → 字节范围（簇 0 对齐到分区数据区起点）
	if total := vd.TotalClusters * clusterSize; total > region.Length+clusterSize {
		return nil, fmt.Errorf("ntfs: 卷大小 %d 与分区数据区 %d 不符", total, region.Length)
	}
	return bitmapRanges(bitmap, region.Offset, int64(vd.BytesPerCluster), region.Offset+region.Length), nil
}
