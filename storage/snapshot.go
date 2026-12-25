package storage

import (
	"fmt"
	"strings"
)

// SnapshotVersion 是快照元数据的格式版本。
const SnapshotVersion = 1

// ChunkRef 一个块引用：把"恢复点 → 块列表"的索引落到文件粒度。
type ChunkRef struct {
	Digest  string `json:"digest"`   // SHA-256 hex，或 "zero-<len>" 零块指纹
	RawLen  int    `json:"raw_len"`  // 原始长度
	CompLen int64  `json:"comp_len"` // 落盘字节数（压缩后，含 8 字节头）；零块为 0
}

// FileEntry 一个文件的元数据与有序块清单。
type FileEntry struct {
	Path    string     `json:"path"`            // 相对备份源根目录，正斜杠分隔
	Size    int64      `json:"size"`            // 文件大小，等于各块 RawLen 之和
	Mode    uint32     `json:"mode"`            // 权限位
	ModTime int64      `json:"mtime"`           // UnixNano
	CTime   int64      `json:"ctime,omitempty"` // UnixNano，inode 变更时间（Windows 上为 0）
	Chunks  []ChunkRef `json:"chunks,omitempty"`
}

// FileError 备份期间单个文件/目录读取失败的记录。个别文件失败不会中断整体备份任务，
// 但会记入快照供上层展示，因为这些文件在该恢复点中缺失。
type FileError struct {
	Path string `json:"path"` // 相对备份源根目录
	Err  string `json:"err"`
}

// BackupStats 一次备份任务的过程统计。
type BackupStats struct {
	FilesScanned    int   `json:"files_scanned"`     // 扫描到的常规文件总数
	FilesChanged    int   `json:"files_changed"`     // 实际读取并分块的文件数
	FilesUnchanged  int   `json:"files_unchanged"`   // 元数据未变、直接复用块清单的文件数
	FilesSkipped    int   `json:"files_skipped"`     // 跳过的非常规文件（符号链接、设备等）数
	FilesErrored    int   `json:"files_errored"`     // 读取失败的条目数
	ChunksNew       int   `json:"chunks_new"`        // 新写入仓库的块数
	ChunksReused    int   `json:"chunks_reused"`     // 命中去重复用的块数
	BytesScanned    int64 `json:"bytes_scanned"`     // 本次实际读取的原始字节数
	BytesUploaded   int64 `json:"bytes_uploaded"`    // 新块的原始字节数
	BytesStored     int64 `json:"bytes_stored"`      // 新块实际落盘（压缩后）字节数
	BytesDedupSaved int64 `json:"bytes_dedup_saved"` // 命中去重而无需写入的原始字节数
	ZeroBytes       int64 `json:"zero_bytes"`        // 零块字节数（未存储）
}

// Snapshot 一次备份的完整恢复点。
//
// 每个快照都是一份完整的逻辑视图：文件树直接引用块，恢复只读取单个快照。
// 所以"永久增量"对使用者而言等同于每次都是全量，物理空间靠块级去重回收。
type Snapshot struct {
	Version int    `json:"version"` // 格式版本
	ID      string `json:"id"`      // 形如 20261208-153012-4f3a
	Time    int64  `json:"time"`    // UnixNano
	Host    string `json:"host"`
	Source  string `json:"source"` // 备份源绝对路径
	Tag     string `json:"tag,omitempty"`
	// Mode 是本次备份实际执行的模式：full / incremental / differential。
	// 空串为历史快照（视为 incremental）。differential（累计增量）以最近一次
	// full 为基线；若当时没有 full 基线，会升级执行为 full 并如实记录。
	Mode string `json:"mode,omitempty"`
	// LockedUntil 是删除保护锁的到期时刻（UnixNano；0/缺省 = 未锁定）。
	// 锁定期内拒绝删除与保留裁剪（防勒索/防误删的阶段一语义）。
	LockedUntil int64       `json:"locked_until,omitempty"`
	Files       []FileEntry `json:"files"`
	Errors      []FileError `json:"errors,omitempty"`
	Stats       BackupStats `json:"stats"`
}

