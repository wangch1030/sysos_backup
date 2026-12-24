// Package backup 实现文件备份/恢复的业务编排：
// 扫描 → 变化检测 → 内容定义分块 → 指纹比对（只写差异块）→ 去重落盘 → 快照。
package backup

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"sysos_backup/storage"
)

// maxFileRetries 是文件在读取期间被修改时的最大重试次数。
const maxFileRetries = 2

// progressInterval 是进度回调的最小间隔。
const progressInterval = 500 * time.Millisecond

// Options 备份任务的可选参数。
type Options struct {
	// Host 记入快照的主机标识，为空时取 os.Hostname。
	// 同一仓库以 (Host, Source) 区分备份源，各自维护增量基线。
	Host string

	// Mode 是备份模式：
	//   - "full"（完全备份）：不用基线，读取全部文件；
	//   - "incremental"（增量备份，缺省）：只处理相对上一个快照的变化；
	//   - "differential"（累计增量）：只处理相对最近一次完全备份的变化；
	//     若尚无完全备份，自动升级执行为 full 并如实记录。
	// 三种模式的快照都是完整恢复点；物理空间靠块级去重回收，
	// 完全备份的存储代价并不随次数线性增长。
	Mode string

	// Progress 是进度回调（可为 nil）。备份过程中按 progressInterval 节流调用，
	// 任务结束时必定再调用一次。
	Progress func(p Progress)
}

// normalizeMode 归一化备份模式；非法值报错。
func normalizeMode(mode string) (string, error) {
	switch mode {
	case "", "incremental":
		return "incremental", nil
	case "full", "differential":
		return mode, nil
	default:
		return "", fmt.Errorf("backup: 未知备份模式 %q（支持 full/incremental/differential）", mode)
	}
}

// Progress 是备份进度的累计值。
type Progress struct {
	FilesScanned  int    // 已扫描的文件数
	BytesScanned  int64  // 已读取的原始字节数
	BytesUploaded int64  // 已写入仓库的新块原始字节数
	Current       string // 当前正在处理的文件（相对路径）
}

// Backup 对 source 做一次备份并生成新快照。
//
// 增量机制：
//  1. 扫描文件元数据（路径、大小、修改时间等），未变化的文件直接复用上一个快照的块清单，
//     不读取文件内容；
//  2. 有变化的文件用内容定义分块切块并计算指纹；
//  3. 与仓库已有块比对；
//  4. 只写入仓库缺失的块。
//
// 备份端不保留任何本地缓存：变化检测所需的上一份文件清单每次都从仓库重新读取。
//
// 备份模式（Options.Mode）：full 完全 / incremental 增量（缺省）/ differential
// 累计增量（相对最近一次完全备份）。无论哪种模式，每个快照都是完整恢复点。
func Backup(repo Repository, source, tag string) (*storage.Snapshot, error) {
	return BackupWith(repo, source, tag, Options{})
}

