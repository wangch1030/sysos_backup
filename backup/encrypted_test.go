package backup

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sysos_backup/storage"
)

// TestEncryptedBackupRestoreE2E 是加密仓库的端到端回归：
// 备份（含增量）→ 校验 → 恢复，覆盖快照元数据加密与块级去重在加密仓库上的行为。
func TestEncryptedBackupRestoreE2E(t *testing.T) {
	const pass = "端到端测试口令-2026"
	root := t.TempDir()
	repo, err := storage.InitEncrypted(root, pass)
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "src")

	big := randBytes(6<<20, 301)
	origBig := bytes.Clone(big)
	secret := []byte("机密文件内容 secret content\n")
	writeFile(t, filepath.Join(src, "docs", "big.bin"), big)
	writeFile(t, filepath.Join(src, "secret.txt"), secret)
	writeFile(t, filepath.Join(src, "zeros.bin"), make([]byte, 2<<20))

	// 首次备份
	snap1, err := Backup(repo, src, "first")
	if err != nil {
		t.Fatal(err)
	}
	if snap1.Stats.FilesChanged != 3 || snap1.Stats.ChunksNew == 0 {
		t.Fatalf("首次备份统计不对: %+v", snap1.Stats)
	}

	// 增量：无变化 → 全复用
	snap2, err := Backup(repo, src, "second")
	if err != nil {
		t.Fatal(err)
	}
	if snap2.Stats.FilesUnchanged != 3 || snap2.Stats.BytesScanned != 0 {
		t.Fatalf("增量失败: %+v", snap2.Stats)
	}

	// 仓库里不应有任何明文（数据与快照元数据）
	probe := []byte("机密文件内容 secret content")
	err = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".enc") {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if bytes.Contains(b, probe) || bytes.Contains(b, []byte("secret.txt")) || bytes.Contains(b, big[:512]) {
			t.Errorf("%s 中出现明文内容", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// 校验 + 恢复 + 逐字节比对
	if res, err := repo.VerifySnapshot(snap1.ID); err != nil || !res.OK() {
		t.Fatalf("verify: %v %+v", err, res)
	}
	dst := mustRestore(t, repo, snap1.ID)
	assertFileContent(t, filepath.Join(dst, "docs", "big.bin"), origBig)
	assertFileContent(t, filepath.Join(dst, "secret.txt"), secret)
	assertFileContent(t, filepath.Join(dst, "zeros.bin"), make([]byte, 2<<20))

	// 用口令重新打开（模拟重启进程），完整流程仍可用
	cred, err := storage.NewCredentialPassphrase(pass)
	if err != nil {
		t.Fatal(err)
	}
	repo2, err := storage.OpenWithCredential(root, cred)
	if err != nil {
		t.Fatal(err)
	}
	if list, err := repo2.ListSnapshots(); err != nil || len(list) != 2 {
		t.Fatalf("重开仓库后列表: %v %+v", err, list)
	}
	dst2 := mustRestore(t, repo2, snap2.ID)
	assertFileContent(t, filepath.Join(dst2, "secret.txt"), secret)

	// 错误口令打不开
	bad, _ := storage.NewCredentialPassphrase("不对的口令-xyz")
	if _, err := storage.OpenWithCredential(root, bad); err == nil {
		t.Fatal("错误口令应解锁失败")
	}
	// 无凭据打不开
	if _, err := storage.Open(root); err == nil {
		t.Fatal("加密仓库无凭据应拒绝打开")
	}
}
