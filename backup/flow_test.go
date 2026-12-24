package backup

import (
	"bytes"
	"errors"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"sysos_backup/storage"
)

func newRepo(t *testing.T) *storage.Repo {
	t.Helper()
	repo, err := storage.Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return repo
}

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func randBytes(n int, seed int64) []byte {
	r := rand.New(rand.NewSource(seed))
	b := make([]byte, n)
	_, _ = r.Read(b)
	return b
}

func mustBackup(t *testing.T, repo *storage.Repo, source, tag string) *storage.Snapshot {
	t.Helper()
	snap, err := Backup(repo, source, tag)
	if err != nil {
		t.Fatalf("backup %s: %v", source, err)
	}
	return snap
}

// mustRestore 恢复快照到一个新建的临时目录并返回该目录。
func mustRestore(t *testing.T, repo *storage.Repo, id string) string {
	t.Helper()
	dest := filepath.Join(t.TempDir(), "restore")
	if _, _, err := Restore(repo, id, dest); err != nil {
		t.Fatalf("restore %s: %v", id, err)
	}
	return dest
}

func assertFileContent(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s 内容不一致: got %d 字节, want %d 字节", path, len(got), len(want))
	}
}

func TestBackupIncrementalAndRestore(t *testing.T) {
	repo := newRepo(t)
	src := filepath.Join(t.TempDir(), "src")

	// 一个 8MiB 的随机文件 + 一个 2MiB 的全零文件 + 一个小文件
	big := randBytes(8<<20, 2026)
	origBig := bytes.Clone(big)
	writeFile(t, filepath.Join(src, "docs", "big.bin"), big)
	writeFile(t, filepath.Join(src, "zeros.bin"), make([]byte, 2<<20))
	note := []byte("hello sysos_backup\n")
	writeFile(t, filepath.Join(src, "note.txt"), note)

	// 第一次备份：全部是新块，零块只记指纹不落盘。
	snap1 := mustBackup(t, repo, src, "first")
	if got := snap1.Stats; got.FilesScanned != 3 || got.FilesChanged != 3 || got.FilesUnchanged != 0 {
		t.Fatalf("首次备份统计不对: %+v", got)
	}
	if want := int64(len(big) + len(note)); snap1.Stats.BytesUploaded != want {
		t.Fatalf("首次备份应上传全部非零字节: got %d want %d", snap1.Stats.BytesUploaded, want)
	}
	if snap1.Stats.ZeroBytes < 2<<20 || snap1.Stats.ChunksNew == 0 {
		t.Fatalf("零块检测未生效: %+v", snap1.Stats)
	}
	if err := snap1.Validate(); err != nil {
		t.Fatalf("快照元数据应自洽: %v", err)
	}
	if res, err := repo.VerifySnapshot(snap1.ID); err != nil || !res.OK() {
		t.Fatalf("首次备份后校验应通过: %v %+v", err, res)
	}

	// 第二次备份（无变化）：不读文件、不写块。
	snap2 := mustBackup(t, repo, src, "second")
	if got := snap2.Stats; got.FilesChanged != 0 || got.FilesUnchanged != 3 {
		t.Fatalf("增量失败: %+v", got)
	}
	if snap2.Stats.BytesScanned != 0 || snap2.Stats.BytesUploaded != 0 {
		t.Fatalf("无变化备份不应产生读写: %+v", snap2.Stats)
	}

	// 修改 big.bin 中部的 1MiB（偏移 3.5MiB 处）。
	const patchOffset = 3<<20 + 512<<10
	copy(big[patchOffset:patchOffset+1<<20], randBytes(1<<20, 777))
	writeFile(t, filepath.Join(src, "docs", "big.bin"), big)

	snap3 := mustBackup(t, repo, src, "third")
	if got := snap3.Stats; got.FilesChanged != 1 || got.FilesUnchanged != 2 {
		t.Fatalf("增量判断错误: %+v", got)
	}
	// 补丁之前的内容一字未变，完全落在补丁之前的旧块必然被复用。
	// 每块不超过 2MiB，所以至少有 3.5MiB - 2MiB = 1.5MiB 的旧块被复用。
	if snap3.Stats.BytesDedupSaved < 1<<20 {
		t.Fatalf("局部修改后应大量复用旧块: dedupSaved=%d", snap3.Stats.BytesDedupSaved)
	}
	if snap3.Stats.BytesUploaded >= snap1.Stats.BytesUploaded-1<<20 {
		t.Fatalf("局部修改应显著减少写入: 第三次=%d 首次=%d", snap3.Stats.BytesUploaded, snap1.Stats.BytesUploaded)
	}
	t.Logf("局部修改 1MiB：新写入 %d 字节，复用 %d 字节", snap3.Stats.BytesUploaded, snap3.Stats.BytesDedupSaved)

	// 恢复：两个恢复点各自独立，内容与当时的源文件逐字节一致。
	dst1 := mustRestore(t, repo, snap1.ID)
	assertFileContent(t, filepath.Join(dst1, "docs", "big.bin"), origBig)
	assertFileContent(t, filepath.Join(dst1, "zeros.bin"), make([]byte, 2<<20))
	assertFileContent(t, filepath.Join(dst1, "note.txt"), note)

	dst3 := mustRestore(t, repo, snap3.ID)
	assertFileContent(t, filepath.Join(dst3, "docs", "big.bin"), big)
	assertFileContent(t, filepath.Join(dst3, "note.txt"), note)

	if st, err := repo.Stats(); err != nil || st.TempFiles != 0 {
		t.Fatalf("备份后不应残留临时文件: %v %+v", err, st)
	}
}