// BackupWith 与 Backup 相同，但接受可选参数。
func BackupWith(repo Repository, source, tag string, opts Options) (*storage.Snapshot, error) {
	sourceAbs, err := filepath.Abs(source)
	if err != nil {
		return nil, err
	}
	// 解析符号链接：经由不同链接路径访问同一目录时，应对应同一个增量基线。
	sourceReal := realPath(sourceAbs)
	fi, err := os.Stat(sourceReal)
	if err != nil {
		return nil, fmt.Errorf("backup: 备份源不存在: %w", err)
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("backup: 备份源必须是目录: %s", sourceReal)
	}
	// 备份源包含仓库时，备份会读到仓库自身正在写入的数据。
	// 仅本地仓库有目录概念；远程仓库（server/agent）不适用该检查。
	if local, ok := repo.(interface{ Root() string }); ok {
		if pathWithin(sourceReal, realPath(local.Root())) {
			return nil, fmt.Errorf("backup: 备份源 %s 不能包含备份仓库 %s", sourceReal, local.Root())
		}
	}

	host := opts.Host
	if host == "" {
		host = hostname()
	}
	// 按模式选取增量基线。
	mode, err := normalizeMode(opts.Mode)
	if err != nil {
		return nil, err
	}
	var prev *storage.Snapshot
	switch mode {
	case "full":
		// 完全备份：不用基线，所有文件都读取分块。
	case "differential":
		prev, err = repo.LatestFullSnapshotFor(host, sourceReal)
		if err != nil {
			return nil, err
		}
		if prev == nil {
			mode = "full" // 尚无完全备份：升级执行为 full
		}
	default: // incremental
		prev, err = repo.LatestSnapshotFor(host, sourceReal)
		if err != nil {
			return nil, err
		}
	}
	prevFiles := make(map[string]*storage.FileEntry)
	if prev != nil {
		for i := range prev.Files {
			prevFiles[prev.Files[i].Path] = &prev.Files[i]
		}
	}

	run := &backupRun{
		repo:     repo,
		progress: opts.Progress,
		snap: &storage.Snapshot{
			Version: storage.SnapshotVersion,
			Time:    time.Now().UnixNano(),
			Host:    host,
			Source:  sourceReal,
			Tag:     tag,
			Mode:    mode,
		},
	}

	err = filepath.WalkDir(sourceReal, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			// 根目录本身不可访问是致命错误；个别条目不可访问只记录、不中断。
			if p == sourceReal {
				return walkErr
			}
			run.recordError(relPath(sourceReal, p), walkErr)
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			run.snap.Stats.FilesSkipped++ // 符号链接、设备、管道等
			return nil
		}
		rel := relPath(sourceReal, p)
		if !storage.ValidRelPath(rel) {
			run.recordError(rel, errors.New("文件名无法表示为安全的相对路径"))
			return nil
		}
		info, err := d.Info()
		if err != nil {
			run.recordError(rel, err)
			return nil
		}
		run.snap.Stats.FilesScanned++

		// ① 未变化：直接复用上一个快照的块清单，不读取文件。
		if prevEntry, ok := prevFiles[rel]; ok && unchanged(prevEntry, info) {
			run.snap.Stats.FilesUnchanged++
			run.snap.Files = append(run.snap.Files, *prevEntry)
			run.maybeProgress(rel)
			return nil
		}

		// ② 有变化：读取、分块、比对、写入差异块。
		entry, err := run.chunkFile(func() (fileHandle, error) { return os.Open(p) }, rel)
		if err != nil {
			run.recordError(rel, err)
			return nil
		}
		run.snap.Stats.FilesChanged++
		run.snap.Files = append(run.snap.Files, *entry)
		run.maybeProgress(rel)
		return nil
	})
	if err != nil {
		return nil, err
	}
	run.reportProgress()

	// 一个文件都没保存下来却又有出错记录：多半是整棵树都不可读。
	// 这时不能保存快照——否则这个恢复点看起来就像"数据全部被删除"。
	if len(run.snap.Files) == 0 && len(run.snap.Errors) > 0 {
		return nil, fmt.Errorf("backup: 备份源 %s 下没有读到任何文件（%d 个条目出错）: %s",
			sourceReal, len(run.snap.Errors), run.snap.Errors[0].Err)
	}

	// 先持久化块文件的目录项，再保存引用它们的快照。
	if err := repo.Sync(); err != nil {
		return nil, err
	}
	// 快照 ID 带随机后缀，同一秒内撞号的概率极小；真撞上了就换一个，绝不覆盖已有快照。
	for try := 0; try < 5; try++ {
		run.snap.ID = newSnapshotID()
		err := repo.SaveSnapshot(run.snap)
		if !errors.Is(err, storage.ErrSnapshotExists) {
			return run.snap, err
		}
	}
	return nil, errors.New("backup: 无法为快照分配唯一 ID")
}

