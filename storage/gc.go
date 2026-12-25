package storage

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// 恢复点删除与孤儿块回收。
//
// 删除与回收分离是有意设计：DeleteSnapshot/DeleteImage 只移除元数据文档，
// 块立刻变成"孤儿"但仍在盘上——误删 recovery point 后，只要还没跑 GC，
// 数据就还在，可以重建文档或干脆放弃本次 GC。GC（mark-and-sweep）
// 才真正物理删除无引用的块文件。

// DeleteSnapshot 删除一个快照（恢复点）文档。
// 其引用的块成为孤儿块，运行 GC 后才会物理回收。
func (r *Repo) DeleteSnapshot(id string) error {
	if !ValidSnapshotID(id) {
		return fmt.Errorf("storage: 非法快照 ID %.64q", id)
	}
	p := r.snapshotPath(id)
	if _, err := os.Lstat(p); err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("storage: 快照不存在 %s", id)
		}
		return err
	}
	return os.Remove(p)
}

// DeleteImage 删除一个镜像恢复点文档；语义同 DeleteSnapshot。
func (r *Repo) DeleteImage(id string) error {
	if !ValidSnapshotID(id) {
		return fmt.Errorf("storage: 非法镜像 ID %.64q", id)
	}
	p := r.imagePath(id)
	if _, err := os.Lstat(p); err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("storage: 镜像不存在 %s", id)
		}
		return err
	}
	return os.Remove(p)
}

// GCOptions 控制孤儿块回收行为。
type GCOptions struct {
	// DryRun 只统计不删除：报告将被回收的孤儿块数量与字节数。
	DryRun bool
	// MaxDetails 是报告中记录的块指纹条数上限（缺省 20）。
	MaxDetails int
}

// GCResult 是孤儿块回收报告。
type GCResult struct {
	DryRun     bool     `json:"dry_run"`
	Scanned    int      `json:"scanned"`     // 扫描到的块文件数
	Orphans    int      `json:"orphans"`     // 无引用的孤儿块数
	FreedBytes int64    `json:"freed_bytes"` // 孤儿块占用字节（压缩后落盘大小）
	Deleted    int      `json:"deleted"`     // 实际删除数（DryRun 时为 0）
	Details    []string `json:"details,omitempty"`
}

// ErrGCUnsafe 任一恢复点文档不可读时拒绝回收：
// 文档损坏不等于"没有引用"，此时删除块可能毁掉仍完好的数据。
var ErrGCUnsafe = fmt.Errorf("storage: 存在不可读的恢复点文档，GC 拒绝执行（先修复或手动删除该文档）")

// GC 回收孤儿块：扫描 data/ 下所有块文件，删除未被任何快照/镜像引用的。
//
// mark-and-sweep：先加载全部恢复点文档收集可达指纹集，再扫描删除。
// 零块指纹不落盘，天然不参与。
//
// 并发边界：GC 不得与备份并发运行——已写入块但尚未提交快照文档的备份，
// 其新块会被误判为孤儿。控制台/调度器负责串行化（见 webserver 的
// safeGC）；CLI 手动运行前请确认没有进行中的备份任务。
func (r *Repo) GC(opts GCOptions) (*GCResult, error) {
	reachable, err := r.reachableChunks()
	if err != nil {
		return nil, err
	}
	maxDetails := opts.MaxDetails
	if maxDetails <= 0 {
		maxDetails = 20
	}
	res := &GCResult{DryRun: opts.DryRun}
	ext := r.chunkExt()

	dataRoot := filepath.Join(r.root, "data")
	err = filepath.WalkDir(dataRoot, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if d.IsDir() || strings.HasPrefix(d.Name(), ".tmp-") {
			return nil
		}
		if filepath.Ext(d.Name()) != ext {
			return nil // 非本仓库形态的文件：不动
		}
		digest := strings.TrimSuffix(d.Name(), ext)
		if !ValidDigest(digest) {
			return nil // 异常文件名：保守跳过
		}
		res.Scanned++
		if _, ok := reachable[digest]; ok {
			return nil
		}
		fi, err := os.Stat(p)
		if err != nil {
			return err
		}
		res.Orphans++
		res.FreedBytes += fi.Size()
		if !opts.DryRun {
			if err := os.Remove(p); err != nil {
				return err
			}
			res.Deleted++
		}
		if len(res.Details) < maxDetails {
			res.Details = append(res.Details, digest)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !opts.DryRun && res.Deleted > 0 {
		removeEmptyDirTree(dataRoot) // 清理腾空的分片目录
	}
	return res, nil
}

// reachableChunks 收集全部快照与镜像引用的块指纹集合。
// 任一文档加载失败即报错（宁可拒绝回收，不可误删——见 ErrGCUnsafe）。
func (r *Repo) reachableChunks() (map[string]struct{}, error) {
	set := map[string]struct{}{}
	add := func(digest string) {
		if ValidDigest(digest) && !IsZeroDigest(digest) {
			set[digest] = struct{}{}
		}
	}
	ids, err := r.snapshotIDs()
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		s, err := r.LoadSnapshot(id)
		if err != nil {
			return nil, fmt.Errorf("%w: 快照 %s", ErrGCUnsafe, id)
		}
		for i := range s.Files {
			for _, c := range s.Files[i].Chunks {
				add(c.Digest)
			}
		}
	}
	imgIDs, err := r.imageIDs()
	if err != nil {
		return nil, err
	}
	for _, id := range imgIDs {
		m, err := r.LoadImage(id)
		if err != nil {
			return nil, fmt.Errorf("%w: 镜像 %s", ErrGCUnsafe, id)
		}
		for i := range m.Extents {
			for _, c := range m.Extents[i].Chunks {
				add(c.Digest)
			}
		}
	}
	return set, nil
}

// removeEmptyDirTree 自底向上删除空目录（root 为空时也会被删除；
// 写入路径都会重新 MkdirAll，无副作用）。
func removeEmptyDirTree(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() {
			removeEmptyDirTree(filepath.Join(dir, e.Name()))
		}
	}
	if entries, err = os.ReadDir(dir); err == nil && len(entries) == 0 {
		_ = os.Remove(dir)
	}
}