// TestBackupBaselineScopedToSourceAndHost 是数据正确性的回归用例：
// 增量基线必须取自"同一主机、同一备份源"的上一个快照。
// 不同来源之间同名、同大小、同修改时间而内容不同的文件很常见，
// 跨来源复用块清单会把别的来源的数据写进本次恢复点，且事后毫无迹象。
func TestBackupBaselineScopedToSourceAndHost(t *testing.T) {
	repo := newRepo(t)
	base := t.TempDir()
	srcA := filepath.Join(base, "a")
	srcB := filepath.Join(base, "b")

	dataA := randBytes(3<<20, 1)
	dataB := randBytes(3<<20, 2)
	writeFile(t, filepath.Join(srcA, "x.bin"), dataA)
	writeFile(t, filepath.Join(srcB, "x.bin"), dataB)
	// 把两个文件的修改时间设成完全相同
	stamp := time.Unix(1_700_000_000, 0)
	for _, p := range []string{filepath.Join(srcA, "x.bin"), filepath.Join(srcB, "x.bin")} {
		if err := os.Chtimes(p, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}

	snapA := mustBackup(t, repo, srcA, "")

	// 同一主机、另一个备份源：B 没有基线，必须读取自己的文件。
	snapB := mustBackup(t, repo, srcB, "")
	if snapB.Stats.FilesChanged != 1 || snapB.Stats.FilesUnchanged != 0 {
		t.Fatalf("不同备份源不应共用增量基线: %+v", snapB.Stats)
	}
	assertFileContent(t, filepath.Join(mustRestore(t, repo, snapB.ID), "x.bin"), dataB)

	// 同一路径换了一台主机（或重装过）：路径不变，文件同名同大小同时间，内容不同。
	if err := os.Remove(filepath.Join(srcA, "x.bin")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(srcA, "x.bin"), dataB)
	if err := os.Chtimes(filepath.Join(srcA, "x.bin"), stamp, stamp); err != nil {
		t.Fatal(err)
	}
	snapC, err := BackupWith(repo, srcA, "", Options{Host: "other-host"})
	if err != nil {
		t.Fatal(err)
	}
	if snapC.Stats.FilesChanged != 1 || snapC.Stats.FilesUnchanged != 0 {
		t.Fatalf("不同主机不应共用增量基线: %+v", snapC.Stats)
	}
	assertFileContent(t, filepath.Join(mustRestore(t, repo, snapC.ID), "x.bin"), dataB)

	// 各自来源的第二次备份都应命中自己的基线：全部复用、零读取。
	for _, opts := range []Options{{}, {Host: "other-host"}} {
		again, err := BackupWith(repo, srcA, "", opts)
		if err != nil {
			t.Fatal(err)
		}
		if again.Stats.FilesUnchanged != 1 || again.Stats.BytesScanned != 0 {
			t.Fatalf("host=%q 同一来源的第二次备份应全部复用: %+v", opts.Host, again.Stats)
		}
	}
	againB := mustBackup(t, repo, srcB, "")
	if againB.Stats.FilesUnchanged != 1 || againB.Stats.BytesScanned != 0 {
		t.Fatalf("备份源 B 的第二次备份应全部复用: %+v", againB.Stats)
	}
	// 同名文件、三种内容历史并存，恢复时各归各的。
	assertFileContent(t, filepath.Join(mustRestore(t, repo, snapA.ID), "x.bin"), dataA)
}

func TestBackupMtimeOnlyChange(t *testing.T) {
	repo := newRepo(t)
	src := filepath.Join(t.TempDir(), "src")
	data := randBytes(3<<20, 5)
	writeFile(t, filepath.Join(src, "a.bin"), data)
	mustBackup(t, repo, src, "")

	// 只改修改时间（如 touch）：内容没变，重新读取后所有块都应命中去重。
	newTime := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(src, "a.bin"), newTime, newTime); err != nil {
		t.Fatal(err)
	}
	snap := mustBackup(t, repo, src, "")
	if got := snap.Stats; got.FilesChanged != 1 || got.BytesUploaded != 0 || got.BytesDedupSaved != int64(len(data)) {
		t.Fatalf("仅时间变化的文件应重读但零写入: %+v", got)
	}
}