// backupRun 保存一次备份任务的中间状态。
type backupRun struct {
	repo     Repository
	snap     *storage.Snapshot
	progress func(Progress)
	scan     chunkStats // 累计的读取/写入统计
	last     time.Time  // 上次进度回调的时间
	reported bool       // 是否已调用过进度回调
}

// chunkStats 是一次（或累计多次）读取分块的统计。
type chunkStats struct {
	read     int64 // 实际读取的原始字节数
	uploaded int64 // 新块的原始字节数
	stored   int64 // 新块落盘字节数（压缩后）
	deduped  int64 // 命中去重、无需写入的原始字节数
	zero     int64 // 零块字节数（不存储）
}

func (run *backupRun) add(st chunkStats) {
	run.scan.read += st.read
	run.scan.uploaded += st.uploaded
	run.scan.stored += st.stored
	run.scan.deduped += st.deduped
	run.snap.Stats.BytesScanned += st.read
	run.snap.Stats.BytesUploaded += st.uploaded
	run.snap.Stats.BytesStored += st.stored
	run.snap.Stats.BytesDedupSaved += st.deduped
	run.snap.Stats.ZeroBytes += st.zero
}

func (run *backupRun) recordError(rel string, err error) {
	run.snap.Errors = append(run.snap.Errors, storage.FileError{Path: rel, Err: err.Error()})
	run.snap.Stats.FilesErrored++
}

func (run *backupRun) maybeProgress(rel string) {
	if run.progress == nil {
		return
	}
	now := time.Now()
	if run.reported && now.Sub(run.last) < progressInterval {
		return
	}
	run.last, run.reported = now, true
	run.progress(Progress{
		FilesScanned:  run.snap.Stats.FilesScanned,
		BytesScanned:  run.scan.read,
		BytesUploaded: run.scan.uploaded,
		Current:       rel,
	})
}

func (run *backupRun) reportProgress() {
	if run.progress != nil {
		run.progress(Progress{
			FilesScanned:  run.snap.Stats.FilesScanned,
			BytesScanned:  run.scan.read,
			BytesUploaded: run.scan.uploaded,
		})
	}
}

// fileHandle 是 chunkFile 需要的文件能力，便于测试时注入"读取期间被修改"的文件。
type fileHandle interface {
	io.Reader
	io.Seeker
	io.Closer
	Stat() (os.FileInfo, error)
}

// chunkFile 读取单个文件，切块并写入差异块，返回它的块清单。
//
// 文件可能在读取期间被修改（日志、数据库、正在编辑的文档）。每次读完都对比赛前赛后的
// 大小与修改时间：不一致就重试；多次重试仍在变化，则保存最后一次读到的内容并如实上报，
// 由使用者决定这份"可能不一致"的副本是否可用。
func (run *backupRun) chunkFile(open func() (fileHandle, error), rel string) (*storage.FileEntry, error) {
	f, err := open()
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var (
		entry    *storage.FileEntry
		attempts int
	)
	for attempts = 1; ; attempts++ {
		if attempts > 1 {
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				return nil, err
			}
		}
		before, err := f.Stat()
		if err != nil {
			return nil, err
		}
		st := chunkStats{}
		entry, st, err = run.readAndChunk(f, rel, before)
		// 重试 aborted 的那次读取也可能真实写入过块，统计不能丢。
		run.add(st)
		if err != nil {
			return nil, err
		}
		after, err := f.Stat()
		if err != nil {
			return nil, err
		}
		if after.Size() == before.Size() && after.ModTime().Equal(before.ModTime()) {
			break
		}
		if attempts > maxFileRetries {
			// 记为"不稳定"而不是失败：内容已保存，但不保证是文件的某个完整瞬间。
			run.recordError(rel, fmt.Errorf("文件在备份期间持续被修改，已保存的内容可能不一致"))
			// 元数据取赛前值：下次备份一定会发现它与当前状态不同，从而重新读取。
			return entry, nil
		}
	}
	return entry, nil
}

