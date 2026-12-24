package backup

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"sysos_backup/storage"
)

// snapshotWithFile 构造一个只含单条文件记录的快照，文件 path 的内容为 10 个零字节。
func snapshotWithFile(path string) *storage.Snapshot {
	return &storage.Snapshot{
		Version: storage.SnapshotVersion, ID: "20261208-000000-aaaa", Time: 1, Host: "h", Source: "/s",
		Files: []storage.FileEntry{{
			Path: path, Size: 10, Mode: 0o644, ModTime: 1,
			Chunks: []storage.ChunkRef{{Digest: storage.ZeroDigest(10), RawLen: 10}},
		}},
	}
}

// listDir 返回目录下所有条目的相对路径（递归）。
func listDir(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p != root {
			rel, _ := filepath.Rel(root, p)
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestRestoreRejectsUnsafePaths 是恢复路径防越界的回归用例。
// 这些快照被直接交给 RestoreSnapshot，检验的是恢复逻辑自身的防御，
// 不依赖存储层加载时的校验（两层各自独立把关）。
//
// 对每个不安全路径：恢复必须报错，且除了空的目标目录之外不得产生任何文件。
func TestRestoreRejectsUnsafePaths(t *testing.T) {
	unsafe := []string{
		"../outside.txt",
		"docs/../../outside.txt",
		"docs/../outside.txt",
		"a/b/../../../outside.txt",
		"..",
		".",
		"",
		"a/..",
		"a/./b.txt",
		"a//b.txt",
		"/abs.txt",
		"a\x00b",
	}
	if runtime.GOOS == "windows" {
		// 在 Windows 上会被系统重新解释的文件名。
		// 反斜杠会被当作分隔符，清理 "a\..\..\x" 之后就能逃出目标目录。
		unsafe = append(unsafe,
			`..\outside.txt`,
			`a\..\..\outside.txt`,
			`a\b.txt`,
			`C:\outside.txt`,
			`C:outside.txt`,
			`a:b`,
			"NUL", "con.txt", "COM1", "lpt1.log", "a.", "a ", "a?b", "a*b", `a"b`,
		)
	}
	for _, path := range unsafe {
		repo := newRepo(t)
		parent := t.TempDir()
		dest := filepath.Join(parent, "out")
		_, _, err := RestoreSnapshot(repo, snapshotWithFile(path), dest)
		if err == nil {
			t.Errorf("路径 %q 应被拒绝", path)
		}
		// 目标目录可以先建出来，但其中与之外都不得再出现任何条目。
		if got := listDir(t, parent); len(got) != 0 && !(len(got) == 1 && got[0] == "out") {
			t.Errorf("路径 %q 被拒绝后不应留下任何文件, got %q", path, got)
		}
	}

	// 对照组：普通路径正常恢复
	repo := newRepo(t)
	dest := filepath.Join(t.TempDir(), "out")
	if n, _, err := RestoreSnapshot(repo, snapshotWithFile("docs/说明.txt"), dest); err != nil || n != 1 {
		t.Fatalf("普通路径应能恢复: n=%d err=%v", n, err)
	}
	assertFileContent(t, filepath.Join(dest, "docs", "说明.txt"), make([]byte, 10))
}

// TestRestoreRefusesSymlinkedDirectories 验证恢复目标里事先埋着的符号链接不会被写穿。
func TestRestoreRefusesSymlinkedDirectories(t *testing.T) {
	repo := newRepo(t)
	base := t.TempDir()
	outside := filepath.Join(base, "outside")
	dest := filepath.Join(base, "dest")
	for _, d := range []string{outside, dest} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(dest, "sub")); err != nil {
		t.Skipf("当前环境无法创建符号链接: %v", err)
	}

	snap := snapshotWithFile("sub/pwned.txt")
	snap.Files = append(snap.Files, snapshotWithFile("ok.txt").Files[0])
	if _, _, err := RestoreSnapshot(repo, snap, dest); err == nil {
		t.Fatal("经过符号链接目录的恢复应被拒绝")
	}
	if got := listDir(t, outside); len(got) != 0 {
		t.Fatalf("数据被写到了恢复目标之外: %q", got)
	}
	if got := listDir(t, filepath.Join(dest, "sub")); len(got) != 0 {
		t.Fatalf("链接目标下不应有文件: %q", got)
	}
}

// TestRestoreFailureKeepsExistingFile 验证恢复中途失败时，
// 目标位置上原有的完整文件不会被截断，也不残留临时文件。
func TestRestoreFailureKeepsExistingFile(t *testing.T) {
	repo := newRepo(t)
	// 引用了一个从未写入仓库的块：恢复会在写文件的过程中失败
	missing := storage.ChunkDigest([]byte("这个块从未写入仓库"))
	snap := snapshotWithFile("a.txt")
	snap.Files[0].Chunks = []storage.ChunkRef{{Digest: missing, RawLen: 10}}

	dest := filepath.Join(t.TempDir(), "dest")
	old := []byte("OLD CONTENT - MUST SURVIVE")
	writeFile(t, filepath.Join(dest, "a.txt"), old)
	if _, _, err := RestoreSnapshot(repo, snap, dest); err == nil {
		t.Fatal("块缺失时恢复应报错")
	}
	assertFileContent(t, filepath.Join(dest, "a.txt"), old)
	if got := listDir(t, dest); len(got) != 1 || got[0] != "a.txt" {
		t.Fatalf("失败的恢复不应残留临时文件: %q", got)
	}
}

// TestRestoreRejectsDestInsideRepo 验证恢复目标不能落在仓库目录里。
func TestRestoreRejectsDestInsideRepo(t *testing.T) {
	repo := newRepo(t)
	snap := snapshotWithFile("a.txt")
	for _, dest := range []string{repo.Root(), filepath.Join(repo.Root(), "restored")} {
		if _, _, err := RestoreSnapshot(repo, snap, dest); err == nil {
			t.Errorf("恢复目标 %s 位于仓库之内时应报错", dest)
		}
	}
	for _, p := range []string{filepath.Join(repo.Root(), "a.txt"), filepath.Join(repo.Root(), "restored")} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("被拒绝的恢复不应在仓库内留下 %s", p)
		}
	}
}

// TestRestorePreservesModificationTime 验证恢复后文件的修改时间与备份时一致。
func TestRestorePreservesModificationTime(t *testing.T) {
	repo := newRepo(t)
	src := filepath.Join(t.TempDir(), "src")
	writeFile(t, filepath.Join(src, "a.txt"), []byte("a"))
	want := time.Unix(1_600_000_000, 0)
	if err := os.Chtimes(filepath.Join(src, "a.txt"), want, want); err != nil {
		t.Fatal(err)
	}
	snap := mustBackup(t, repo, src, "")
	got, err := os.Stat(filepath.Join(mustRestore(t, repo, snap.ID), "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if d := got.ModTime().Sub(want); d > time.Second || d < -time.Second {
		t.Fatalf("修改时间未恢复: got %v want %v", got.ModTime(), want)
	}
}