func TestBackupFileSetChanges(t *testing.T) {
	repo := newRepo(t)
	src := filepath.Join(t.TempDir(), "src")
	writeFile(t, filepath.Join(src, "keep.txt"), []byte("keep"))
	writeFile(t, filepath.Join(src, "gone.txt"), []byte("gone"))
	snap1 := mustBackup(t, repo, src, "")
	if len(snap1.Files) != 2 {
		t.Fatalf("want 2 个文件, got %d", len(snap1.Files))
	}

	// 删除一个、新增一个：每个快照都是当时的完整视图，删除的文件只从新快照消失。
	if err := os.Remove(filepath.Join(src, "gone.txt")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(src, "new", "added.txt"), []byte("added"))
	snap2 := mustBackup(t, repo, src, "")
	if got := snap2.Stats; got.FilesScanned != 2 || got.FilesUnchanged != 1 || got.FilesChanged != 1 {
		t.Fatalf("文件集合变化后的统计不对: %+v", got)
	}
	dst2 := mustRestore(t, repo, snap2.ID)
	assertFileContent(t, filepath.Join(dst2, "new", "added.txt"), []byte("added"))
	if _, err := os.Lstat(filepath.Join(dst2, "gone.txt")); !os.IsNotExist(err) {
		t.Fatalf("已删除的文件不应出现在新快照里: %v", err)
	}
	assertFileContent(t, filepath.Join(mustRestore(t, repo, snap1.ID), "gone.txt"), []byte("gone"))
}