// readAndChunk 从头到尾读取一个文件并分块。entry 的元数据取自 meta（赛前），
// Size 取实际读到的字节数——二者可能因文件被修改而不一致，以实际读到的为准。
func (run *backupRun) readAndChunk(r io.Reader, rel string, meta os.FileInfo) (*storage.FileEntry, chunkStats, error) {
	st := chunkStats{}
	entry := &storage.FileEntry{
		Path:    rel,
		Mode:    uint32(meta.Mode().Perm()),
		ModTime: meta.ModTime().UnixNano(),
		CTime:   ctimeOf(meta),
	}
	ck := storage.NewChunker(r)
	for {
		chunk, err := ck.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, st, fmt.Errorf("读取失败: %w", err)
		}
		ref := storage.ChunkRef{RawLen: len(chunk)}
		st.read += int64(len(chunk))
		switch {
		case storage.IsZero(chunk):
			// 全零块不落盘、不传输，只记指纹。
			ref.Digest = storage.ZeroDigest(len(chunk))
			st.zero += int64(len(chunk))
		default:
			id, written, isNew, err := run.repo.PutChunk(chunk)
			if err != nil {
				return nil, st, fmt.Errorf("写入块失败: %w", err)
			}
			ref.Digest = id
			if isNew {
				ref.CompLen = written
				st.uploaded += int64(len(chunk))
				st.stored += written
				run.snap.Stats.ChunksNew++
			} else {
				st.deduped += int64(len(chunk))
				run.snap.Stats.ChunksReused++
			}
		}
		entry.Chunks = append(entry.Chunks, ref)
		run.maybeProgress(rel)
	}
	entry.Size = st.read
	return entry, st, nil
}

// unchanged 报告文件自上次备份以来是否可能没有变化。
//
// 只比较元数据、不读文件内容，这是"未变化文件零读取"的来源，也是一个已知的权衡：
// 内容变了但大小与修改时间都没变（或被刻意改回）的文件会被漏掉。
// 因此除了路径、大小、修改时间，还比较权限位与 inode 变更时间（ctime），
// 后两者无法在用户态任意设置，能拦住"保留时间戳替换文件"这类情况（如 cp -p、rsync -a）。
func unchanged(prev *storage.FileEntry, info os.FileInfo) bool {
	if prev.Size != info.Size() || prev.ModTime != info.ModTime().UnixNano() {
		return false
	}
	if prev.Mode != uint32(info.Mode().Perm()) {
		return false
	}
	ct := ctimeOf(info)
	return prev.CTime == 0 || ct == 0 || prev.CTime == ct
}

// realPath 返回路径解析符号链接之后的绝对路径；路径不存在等情况下退回清理过的绝对路径。
func realPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real
	}
	return abs
}

// pathWithin 报告 child 是否等于 parent 或位于 parent 之下（按词法路径比较）。
func pathWithin(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !filepath.IsAbs(rel) && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// relPath 返回 path 相对于 root 的路径，正斜杠分隔；取不到时原样返回。
func relPath(root, path string) string {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return filepath.ToSlash(path)
	}
	return filepath.ToSlash(rel)
}

// newSnapshotID 生成形如 20261208-153012-4f3a 的快照 ID：秒级时间戳 + 4 位十六进制随机后缀。
//
// 后缀只有 16 位，同一秒内启动的两个备份本来就可能撞号（概率 1/65536）。
// 撞号不是错误：保存快照时存储层拒绝覆盖已有 ID，由 BackupWith 换号重试。
// 声明为变量仅为了便于在测试中注入。
var newSnapshotID = func() string {
	id := time.Now().Format("20060102-150405")
	var b [2]byte
	_, _ = rand.Read(b[:])
	return id + "-" + hex.EncodeToString(b[:])
}

func hostname() string {
	h, err := os.Hostname()
	if err != nil {
		return "unknown"
	}
	return h
}
