package storage

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// GC 与恢复点删除的回归：可达块保留、孤儿块回收、损坏文档拒绝执行。

func putTestChunk(t *testing.T, r *Repo, data []byte) string {
	t.Helper()
	id, _, _, err := r.PutChunk(data)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// testSnapshot 手工构造一份合法快照文档（引用给定块指纹）。
func testSnapshot(id string, digests ...string) *Snapshot {
	s := &Snapshot{
		Version: SnapshotVersion, ID: id, Time: time.Now().UnixNano(),
		Host: "gc-host", Source: "/gc/src",
	}
	if len(digests) > 0 {
		var size int64
		chunks := make([]ChunkRef, 0, len(digests))
		for i, d := range digests {
			chunks = append(chunks, ChunkRef{Digest: d, RawLen: 100 + i})
			size += int64(100 + i)
		}
		s.Files = []FileEntry{{Path: "a.bin", Size: size, Mode: 0o644, ModTime: time.Now().UnixNano(), Chunks: chunks}}
	}
	return s
}

func chunkFileCount(t *testing.T, r *Repo) int {
	t.Helper()
	n := 0
	_ = filepath.WalkDir(filepath.Join(r.root, "data"), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			n++
		}
		return nil
	})
	return n
}

func TestGCReclaimsOrphans(t *testing.T) {
	repo, err := Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d1 := putTestChunk(t, repo, bytes.Repeat([]byte("A"), 1000))
	putTestChunk(t, repo, bytes.Repeat([]byte("B"), 2000)) // d2：孤儿候选
	snap := testSnapshot("20261225-000000-gc01", d1)
	if err := repo.SaveSnapshot(snap); err != nil {
		t.Fatal(err)
	}

	// dry-run：d2 是孤儿，d1 可达；只统计不删除
	res, err := repo.GC(GCOptions{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Orphans != 1 || res.Deleted != 0 || res.FreedBytes <= 0 || chunkFileCount(t, repo) != 2 {
		t.Fatalf("dry-run 结果不对: %+v, 盘上块文件 %d", res, chunkFileCount(t, repo))
	}

	// 实删：d2 回收，d1 保留且仍可读
	res, err = repo.GC(GCOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted != 1 || chunkFileCount(t, repo) != 1 {
		t.Fatalf("GC 结果不对: %+v, 盘上块文件 %d", res, chunkFileCount(t, repo))
	}
	if _, err := repo.GetChunk(d1); err != nil {
		t.Fatalf("可达块不应被回收: %v", err)
	}

	// 删除快照 → d1 成为孤儿 → 回收后 data/ 清空
	if err := repo.DeleteSnapshot(snap.ID); err != nil {
		t.Fatal(err)
	}
	res, err = repo.GC(GCOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Orphans != 1 || res.Deleted != 1 || chunkFileCount(t, repo) != 0 {
		t.Fatalf("删除后 GC 结果不对: %+v, 盘上块文件 %d", res, chunkFileCount(t, repo))
	}

	// 重复删除 → 报不存在
	if err := repo.DeleteSnapshot(snap.ID); err == nil {
		t.Fatal("重复删除应报错")
	}
}

func TestGCRefusesOnUnreadableDoc(t *testing.T) {
	repo, err := Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	putTestChunk(t, repo, bytes.Repeat([]byte("C"), 500))
	// 一份损坏的快照文档：GC 必须拒绝执行，而不是把它的块当孤儿删掉
	bad := filepath.Join(repo.snapshotDir(), "20261225-000000-bad01.json")
	if err := os.WriteFile(bad, []byte("{corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.GC(GCOptions{}); !errors.Is(err, ErrGCUnsafe) {
		t.Fatalf("损坏文档应拒绝 GC: %v", err)
	}
	if chunkFileCount(t, repo) != 1 {
		t.Fatal("拒绝执行时不应删除任何块")
	}
}

// TestSnapshotLockProtection 验证删除保护：锁定期内拒绝删除，
// 解锁或过期后恢复；GC 不动锁定快照引用的块。
func TestSnapshotLockProtection(t *testing.T) {
	repo, err := Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d1 := putTestChunk(t, repo, bytes.Repeat([]byte("A"), 500))

	snap := testSnapshot("20261225-000000-lk01", d1)
	if err := repo.SaveSnapshot(snap); err != nil {
		t.Fatal(err)
	}
	// 锁定至未来：删除被拒，快照仍可读、块不被 GC 回收
	if err := repo.LockSnapshot(snap.ID, time.Now().Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := repo.DeleteSnapshot(snap.ID); err == nil {
		t.Fatal("锁定期内删除应被拒绝")
	}
	if _, err := repo.GC(GCOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.LoadSnapshot(snap.ID); err != nil {
		t.Fatalf("锁定快照应仍可读: %v", err)
	}
	// 解锁：删除成功
	if err := repo.UnlockSnapshot(snap.ID); err != nil {
		t.Fatal(err)
	}
	if err := repo.DeleteSnapshot(snap.ID); err != nil {
		t.Fatal(err)
	}
	// 锁已过期：删除不受阻
	snap2 := testSnapshot("20261225-000000-lk02", d1)
	if err := repo.SaveSnapshot(snap2); err != nil {
		t.Fatal(err)
	}
	if err := repo.LockSnapshot(snap2.ID, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := repo.DeleteSnapshot(snap2.ID); err != nil {
		t.Fatalf("锁过期后应可删除: %v", err)
	}
}

func TestDeleteMissing(t *testing.T) {
	repo, err := Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.DeleteSnapshot("20261225-000000-no01"); err == nil {
		t.Fatal("删除不存在的快照应报错")
	}
	if err := repo.DeleteImage("20261225-000000-no01"); err == nil {
		t.Fatal("删除不存在的镜像应报错")
	}
	if err := repo.DeleteSnapshot("bad id!"); err == nil {
		t.Fatal("非法 ID 应报错")
	}
}
