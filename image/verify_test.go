package image

import (
	"math/rand"
	"os"
	"path/filepath"
	"testing"

	"sysos_backup/storage"
)

// TestImageVerify 验证镜像完整性校验：完好镜像全部通过；
// 篡改一个落盘块后，校验必须报出该块（缺失/损坏都能暴露）。
func TestImageVerify(t *testing.T) {
	repo, err := storage.Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "disk.img")
	disk := make([]byte, 2<<20)
	r := rand.New(rand.NewSource(9))
	if _, err := r.Read(disk); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, disk, 0o644); err != nil {
		t.Fatal(err)
	}
	meta, err := Backup(repo, src, "verify", Options{})
	if err != nil {
		t.Fatal(err)
	}
	if meta.Stats.ChunksNew == 0 {
		t.Fatal("应有新块")
	}

	// 完好镜像：全部块通过
	res, err := Verify(repo, meta.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !res.OK() || res.Verified != res.Refs || res.Refs == 0 {
		t.Fatalf("完好镜像校验应全通过: %+v", res)
	}
	// VerifyAll 同样通过
	all, err := VerifyAll(repo, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 || !all[0].OK() {
		t.Fatalf("VerifyAll: %+v", all)
	}

	// 篡改一个落盘块（data/ 下的块文件，后缀随仓库模式为 .zst/.enc）：校验必须报错
	dataDir := filepath.Join(repo.Root(), "data")
	tampered := 0
	err = filepath.WalkDir(dataDir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || tampered > 0 {
			return err
		}
		b, rerr := os.ReadFile(p)
		if rerr != nil || len(b) < 16 {
			return rerr
		}
		b[len(b)/2] ^= 0xFF
		if werr := os.WriteFile(p, b, 0o644); werr != nil {
			return werr
		}
		tampered++
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if tampered != 1 {
		t.Fatalf("应恰好篡改 1 个块文件，实际 %d", tampered)
	}

	res, err = Verify(repo, meta.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.OK() || len(res.Problems) == 0 {
		t.Fatal("篡改块后校验应报错")
	}
	t.Logf("篡改检出: %d/%d 块问题，例: %s", len(res.Problems), res.Refs, res.Problems[0])

	// 恢复也会因坏块失败（读取即校验）
	dst := filepath.Join(t.TempDir(), "restored.img")
	if _, err := Restore(repo, meta.ID, dst, RestoreOptions{}); err == nil {
		t.Fatal("坏块镜像恢复应失败")
	}
}