func TestBackupEmptySourceAndEmptyFile(t *testing.T) {
	repo := newRepo(t)
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.MkdirAll(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	snap := mustBackup(t, repo, empty, "")
	if len(snap.Files) != 0 || snap.Stats.FilesScanned != 0 {
		t.Fatalf("空目录应产生空快照: %+v", snap.Stats)
	}
	if _, _, err := Restore(repo, snap.ID, filepath.Join(t.TempDir(), "out")); err != nil {
		t.Fatalf("恢复空快照应成功: %v", err)
	}

	src := filepath.Join(t.TempDir(), "src")
	writeFile(t, filepath.Join(src, "empty.bin"), nil)
	snap = mustBackup(t, repo, src, "")
	if len(snap.Files) != 1 || snap.Files[0].Size != 0 || len(snap.Files[0].Chunks) != 0 {
		t.Fatalf("空文件应记录为无块的条目: %+v", snap.Files)
	}
	assertFileContent(t, filepath.Join(mustRestore(t, repo, snap.ID), "empty.bin"), nil)
}

func TestBackupSkipsNonRegularFiles(t *testing.T) {
	repo := newRepo(t)
	base := t.TempDir()
	src := filepath.Join(base, "src")
	writeFile(t, filepath.Join(src, "real.txt"), []byte("real"))
	target := filepath.Join(base, "target.txt")
	writeFile(t, target, []byte("target"))
	if err := os.Symlink(target, filepath.Join(src, "link.txt")); err != nil {
		t.Skipf("当前环境无法创建符号链接: %v", err)
	}
	snap := mustBackup(t, repo, src, "")
	if got := snap.Stats; got.FilesScanned != 1 || got.FilesSkipped != 1 || got.FilesErrored != 0 {
		t.Fatalf("符号链接应计入跳过而不是备份或报错: %+v", got)
	}
	if len(snap.Files) != 1 || snap.Files[0].Path != "real.txt" {
		t.Fatalf("符号链接不应进入快照: %+v", snap.Files)
	}
}

func TestBackupSnapshotIDs(t *testing.T) {
	re := regexp.MustCompile(`^\d{8}-\d{6}-[0-9a-f]{4}$`)
	for i := 0; i < 200; i++ {
		id := newSnapshotID()
		if !re.MatchString(id) {
			t.Fatalf("快照 ID 格式不对: %q", id)
		}
		if !storage.ValidSnapshotID(id) {
			t.Fatalf("快照 ID 未通过存储层校验: %q", id)
		}
	}
	// 不在这里断言唯一性：后缀只有 16 位，同一秒内取 200 个值撞号是正常现象，
	// 撞号的处理由下面的 TestBackupRegeneratesCollidingSnapshotID 确定性地验证。
}

// TestBackupRegeneratesCollidingSnapshotID 验证快照 ID 撞号时换号重试，
// 已有的快照不会被覆盖。
func TestBackupRegeneratesCollidingSnapshotID(t *testing.T) {
	repo := newRepo(t)
	src := filepath.Join(t.TempDir(), "src")
	writeFile(t, filepath.Join(src, "a.txt"), []byte("a"))

	existing := &storage.Snapshot{Version: storage.SnapshotVersion, ID: "20261208-000000-aaaa", Time: 1, Host: "h", Source: "/s", Tag: "原有快照"}
	if err := repo.SaveSnapshot(existing); err != nil {
		t.Fatal(err)
	}

	orig := newSnapshotID
	calls := 0
	newSnapshotID = func() string {
		calls++
		if calls == 1 {
			return "20261208-000000-aaaa" // 第一次撞号
		}
		return "20261208-000000-bbbb"
	}
	defer func() { newSnapshotID = orig }()

	snap := mustBackup(t, repo, src, "")
	if snap.ID != "20261208-000000-bbbb" || calls != 2 {
		t.Fatalf("撞号后应换号重试: id=%s calls=%d", snap.ID, calls)
	}
	kept, err := repo.LoadSnapshot("20261208-000000-aaaa")
	if err != nil || kept.Tag != "原有快照" {
		t.Fatalf("原有快照不应被覆盖: %+v %v", kept, err)
	}
}

// TestBackupProgress 验证进度回调至少触发两次（开始一次、结束一次），且结束时的累计值准确。
func TestBackupProgress(t *testing.T) {
	repo := newRepo(t)
	src := filepath.Join(t.TempDir(), "src")
	data := randBytes(3<<20, 9)
	writeFile(t, filepath.Join(src, "a.bin"), data)

	var calls []Progress
	_, err := BackupWith(repo, src, "", Options{Progress: func(p Progress) { calls = append(calls, p) }})
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) < 2 {
		t.Fatalf("进度回调应至少触发 2 次, got %d", len(calls))
	}
	last := calls[len(calls)-1]
	if last.FilesScanned != 1 || last.BytesScanned != int64(len(data)) || last.BytesUploaded != int64(len(data)) {
		t.Fatalf("结束时的进度应等于最终统计: %+v", last)
	}
}

func TestBackupRejectsRepoInsideSource(t *testing.T) {
	base := t.TempDir()
	repo, err := storage.Init(filepath.Join(base, "repo"))
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(base, "src")
	writeFile(t, filepath.Join(src, "a.txt"), []byte("a"))

	if _, err := Backup(repo, base, ""); err == nil {
		t.Fatal("备份源包含仓库目录时应报错")
	}
	if _, err := Backup(repo, filepath.Join(base, "repo"), ""); err == nil {
		t.Fatal("备份源就是仓库目录时应报错")
	}
	if _, err := Backup(repo, filepath.Join(base, "no-such-dir"), ""); err == nil {
		t.Fatal("备份源不存在时应报错")
	}
	if _, err := Backup(repo, filepath.Join(src, "a.txt"), ""); err == nil {
		t.Fatal("备份源是文件时应报错")
	}
	if list, _ := repo.ListSnapshots(); len(list) != 0 {
		t.Fatalf("被拒绝的备份不应留下快照: %+v", list)
	}
	// 兄弟目录没有问题
	mustBackup(t, repo, src, "")
}

// fakeInfo 是测试用的文件元数据。
type fakeInfo struct {
	name    string
	size    int64
	modTime time.Time
}

func (i fakeInfo) Name() string       { return i.name }
func (i fakeInfo) Size() int64        { return i.size }
func (i fakeInfo) Mode() os.FileMode  { return 0o644 }
func (i fakeInfo) ModTime() time.Time { return i.modTime }
func (i fakeInfo) IsDir() bool        { return false }
func (i fakeInfo) Sys() any           { return nil }

// mutatingFile 模拟"读取期间被修改"的文件：每次读到末尾时，若装有 mutate 就调用一次，
// 随后卸下；要不要继续变由 mutate 自己决定是否重新装上。
type mutatingFile struct {
	data    []byte
	off     int
	modTime time.Time
	mutate  func(*mutatingFile)
}

