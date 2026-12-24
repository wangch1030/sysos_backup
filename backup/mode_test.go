package backup

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestBackupModes 验证三种备份模式的基线语义与模式记录：
//   - incremental（缺省）：相对上一个快照；
//   - full：不用基线，读取全部（块仍去重）；
//   - differential：相对最近一次 full；无 full 时升级为 full 并如实记录。
//
// 各模式快照都是完整恢复点——最后验证 differential 快照可完整恢复。
func TestBackupModes(t *testing.T) {
	repo := newRepo(t)
	src := filepath.Join(t.TempDir(), "src")
	writeFile(t, filepath.Join(src, "a.txt"), []byte("aa"))
	writeFile(t, filepath.Join(src, "b.txt"), []byte("bb"))
	host := "mode-host"

	// ① 首次 incremental：全部读取，但记录为 incremental
	s1, err := BackupWith(repo, src, "", Options{Host: host, Mode: "incremental"})
	if err != nil {
		t.Fatal(err)
	}
	if s1.Mode != "incremental" || s1.Stats.FilesUnchanged != 0 {
		t.Fatalf("首次备份: mode=%s stats=%+v", s1.Mode, s1.Stats)
	}

	// ② incremental：只处理相对上一个快照的变化
	writeFile(t, filepath.Join(src, "a.txt"), []byte("bbb"))
	s2, err := BackupWith(repo, src, "", Options{Host: host})
	if err != nil {
		t.Fatal(err)
	}
	if s2.Mode != "incremental" || s2.Stats.FilesChanged != 1 || s2.Stats.FilesUnchanged != 1 {
		t.Fatalf("增量基线不对: %+v", s2.Stats)
	}

	// ③ differential 无 full 基线 → 升级 full（读取全部）
	writeFile(t, filepath.Join(src, "b.txt"), []byte("cccc"))
	s3, err := BackupWith(repo, src, "", Options{Host: host, Mode: "differential"})
	if err != nil {
		t.Fatal(err)
	}
	if s3.Mode != "full" || s3.Stats.FilesUnchanged != 0 {
		t.Fatalf("无 full 基线应升级 full: mode=%s stats=%+v", s3.Mode, s3.Stats)
	}

	// ④ differential 有 full 基线（s3）：只处理相对它的变化
	writeFile(t, filepath.Join(src, "a.txt"), []byte("ddddd"))
	s4, err := BackupWith(repo, src, "", Options{Host: host, Mode: "differential"})
	if err != nil {
		t.Fatal(err)
	}
	if s4.Mode != "differential" || s4.Stats.FilesChanged != 1 || s4.Stats.FilesUnchanged != 1 {
		t.Fatalf("累计增量基线应为最近 full: %+v", s4.Stats)
	}

	// ⑤ incremental 相对上一个快照（s4）：无变化 → 零读取。
	// 快照 ID 是秒级时间戳，同一秒内先后顺序不定——跨秒边界再备份，
	// 保证"最新快照"就是 s4（与 ctime_test 的跨秒手法一致）。
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second)))
	s5, err := BackupWith(repo, src, "", Options{Host: host, Mode: "incremental"})
	if err != nil {
		t.Fatal(err)
	}
	if s5.Stats.BytesScanned != 0 {
		t.Fatalf("无变化应零读取: %+v", s5.Stats)
	}

	// ⑥ 非法模式报错
	if _, err := BackupWith(repo, src, "", Options{Host: host, Mode: "bogus"}); err == nil {
		t.Fatal("非法模式应报错")
	}

	// ⑦ differential 快照也是完整恢复点
	dest := mustRestore(t, repo, s4.ID)
	for name, want := range map[string]string{"a.txt": "ddddd", "b.txt": "cccc"} {
		got, err := os.ReadFile(filepath.Join(dest, name))
		if err != nil || string(got) != want {
			t.Fatalf("恢复 %s: got %q err %v", name, got, err)
		}
	}
}
