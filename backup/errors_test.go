package backup

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestBackupRecordsUnreadableEntry 验证个别条目读不了（被独占占用、权限不足）时，
// 备份继续进行并把失败的条目记入快照，而不是整个任务失败。
// 失败的文件在这个恢复点里是缺失的，所以必须留下记录供使用者查看。
func TestBackupRecordsUnreadableEntry(t *testing.T) {
	repo := newRepo(t)
	src := filepath.Join(t.TempDir(), "src")
	good := randBytes(3<<20, 51)
	writeFile(t, filepath.Join(src, "good.bin"), good)
	release, ok := makeUnreadableEntry(t, src)
	if !ok {
		t.Skip("当前环境无法构造不可读条目")
	}
	t.Cleanup(release)

	snap, err := Backup(repo, src, "")
	if err != nil {
		t.Fatalf("个别条目不可读不应导致备份失败: %v", err)
	}
	if snap.Stats.FilesErrored != 1 || len(snap.Errors) != 1 {
		t.Fatalf("应恰好记录 1 个出错条目: %+v", snap.Errors)
	}
	if e := snap.Errors[0]; !strings.Contains(e.Path, "locked") || e.Err == "" {
		t.Fatalf("出错记录应指明路径与原因: %+v", e)
	}
	t.Logf("记录的出错条目: %+v", snap.Errors[0])

	assertFileContent(t, filepath.Join(mustRestore(t, repo, snap.ID), "good.bin"), good)
	// 列表摘要里能看出这次备份不完整
	list, err := repo.ListSnapshots()
	if err != nil || len(list) != 1 || list[0].FileErrors != 1 {
		t.Fatalf("列表摘要应反映不完整的备份: %v %+v", err, list)
	}
}

// TestBackupFailsWhenNothingReadable 验证整棵树都读不了时备份直接失败，
// 而不是保存一个"看起来数据全没了"的空快照。
func TestBackupFailsWhenNothingReadable(t *testing.T) {
	repo := newRepo(t)
	src := filepath.Join(t.TempDir(), "src")
	release, ok := makeUnreadableEntry(t, src)
	if !ok {
		t.Skip("当前环境无法构造不可读条目")
	}
	t.Cleanup(release)

	if _, err := Backup(repo, src, ""); err == nil {
		t.Fatal("没有任何文件被成功备份且有出错记录时，备份应失败")
	}
	if list, _ := repo.ListSnapshots(); len(list) != 0 {
		t.Fatalf("失败的备份不应留下快照: %+v", list)
	}
}
