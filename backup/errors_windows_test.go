//go:build windows

package backup

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// makeUnreadableEntry 在 source 下放一个被独占打开的文件（不共享读写），
// 备份进程里的其他句柄一律打不开它——模拟被数据库、邮件客户端等程序锁住的文件。
// 返回撤销函数与是否构造成功；调用方应在用完后调用撤销函数。
func makeUnreadableEntry(t *testing.T, source string) (release func(), ok bool) {
	t.Helper()
	path := filepath.Join(source, "locked.bin")
	writeFile(t, path, randBytes(1000, 31))

	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ, 0, nil,
		syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return func() {}, false
	}
	return func() { _ = syscall.CloseHandle(h) }, true
}

// TestRestoreRefusesJunctions 验证恢复目标里的目录联接（junction）不会被写穿。
// 目录联接不需要特权就能创建，是 Windows 上比符号链接更常见的"暗道"。
func TestRestoreRefusesJunctions(t *testing.T) {
	repo := newRepo(t)
	base := t.TempDir()
	outside := filepath.Join(base, "outside")
	dest := filepath.Join(base, "dest")
	for _, d := range []string{outside, dest} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := makeJunction(filepath.Join(dest, "sub"), outside); err != nil {
		t.Skipf("无法创建目录联接: %v", err)
	}

	if _, _, err := RestoreSnapshot(repo, snapshotWithFile("sub/pwned.txt"), dest); err == nil {
		t.Fatal("经过目录联接的恢复应被拒绝")
	}
	if got := listDir(t, outside); len(got) != 0 {
		t.Fatalf("数据被写到了恢复目标之外: %q", got)
	}
}
