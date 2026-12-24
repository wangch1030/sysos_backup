//go:build unix

package backup

import (
	"os"
	"path/filepath"
	"testing"
)

// TestRestorePreservesPermissions 验证权限位在备份→恢复后保持不变。
func TestRestorePreservesPermissions(t *testing.T) {
	repo := newRepo(t)
	src := filepath.Join(t.TempDir(), "src")
	modes := []os.FileMode{0o600, 0o640, 0o755, 0o444}
	for _, mode := range modes {
		p := filepath.Join(src, mode.String()+".bin")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, randBytes(1000, int64(mode)), mode); err != nil {
			t.Fatal(err)
		}
	}
	snap := mustBackup(t, repo, src, "")
	dest := mustRestore(t, repo, snap.ID)

	for _, mode := range modes {
		info, err := os.Stat(filepath.Join(dest, mode.String()+".bin"))
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != mode {
			t.Errorf("权限未恢复: want %o got %o", mode, got)
		}
	}
}
