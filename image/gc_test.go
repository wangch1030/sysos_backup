package image

import (
	"math/rand"
	"os"
	"path/filepath"
	"testing"

	"sysos_backup/storage"
)

// TestImageDeleteReclaimsViaGC 验证镜像块的回收集成：
// 镜像存活时其块全部可达（GC 不动）；删除镜像后 GC 回收全部块。
func TestImageDeleteReclaimsViaGC(t *testing.T) {
	repo, err := storage.Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "disk.img")
	disk := make([]byte, 1<<20)
	r := rand.New(rand.NewSource(5))
	if _, err := r.Read(disk); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, disk, 0o644); err != nil {
		t.Fatal(err)
	}
	meta, err := Backup(repo, src, "gc", Options{})
	if err != nil {
		t.Fatal(err)
	}
	if meta.Stats.ChunksNew == 0 {
		t.Fatal("应有新块")
	}

	// 删除前：无孤儿
	res, err := repo.GC(storage.GCOptions{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Orphans != 0 {
		t.Fatalf("镜像块应全部可达: %+v", res)
	}

	// 删除后：GC 回收全部块
	if err := repo.DeleteImage(meta.ID); err != nil {
		t.Fatal(err)
	}
	res, err = repo.GC(storage.GCOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Orphans == 0 || res.Deleted != res.Orphans {
		t.Fatalf("应回收镜像块: %+v", res)
	}
}
