package image

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"time"

	"sysos_backup/storage"
)

// Options 镜像备份的可选参数。
type Options struct {
	// Host 记入镜像元数据的主机标识，为空时取 os.Hostname。
	Host string
	// Progress 是进度回调（可为 nil），按 500ms 节流，结束必再调一次。
	Progress func(p Progress)
}

// Progress 是镜像备份进度的累计值。
type Progress struct {
	BytesRead       int64
	BytesUploaded   int64
	SkippedGapBytes int64
	Current         string
}

// Backup 对 sourcePath（裸设备或文件）做一次块级镜像备份。
//
// 采集策略（docs/design.md 镜像章节）：
//   - 解析分区布局：头部结构区（保护性 MBR/GPT 头/分区表）、各分区数据区、
//     尾部结构区（GPT 备份）分别采集；未分区空隙不采集（恢复时保持不动），
//     空隙字节量记入统计；
//   - 无可识别分区表、或 MBR 含扩展分区（EBR 链无法枚举）时，退化为全盘扫描，
//     仅靠零块检测跳空，并在布局中标记 FullDiskScan；
//   - 分区内按固定块（storage.ImageBlockSize）切分，全零块直接丢弃
//     （恢复时按零处理），其余块进入仓库去重。
func Backup(repo *storage.Repo, sourcePath, tag string, opts Options) (*storage.ImageMeta, error) {
	f, size, err := OpenSource(sourcePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	layout, err := ParseLayout(&sizeReaderAt{f: f, size: size})
	if err != nil {
		return nil, err
	}

	host := opts.Host
	if host == "" {
		host = hostname()
	}
	meta := &storage.ImageMeta{
		Version:    storage.ImageVersion,
		Time:       time.Now().UnixNano(),
		Host:       host,
		Source:     sourcePath,
		DiskSize:   size,
		SectorSize: layout.SectorSize,
		Tag:        tag,
		Layout:     layoutToMeta(layout, layout.FullDiskScan),
	}
	meta.Head = layout.HeadRange()
	meta.Tail = layout.TailRange(size)
	if layout.FullDiskScan {
		// 全盘扫描时空隙无意义（没有"空隙"概念）
		meta.Head, meta.Tail = storage.ByteRange{}, storage.ByteRange{}
	}

	regions := layout.DataRegions(size)
	var gap int64
	{
		var covered int64
		for _, r := range regions {
			covered += r.Length
		}
		head := meta.Head.Length
		tail := meta.Tail.Length
		gap = size - covered - head - tail
		if gap < 0 {
			return nil, fmt.Errorf("image: 布局区域合计超出磁盘大小（%d > %d）", covered+head+tail, size)
		}
	}
	meta.Stats.SkippedGapBytes = gap

	rb := &runBuilder{repo: repo, meta: meta, progress: opts.Progress, last: time.Now()}
	sra := &sizeReaderAt{f: f, size: size}

	// 依次采集：头部结构区、各分区、尾部结构区。
	structures := []storage.ByteRange{meta.Head, meta.Tail}
	for _, region := range structures {
		if region.Length > 0 {
			if err := rb.capture(f, region); err != nil {
				return nil, err
			}
		}
	}
	for _, region := range regions {
		if err := rb.capturePartition(f, region, sra); err != nil {
			return nil, err
		}
	}
	rb.report()

	// 采集按"头部→尾部→分区"顺序进行，Extents 需按偏移排序后才是规范形态
	//（Validate 要求有序不重叠）。
	extents := meta.Extents
	sort.Slice(extents, func(i, j int) bool { return extents[i].Offset < extents[j].Offset })
	meta.Extents = extents

	if err := repo.Sync(); err != nil {
		return nil, err
	}
	// 与快照同策略：ID 撞号时换号重试，绝不覆盖已有镜像。
	for try := 0; try < 5; try++ {
		meta.ID = newImageID()
		err := repo.SaveImage(meta)
		if err == nil {
			return meta, nil
		}
		if !errors.Is(err, storage.ErrSnapshotExists) {
			return nil, err
		}
	}
	return nil, errors.New("image: 无法为镜像分配唯一 ID")
}

// sizeReaderAt 把 *os.File 与探测大小合成 SizeReaderAt（裸设备的 Stat 大小不可靠）。
type sizeReaderAt struct {
	f    *os.File
	size int64
}

func (s *sizeReaderAt) ReadAt(p []byte, off int64) (int, error) { return s.f.ReadAt(p, off) }
func (s *sizeReaderAt) Size() int64                             { return s.size }
func (s *sizeReaderAt) File() *os.File                          { return s.f }

// runBuilder 累计采集统计并把连续非零块合并为 Extent。
type runBuilder struct {
	repo     *storage.Repo
	meta     *storage.ImageMeta
	progress func(Progress)
	last     time.Time
	cur      *storage.ImageExtent
}

// capturePartition 采集一个分区数据区：优先用位图采集器（ext4/NTFS），
// 只读"已分配"范围并把空闲簇计入跳过统计；采集结束后复核位图，
// 变化时在元数据里记注。无采集器命中或采集失败时退化为整区采集。
func (rb *runBuilder) capturePartition(f *os.File, region storage.ByteRange, sra *sizeReaderAt) error {
	ranges, col, err := collectForPartition(region, sra)
	switch {
	case err != nil:
		rb.note(fmt.Sprintf("分区 [%d,+%d) 位图采集失败（%v），已退化为整区采集", region.Offset, region.Length, err))
	case ranges == nil:
		// 无采集器命中：整区采集（零块检测兜底）
	default:
		before := ranges
		ranges = alignRanges(ranges, region, rb.meta.SectorSize)
		if p := partitionAt(rb.meta, region.Offset); p != nil {
			p.Collector = col.Name()
		}
		for _, r := range ranges {
			if err := rb.capture(f, r); err != nil {
				return err
			}
		}
		rb.meta.Stats.SkippedFreeBytes += region.Length - rangesBytes(ranges)
		if !col.Verify(region, before, sra) {
			rb.note(fmt.Sprintf("分区 [%d,+%d) 的 %s 在采集期间发生变化，镜像不含这些新写入的数据",
				region.Offset, region.Length, col.Name()))
		}
		return nil
	}
	return rb.capture(f, region)
}

// partitionAt 按起始偏移找分区记录。
func partitionAt(meta *storage.ImageMeta, start int64) *storage.ImagePartition {
	for i := range meta.Layout.Partitions {
		if meta.Layout.Partitions[i].StartByte == start {
			return &meta.Layout.Partitions[i]
		}
	}
	return nil
}

// note 追加一条采集注记。
func (rb *runBuilder) note(msg string) {
	rb.meta.Notes = append(rb.meta.Notes, msg)
}

// capture 采集一段区域：按固定块切分，零块丢弃，非零块去重落盘。
// 区域起点按扇区对齐（布局解析保证），满足裸设备读对齐要求。
func (rb *runBuilder) capture(f *os.File, region storage.ByteRange) error {
	buf := make([]byte, min64(storage.ImageBlockSize, region.Length))
	for off := region.Offset; off < region.Offset+region.Length; {
		remaining := region.Offset + region.Length - off
		readLen := min64(int64(len(buf)), remaining)

		n, rerr := f.ReadAt(buf[:readLen], off)
		if rerr != nil && rerr != io.EOF {
			return fmt.Errorf("image: 读取区域 [%d,+%d) 失败: %w", region.Offset, region.Length, rerr)
		}
		if n != int(readLen) {
			return fmt.Errorf("image: 读取不足 @%d: got %d want %d", off, n, readLen)
		}
		data := buf[:readLen]
		if storage.IsZero(data) {
			rb.meta.Stats.ZeroBytes += readLen
		} else {
			id, written, isNew, err := rb.repo.PutChunk(data)
			if err != nil {
				return fmt.Errorf("image: 写入块失败: %w", err)
			}
			ref := storage.ChunkRef{Digest: id, RawLen: int(readLen)}
			if isNew {
				ref.CompLen = written
				rb.meta.Stats.BytesUploaded += readLen
				rb.meta.Stats.BytesStored += written
				rb.meta.Stats.ChunksNew++
			} else {
				rb.meta.Stats.BytesDedupSaved += readLen
				rb.meta.Stats.ChunksReused++
			}
			rb.appendChunk(off, ref)
		}
		rb.meta.Stats.BytesRead += readLen
		off += readLen
		rb.maybeProgress()
	}
	return nil
}

// appendChunk 把一个块并入当前 Extent（与上一个块连续时复用，否则新开）。
func (rb *runBuilder) appendChunk(off int64, ref storage.ChunkRef) {
	if rb.cur != nil {
		var end int64
		for _, c := range rb.cur.Chunks {
			end += int64(c.RawLen)
		}
		if rb.cur.Offset+end == off {
			rb.cur.Chunks = append(rb.cur.Chunks, ref)
			return
		}
	}
	rb.meta.Extents = append(rb.meta.Extents, storage.ImageExtent{Offset: off, Chunks: []storage.ChunkRef{ref}})
	rb.cur = &rb.meta.Extents[len(rb.meta.Extents)-1]
}

func (rb *runBuilder) maybeProgress() {
	if rb.progress == nil {
		return
	}
	now := time.Now()
	if !rb.last.IsZero() && now.Sub(rb.last) < 500*time.Millisecond {
		return
	}
	rb.last = now
	rb.report()
}

func (rb *runBuilder) report() {
	if rb.progress != nil {
		rb.progress(Progress{
			BytesRead:       rb.meta.Stats.BytesRead,
			BytesUploaded:   rb.meta.Stats.BytesUploaded,
			SkippedGapBytes: rb.meta.Stats.SkippedGapBytes,
		})
	}
}

func layoutToMeta(l *Layout, fullDisk bool) storage.ImageLayout {
	meta := storage.ImageLayout{
		Style:          l.Style,
		SectorSize:     l.SectorSize,
		DiskGUID:       l.DiskGUID,
		FirstUsableLBA: l.FirstUsableLBA,
		LastUsableLBA:  l.LastUsableLBA,
		FullDiskScan:   fullDisk,
	}
	meta.Partitions = append(meta.Partitions, l.Partitions...)
	return meta
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

func hostname() string {
	h, err := os.Hostname()
	if err != nil {
		return "unknown"
	}
	return h
}

// imageID 辅助：镜像 ID 生成委托（便于测试注入）。
var newImageID = func() string {
	id := time.Now().Format("20060102-150405")
	var b [2]byte
	_, _ = rand.Read(b[:])
	return id + "-" + hex.EncodeToString(b[:])
}
