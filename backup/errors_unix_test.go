//go:build unix

package backup

import (
	"os"
	"path/filepath"
	"testing"
)

// makeUnreadableEntry 在 source 下放一个对其去掉全部权限位的目录，
// 模拟备份账号无权访问的目录。返回撤销函数与是否构造成功；调用方应在用完后调用撤销函数。
func makeUnreadableEntry(t *testing.T, source string) (release func(), ok bool) {
	t.Helper()
	sub := filepath.Join(source, "locked")
	writeFile(t, filepath.Join(sub, "secret.bin"), randBytes(1000, 31))
	if err := os.Chmod(sub, 0); err != nil {
		t.Fatal(err)
	}
	release = func() { _ = os.Chmod(sub, 0o755) }
	// root 等特权用户不受权限位约束，这种环境下构造不出"不可读"
	if _, err := os.ReadDir(sub); err == nil {
		release()
		return func() {}, false
	}
	return release, true
}