// SnapshotInfo 列表展示用的摘要。
type SnapshotInfo struct {
	ID          string `json:"id"`
	Time        int64  `json:"time"`
	Host        string `json:"host"`
	Source      string `json:"source"`
	Tag         string `json:"tag,omitempty"`
	Mode        string `json:"mode,omitempty"`
	LockedUntil int64  `json:"locked_until,omitempty"` // 删除保护锁到期（UnixNano；0=未锁）
	Files       int    `json:"files"`
	FileErrors  int    `json:"file_errors"`
	RawSize     int64  `json:"raw_size"` // 所有文件原始字节合计
}

// ValidSnapshotID 报告 id 是否为合法的快照 ID。
// ID 会成为 snapshots/ 下的文件名，因此只允许字母、数字、下划线与连字符。
func ValidSnapshotID(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '_', c == '-':
		default:
			return false
		}
	}
	return true
}

// ValidRelPath 报告 p 是否为安全的相对路径（正斜杠分隔）：
// 非空、非绝对路径，且各分量均非空、不为 "." 或 ".."、不含 NUL 字节。
//
// Windows 专有的限制（反斜杠、冒号、保留设备名等）在恢复到 Windows 时另行检查，
// 这样 Linux 上含有这类字符的文件名仍可被备份，并在 Linux 上恢复。
func ValidRelPath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.ContainsRune(p, 0) {
		return false
	}
	for _, part := range strings.Split(p, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

// Validate 校验快照元数据是否自洽、安全：ID 合法，文件路径为安全的相对路径，
// 块指纹与长度合法，且各块长度之和等于文件大小。
//
// 快照元数据属于外部输入（可能来自被篡改的文件或网络），保存前与加载后都必须通过校验，
// 否则畸形数据可能导致路径越界、异常内存分配或进程崩溃。
func (s *Snapshot) Validate() error {
	if s.Version != SnapshotVersion {
		return fmt.Errorf("storage: 快照格式版本不兼容 want=%d got=%d", SnapshotVersion, s.Version)
	}
	if !ValidSnapshotID(s.ID) {
		return fmt.Errorf("storage: 非法快照 ID %q", s.ID)
	}
	switch s.Mode {
	case "", "full", "incremental", "differential":
	default:
		return fmt.Errorf("storage: 快照 %s 含未知备份模式 %q", s.ID, s.Mode)
	}
	for i := range s.Files {
		fe := &s.Files[i]
		if !ValidRelPath(fe.Path) {
			return fmt.Errorf("storage: 快照 %s 含不安全的路径 %q", s.ID, fe.Path)
		}
		if fe.Size < 0 {
			return fmt.Errorf("storage: 快照 %s 文件 %q 大小为负", s.ID, fe.Path)
		}
		var sum int64
		for _, c := range fe.Chunks {
			if !ValidDigest(c.Digest) {
				return fmt.Errorf("storage: 快照 %s 文件 %q 含非法指纹", s.ID, fe.Path)
			}
			if c.RawLen <= 0 || int64(c.RawLen) > maxChunkSize {
				return fmt.Errorf("storage: 快照 %s 文件 %q 含非法块长度 %d", s.ID, fe.Path, c.RawLen)
			}
			if IsZeroDigest(c.Digest) {
				if n, _ := ZeroRawLen(c.Digest); n != c.RawLen {
					return fmt.Errorf("storage: 快照 %s 文件 %q 零块长度与指纹不符", s.ID, fe.Path)
				}
			}
			sum += int64(c.RawLen)
			if sum > fe.Size {
				return fmt.Errorf("storage: 快照 %s 文件 %q 的块总长超过文件大小", s.ID, fe.Path)
			}
		}
		if sum != fe.Size {
			return fmt.Errorf("storage: 快照 %s 文件 %q 的块总长与文件大小不符", s.ID, fe.Path)
		}
	}
	for i := range s.Errors {
		if !ValidRelPath(s.Errors[i].Path) {
			return fmt.Errorf("storage: 快照 %s 含不安全的错误路径 %q", s.ID, s.Errors[i].Path)
		}
	}
	return nil
}
