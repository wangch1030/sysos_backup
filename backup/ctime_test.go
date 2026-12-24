//go:build linux || darwin || dragonfly || freebsd || netbsd || openbsd

package backup

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestBackupDetectsReplacedFileWithPreservedMtime 验证"大小、修改时间都没变，内容却不同"的替换
// （rsync -a、cp -p、解包保留时间戳的归档之后很常见）能被发现：
// 替换必然产生新的 inode 变更时间（ctime），而 ctime 无法在用户态随意改回。
func TestBackupDetectsReplacedFileWithPreservedMtime(t *testing.T) {
	repo := newRepo(t)
	src := filepath.Join(t.TempDir(), "src")
	p := filepath.Join(src, "a.bin")
	dataA := randBytes(3<<20, 61)
	dataB := randBytes(3<<20, 62)
	stamp := time.Unix(1_700_000_000, 0)

	writeFile(t, p, dataA)
	if err := os.Chtimes(p, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	mustBackup(t, repo, src, "")

	// 部分文件系统的 ctime 只有秒级精度：跨过一个整秒，确保两次变更的 ctime 一定不同。
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(2 * time.Second)))

	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	writeFile(t, p, dataB)
	if err := os.Chtimes(p, stamp, stamp); err != nil {
		t.Fatal(err)
	}

	snap := mustBackup(t, repo, src, "")
	if snap.Stats.FilesChanged != 1 || snap.Stats.FilesUnchanged != 0 {
		t.Fatalf("被替换的文件应被识别为已变化: %+v", snap.Stats)
	}
	assertFileContent(t, filepath.Join(mustRestore(t, repo, snap.ID), "a.bin"), dataB)
}