func (f *mutatingFile) Read(p []byte) (int, error) {
	if f.off >= len(f.data) {
		if f.mutate != nil {
			m := f.mutate
			f.mutate = nil
			m(f)
		}
		return 0, io.EOF
	}
	n := copy(p, f.data[f.off:])
	f.off += n
	return n, nil
}

func (f *mutatingFile) Seek(offset int64, whence int) (int64, error) {
	if offset != 0 || whence != io.SeekStart {
		return 0, errors.New("测试桩只支持 Seek(0, io.SeekStart)")
	}
	f.off = 0
	return 0, nil
}

func (f *mutatingFile) Stat() (os.FileInfo, error) {
	return fakeInfo{name: "a.bin", size: int64(len(f.data)), modTime: f.modTime}, nil
}

func (f *mutatingFile) Close() error { return nil }

// bump 让文件"长大一个字节"，并把修改时间推后。
func bump(f *mutatingFile) {
	f.data = append(f.data, 0x5a)
	f.modTime = f.modTime.Add(time.Second)
}

// growOnce 只变一次：第一次读完时发生变化，重读时已稳定。
func growOnce(f *mutatingFile) { bump(f) }

// growForever 每次读完都变。
func growForever(f *mutatingFile) {
	bump(f)
	f.mutate = growForever
}

// TestBackupFileChangesDuringRead 验证对"备份期间被修改"的文件的处理：
// 读完后对比赛前赛后的状态，不一致就重读；反复变化则保存最后一次读到的内容并如实上报。
func TestBackupFileChangesDuringRead(t *testing.T) {
	newRun := func() *backupRun {
		return &backupRun{
			repo: newRepo(t),
			snap: &storage.Snapshot{Version: storage.SnapshotVersion, ID: "20261208-000000-aaaa", Host: "h", Source: "/s"},
		}
	}
	const size = 200 << 10

	// 情况一：第一次读完后变了一次，重读时已稳定 → 正常保存，不算错误。
	run := newRun()
	f := &mutatingFile{data: randBytes(size, 11), modTime: time.Unix(1_700_000_000, 0), mutate: growOnce}
	entry, err := run.chunkFile(func() (fileHandle, error) { return f, nil }, "a.bin")
	if err != nil || len(run.snap.Errors) != 0 {
		t.Fatalf("重读后稳定不应报错: err=%v errors=%+v", err, run.snap.Errors)
	}
	if entry == nil || int(entry.Size) != len(f.data) || len(f.data) != size+1 {
		t.Fatalf("保存的应是最后一次（已稳定的）读到的内容: size=%v 文件当前 %d 字节", entry, len(f.data))
	}
	if want := int64(2*size + 1); run.snap.Stats.BytesScanned != want {
		t.Fatalf("两次读取都真实发生，统计应累计: scanned=%d want %d", run.snap.Stats.BytesScanned, want)
	}

	// 情况二：每一轮读取期间都在变 → 重试到上限后保存，并记为"可能不一致"。
	run = newRun()
	f = &mutatingFile{data: randBytes(size, 12), modTime: time.Unix(1_700_000_000, 0), mutate: growForever}
	entry, err = run.chunkFile(func() (fileHandle, error) { return f, nil }, "a.bin")
	if err != nil {
		t.Fatalf("持续变化的文件应保存而不是失败: %v", err)
	}
	if len(run.snap.Errors) != 1 || run.snap.Stats.FilesErrored != 1 {
		t.Fatalf("持续变化的文件应记一条告警: %+v", run.snap.Errors)
	}
	// 共读 1 + maxFileRetries 次：保存的是最后一次读到的内容
	if want := size + 1 + maxFileRetries; len(f.data) != want || entry == nil || int(entry.Size) != want-1 {
		t.Fatalf("应重试 %d 次并保存最后一次读到的内容: 文件 %d 字节, entry=%+v", maxFileRetries, len(f.data), entry)
	}
	if want := int64(3*size + 3); run.snap.Stats.BytesScanned != want {
		t.Fatalf("统计应包含所有重试的读取: scanned=%d want %d", run.snap.Stats.BytesScanned, want)
	}
	// 元数据取赛前值：下次备份拿它和当前状态比较，一定会发现不同并重新读取。
	if entry.ModTime >= f.modTime.UnixNano() {
		t.Fatalf("元数据应取赛前值: entry=%d file=%d", entry.ModTime, f.modTime.UnixNano())
	}
}
