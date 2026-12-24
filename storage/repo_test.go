package storage

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func openTestRepo(t *testing.T) *Repo {
	t.Helper()
	root := t.TempDir()
	repo, err := Init(root)
	if err != nil {
		t.Fatalf("init: %v", err)
	}
	return repo
}

// putChunk 写入一个块并返回其指纹。
func putChunk(t *testing.T, repo *Repo, raw []byte) string {
	t.Helper()
	d, _, _, err := repo.PutChunk(raw)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// repoChunkSize 返回块文件的落盘字节数。
func repoChunkSize(t *testing.T, repo *Repo, digest string) int64 {
	t.Helper()
	fi, err := os.Stat(repo.chunkPath(digest))
	if err != nil {
		t.Fatal(err)
	}
	return fi.Size()
}

func TestPutGetRoundTrip(t *testing.T) {
	repo := openTestRepo(t)
	sizes := []int{1, 1 << 10, 700 << 10, MaxSize - 1, MaxSize}
	for i, size := range sizes {
		for _, kind := range []string{"random", "text"} {
			raw := makeData(size, kind, int64(i)+1)
			d := putChunk(t, repo, raw)
			if d != ChunkDigest(raw) {
				t.Fatalf("%s/%d: 指纹应等于内容的 SHA-256", kind, size)
			}

			// 已存在的块：去重跳过
			id, written, isNew, err := repo.PutChunk(raw)
			if err != nil || isNew || written != 0 || id != d {
				t.Fatalf("%s/%d: 重复写入应去重跳过: id=%s isNew=%v written=%d err=%v", kind, size, id, isNew, written, err)
			}

			// StatChunk 返回的落盘大小应与块文件实际大小一致
			first := repoChunkSize(t, repo, d)
			exists, size2, err := repo.StatChunk(d)
			if err != nil || !exists || size2 != first {
				t.Fatalf("%s/%d: StatChunk=%v,%d,%v want true,%d", kind, size, exists, size2, err, first)
			}

			got, err := repo.GetChunk(d)
			if err != nil {
				t.Fatalf("%s/%d: %v", kind, size, err)
			}
			if !bytes.Equal(got, raw) {
				t.Fatalf("%s/%d: 读回内容与原始不一致", kind, size)
			}
		}
	}
	if _, _, _, err := repo.PutChunk(make([]byte, maxChunkSize+1)); err == nil {
		t.Fatal("超过 maxChunkSize 的块应被拒绝")
	}
	if _, _, _, err := repo.PutChunk(nil); err == nil {
		t.Fatal("空块应被拒绝")
	}
}

func TestZeroChunk(t *testing.T) {
	repo := openTestRepo(t)
	// 全零内容交给 PutChunk：自动识别为零块，不落盘。
	d, written, isNew, err := repo.PutChunk(make([]byte, 1<<20))
	if err != nil || isNew || written != 0 {
		t.Fatalf("零块写入应直接跳过: %d,%v,%v", written, isNew, err)
	}
	if want := ZeroDigest(1 << 20); d != want {
		t.Fatalf("零块指纹 want %s got %s", want, d)
	}
	got, err := repo.GetChunk(d)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1<<20 || !IsZero(got) {
		t.Fatal("零块读回应为指定长度的全零切片")
	}
	exists, size, err := repo.StatChunk(d)
	if err != nil || !exists || size != 0 {
		t.Fatalf("零块 StatChunk 应为 (true, 0), got %v,%d,%v", exists, size, err)
	}
	// 零块不产生数据文件
	st, err := repo.Stats()
	if err != nil {
		t.Fatal(err)
	}
	if st.Chunks != 0 {
		t.Fatalf("零块不应落盘, chunks=%d", st.Chunks)
	}
}

// TestPutComputesDigestInternally 指纹由 PutChunk 内部计算：
// 调用方给错指纹这类错误从接口上就不可能发生。
func TestPutComputesDigestInternally(t *testing.T) {
	repo := openTestRepo(t)
	raw := randBytes(600<<10, 2)
	d1, _, isNew, err := repo.PutChunk(raw)
	if err != nil || !isNew {
		t.Fatalf("首次写入: %v isNew=%v", err, isNew)
	}
	if d1 != ChunkDigest(raw) {
		t.Fatalf("指纹应为内容 SHA-256: %s", d1)
	}
	// 同一内容写第二次，必然命中去重，无论调用方从哪里拿到指纹。
	d2, _, isNew2, err := repo.PutChunk(raw)
	if err != nil || isNew2 || d2 != d1 {
		t.Fatalf("重复写入应去重: d2=%s isNew2=%v err=%v", d2, isNew2, err)
	}
}

// TestMalformedDigestsDoNotPanic 验证畸形指纹（可能来自被篡改的快照文件）只会报错，
// 不会触发切片越界 panic 或超大内存分配。
func TestMalformedDigestsDoNotPanic(t *testing.T) {
	repo := openTestRepo(t)
	raw := randBytes(4096, 21)
	putChunk(t, repo, raw)
	bad := []string{
		"", "a", "ab", "abcd", "abcdef", "zz", strings.Repeat("G", 64),
		"zero-", "zero-0", "zero-01", "zero-1000000000", "zero-99999999999999999999",
		"../x", "..\\x", "abc/def",
	}
	for _, d := range bad {
		if _, _, err := repo.StatChunk(d); err == nil {
			t.Errorf("StatChunk(%q) 应报错", d)
		}
		if _, err := repo.GetChunk(d); err == nil {
			t.Errorf("GetChunk(%q) 应报错", d)
		}
	}
}

func TestCorruptionDetected(t *testing.T) {
	repo := openTestRepo(t)
	raw := randBytes(600<<10, 3)
	d := putChunk(t, repo, raw)

	// 破坏块文件最后一个字节（zstd 帧校验和）
	path := repo.chunkPath(d)
	blob, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	blob[len(blob)-1] ^= 0xFF
	if err := os.WriteFile(path, blob, 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := repo.GetChunk(d); err == nil {
		t.Fatal("损坏块读回应报错")
	}
	res, err := repo.VerifyAll()
	if err != nil {
		t.Fatal(err)
	}
	if res.Corrupt != 1 || res.Checked != 1 {
		t.Fatalf("VerifyAll 应检出 1 个损坏块, got %+v", res)
	}
	if res.OK() {
		t.Fatal("VerifyResult.OK 应为 false")
	}
}

// TestChunkFileCorruption 覆盖块文件的各种损坏形态。
// 安全底线只有一条：GetChunk 要么返回正确内容，要么报错，绝不能悄悄返回错误内容。
func TestChunkFileCorruption(t *testing.T) {
	raw := randBytes(600<<10, 5)
	d := ChunkDigest(raw)
	cases := []struct {
		name string
		blob func(blob []byte) []byte
	}{
		{"文件为空", func(b []byte) []byte { return nil }},
		{"文件过短", func(b []byte) []byte { return b[:5] }},
		{"只有块头", func(b []byte) []byte { return b[:chunkHeaderLen] }},
		{"块头长度为零", func(b []byte) []byte {
			binary.LittleEndian.PutUint64(b[:8], 0)
			return b
		}},
		{"块头长度超大", func(b []byte) []byte {
			binary.LittleEndian.PutUint64(b[:8], 1<<40)
			return b
		}},
		{"块头长度不符", func(b []byte) []byte {
			binary.LittleEndian.PutUint64(b[:8], uint64(len(raw)+1))
			return b
		}},
		{"数据尾部损坏", func(b []byte) []byte { b[len(b)-1] ^= 0xFF; return b }},
		{"数据中部损坏", func(b []byte) []byte { b[len(b)/2] ^= 0xFF; return b }},
		{"数据截断", func(b []byte) []byte { return b[:len(b)/2] }},
		{"数据被替换为其他内容", func(b []byte) []byte {
			comp, err := compressChunk(randBytes(len(raw), 6))
			if err != nil {
				t.Fatal(err)
			}
			return append(b[:8:8], comp...)
		}},
	}
	for _, c := range cases {
		repo := openTestRepo(t)
		putChunk(t, repo, raw)
		path := repo.chunkPath(d)
		blob, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, c.blob(blob), 0o644); err != nil {
			t.Fatal(err)
		}

		got, getErr := repo.GetChunk(d)
		if getErr == nil && !bytes.Equal(got, raw) {
			t.Errorf("%s: 损坏块读回时既没报错、内容也不对", c.name)
		}
		res, err := repo.VerifyAll()
		if err != nil {
			t.Fatal(err)
		}
		if getErr == nil && res.Corrupt != 0 {
			t.Errorf("%s: GetChunk 认为块完好，VerifyAll 却报损坏，二者不一致", c.name)
		}
	}
}

// TestZstdBombRejected 验证"解压后远超块大小"的块文件会被拒绝，
// 而不是按帧头声明的规模分配内存。
func TestZstdBombRejected(t *testing.T) {
	repo := openTestRepo(t)
	const bombSize = 256 << 20
	bomb, err := compressChunk(make([]byte, bombSize))
	if err != nil {
		t.Fatal(err)
	}
	raw := randBytes(600<<10, 7)
	d := ChunkDigest(raw)
	path := repo.chunkPath(d)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	blob := make([]byte, chunkHeaderLen+len(bomb))
	binary.LittleEndian.PutUint64(blob[:8], uint64(len(raw)))
	copy(blob[8:], bomb)
	if err := os.WriteFile(path, blob, 0o644); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	_, getErr := repo.GetChunk(d)
	if getErr == nil {
		t.Fatal("zstd 炸弹应被拒绝")
	}
	t.Logf("炸弹已拒绝（压缩后 %d 字节 → 声明 %d MiB），耗时 %v: %v", len(bomb), bombSize>>20, time.Since(start).Round(time.Millisecond), getErr)
	res, err := repo.VerifyAll()
	if err != nil {
		t.Fatal(err)
	}
	if res.Corrupt != 1 {
		t.Fatalf("VerifyAll 应检出 1 个损坏块, got %+v", res)
	}
}

// TestConcurrentPutSameChunk 验证多个 goroutine 同时写同一批块时：
// 每个块恰好被记为新写入一次，内容正确，且不残留临时文件。
func TestConcurrentPutSameChunk(t *testing.T) {
	repo := openTestRepo(t)
	datas := make([][]byte, 8)
	for i := range datas {
		datas[i] = randBytes(600<<10, int64(100+i))
	}
	var newCount [8]int32
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i, raw := range datas {
				_, _, isNew, err := repo.PutChunk(raw)
				if err != nil {
					t.Errorf("goroutine %d 写块 %d: %v", g, i, err)
					return
				}
				if isNew {
					atomic.AddInt32(&newCount[i], 1)
				}
			}
			for i, raw := range datas {
				got, err := repo.GetChunk(ChunkDigest(raw))
				if err != nil || !bytes.Equal(got, raw) {
					t.Errorf("goroutine %d 读块 %d: err=%v equal=%v", g, i, err, bytes.Equal(got, raw))
					return
				}
			}
		}(g)
	}
	wg.Wait()
	for i := range newCount {
		if newCount[i] != 1 {
			t.Errorf("块 %d 被记为新写入 %d 次, want 1", i, newCount[i])
		}
	}
	st, err := repo.Stats()
	if err != nil {
		t.Fatal(err)
	}
	if st.Chunks != len(datas) || st.TempFiles != 0 {
		t.Fatalf("want %d 块 0 临时文件, got %+v", len(datas), st)
	}
	if err := repo.Sync(); err != nil {
		t.Fatal(err)
	}
}

func TestSnapshotLifecycle(t *testing.T) {
	repo := openTestRepo(t)
	list, err := repo.ListSnapshots()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 0 {
		t.Fatal("新仓库应无快照")
	}
	if s, err := repo.LatestSnapshot(); err != nil || s != nil {
		t.Fatalf("空仓库 LatestSnapshot 应为 nil,nil: %v %v", s, err)
	}

	save := func(id string, at int64, host, source string) *Snapshot {
		t.Helper()
		s := &Snapshot{Version: SnapshotVersion, ID: id, Time: at, Host: host, Source: source}
		if err := repo.SaveSnapshot(s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	save("20261208-000000-aaaa", 1, "h", "/tmp/x")
	save("20261208-000001-bbbb", 2, "h", "/tmp/x")
	save("20261208-000002-cccc", 2, "h", "/tmp/x") // 与上一个同一时刻

	got, err := repo.LatestSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != "20261208-000002-cccc" {
		t.Fatalf("最新快照应为 20261208-000002-cccc, got %s", got.ID)
	}
	list, err = repo.ListSnapshots()
	if err != nil {
		t.Fatal(err)
	}
	// 同一时刻按 ID 倒序，顺序确定
	want := []string{"20261208-000002-cccc", "20261208-000001-bbbb", "20261208-000000-aaaa"}
	for i, id := range want {
		if list[i].ID != id {
			t.Fatalf("快照列表顺序错误: 位置 %d got %s want %s", i, list[i].ID, id)
		}
	}

	for _, bad := range []string{"../evil", "..", ".", "a/b", "a\\b", "", "x.json", "x:y", "x y", strings.Repeat("a", 65)} {
		if _, err := repo.LoadSnapshot(bad); err == nil {
			t.Errorf("非法快照 ID %q 应报错", bad)
		}
	}
}

func TestSaveSnapshotValidation(t *testing.T) {
	repo := openTestRepo(t)
	raw := randBytes(1000, 41)
	d := putChunk(t, repo, raw)

	valid := func() *Snapshot {
		return &Snapshot{Version: SnapshotVersion, ID: "20261208-000000-c0de", Time: 1, Host: "h", Source: "/s",
			Files: []FileEntry{{
				Path: "docs/a.bin", Size: int64(len(raw)), Mode: 0o644, ModTime: 1,
				Chunks: []ChunkRef{{Digest: d, RawLen: len(raw), CompLen: 1200}},
			}}}
	}
	if err := repo.SaveSnapshot(valid()); err != nil {
		t.Fatalf("合法快照应保存成功: %v", err)
	}

	mutations := []struct {
		name   string
		mutate func(*Snapshot)
	}{
		{"缺少格式版本", func(s *Snapshot) { s.Version = 0 }},
		{"未来格式版本", func(s *Snapshot) { s.Version = SnapshotVersion + 1 }},
		{"ID 为空", func(s *Snapshot) { s.ID = "" }},
		{"ID 含路径分隔符", func(s *Snapshot) { s.ID = "../evil" }},
		{"ID 含反斜杠", func(s *Snapshot) { s.ID = `..\evil` }},
		{"路径为空", func(s *Snapshot) { s.Files[0].Path = "" }},
		{"路径是绝对路径", func(s *Snapshot) { s.Files[0].Path = "/etc/passwd" }},
		{"路径含上级目录", func(s *Snapshot) { s.Files[0].Path = "../outside.txt" }},
		{"路径中部含上级目录", func(s *Snapshot) { s.Files[0].Path = "docs/../../outside.txt" }},
		{"路径含空分量", func(s *Snapshot) { s.Files[0].Path = "docs//a.bin" }},
		{"路径含当前目录分量", func(s *Snapshot) { s.Files[0].Path = "./a.bin" }},
		{"路径含 NUL", func(s *Snapshot) { s.Files[0].Path = "a\x00b" }},
		{"文件大小为负", func(s *Snapshot) { s.Files[0].Size = -1 }},
		{"指纹非法", func(s *Snapshot) { s.Files[0].Chunks[0].Digest = "abc" }},
		{"指纹为大写", func(s *Snapshot) { s.Files[0].Chunks[0].Digest = strings.ToUpper(d) }},
		{"零块长度与指纹不符", func(s *Snapshot) {
			s.Files[0].Chunks[0].Digest = ZeroDigest(2000)
		}},
		{"零块长度超限", func(s *Snapshot) {
			s.Files[0].Chunks[0].Digest = "zero-1000000000"
			s.Files[0].Chunks[0].RawLen = 1000000000
			s.Files[0].Size = 1000000000
		}},
		{"块长为零", func(s *Snapshot) { s.Files[0].Chunks[0].RawLen = 0 }},
		{"块长为负", func(s *Snapshot) { s.Files[0].Chunks[0].RawLen = -1 }},
		{"块长超过文件大小", func(s *Snapshot) { s.Files[0].Chunks[0].RawLen = 2000 }},
		{"块总长小于文件大小", func(s *Snapshot) { s.Files[0].Size = 2000 }},
		{"错误记录路径越界", func(s *Snapshot) {
			s.Errors = []FileError{{Path: "../x", Err: "boom"}}
		}},
	}
	for _, m := range mutations {
		s := valid()
		m.mutate(s)
		if err := repo.SaveSnapshot(s); err == nil {
			t.Errorf("%s: 应被拒绝", m.name)
		}
	}

	// 空文件（无块）是合法的
	empty := valid()
	empty.ID = "20261208-000001-dada" // 恢复点只增不改，换个 ID 才能保存
	empty.Files = []FileEntry{{Path: "empty.txt", Size: 0, Mode: 0o644, ModTime: 1}}
	if err := repo.SaveSnapshot(empty); err != nil {
		t.Errorf("空文件记录应合法: %v", err)
	}
}

// TestSaveSnapshotRefusesOverwrite 验证恢复点只增不改：同 ID 的快照不会被覆盖。
func TestSaveSnapshotRefusesOverwrite(t *testing.T) {
	repo := openTestRepo(t)
	s := &Snapshot{Version: SnapshotVersion, ID: "20261208-000000-aaaa", Time: 1, Tag: "original"}
	if err := repo.SaveSnapshot(s); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(repo.snapshotPath(s.ID))
	if err != nil {
		t.Fatal(err)
	}

	s.Tag = "tampered"
	if err := repo.SaveSnapshot(s); !errors.Is(err, ErrSnapshotExists) {
		t.Fatalf("覆盖已有快照应返回 ErrSnapshotExists, got %v", err)
	}
	after, err := os.ReadFile(repo.snapshotPath(s.ID))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("已有快照的内容被改动了")
	}
	entries, err := os.ReadDir(repo.snapshotDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("被拒绝的保存不应残留临时文件: %d 个条目", len(entries))
	}
}

// TestLoadSnapshotRejectsTamperedFile 验证绕过 SaveSnapshot 直接写入磁盘的畸形快照
// 在加载时被拒绝。
func TestLoadSnapshotRejectsTamperedFile(t *testing.T) {
	repo := openTestRepo(t)
	badSnaps := []*Snapshot{
		{Version: SnapshotVersion, ID: "20261208-000000-aaaa", Time: 1,
			Files: []FileEntry{{Path: "../outside.txt", Size: 10, Chunks: []ChunkRef{{Digest: ZeroDigest(10), RawLen: 10}}}}},
		{Version: SnapshotVersion, ID: "20261208-000000-bbbb", Time: 1,
			Files: []FileEntry{{Path: "a.txt", Size: 10, Chunks: []ChunkRef{{Digest: "abc", RawLen: 10}}}}},
		{Version: SnapshotVersion, ID: "20261208-000000-cccc", Time: 1,
			Files: []FileEntry{{Path: "a.txt", Size: 5, Chunks: []ChunkRef{{Digest: ZeroDigest(999999999999), RawLen: 10}}}}},
	}
	for _, s := range badSnaps {
		b, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(repo.snapshotPath(s.ID), b, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := repo.LoadSnapshot(s.ID); err == nil {
			t.Errorf("被篡改的快照 %s 应在加载时被拒绝", s.ID)
		}
	}
	// 空文件与损坏的 JSON
	if err := os.WriteFile(repo.snapshotPath("20261208-000000-dddd"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(repo.snapshotPath("20261208-000000-eeee"), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if list, err := repo.ListSnapshots(); err != nil || len(list) != 0 {
		t.Fatalf("无法解析的快照不应出现在列表中: %v %v", list, err)
	}
	if _, err := repo.LatestSnapshot(); err == nil {
		t.Fatal("仅有损坏快照的仓库不应返回有效快照")
	}
}

func TestLatestSnapshotFor(t *testing.T) {
	repo := openTestRepo(t)
	save := func(sec, host, source string) {
		t.Helper()
		s := &Snapshot{Version: SnapshotVersion, ID: "20261208-0000" + sec + "-aaaa", Host: host, Source: source}
		if err := repo.SaveSnapshot(s); err != nil {
			t.Fatal(err)
		}
	}
	save("00", "h1", "/src/a")
	save("01", "h1", "/src/b")
	save("02", "h2", "/src/a")
	save("03", "h1", "/src/a")

	cases := []struct{ host, source, wantID string }{
		{"h1", "/src/a", "20261208-000003-aaaa"},
		{"h1", "/src/b", "20261208-000001-aaaa"},
		{"h2", "/src/a", "20261208-000002-aaaa"},
		{"h1", "/src/c", ""},
		{"h9", "/src/a", ""},
	}
	for _, c := range cases {
		s, err := repo.LatestSnapshotFor(c.host, c.source)
		if err != nil {
			t.Fatal(err)
		}
		if c.wantID == "" {
			if s != nil {
				t.Errorf("(%s,%s) 应无快照, got %s", c.host, c.source, s.ID)
			}
			continue
		}
		if s == nil || s.ID != c.wantID {
			t.Errorf("(%s,%s) want %s, got %+v", c.host, c.source, c.wantID, s)
		}
	}
}

func TestVerifySnapshotReportsMissing(t *testing.T) {
	repo := openTestRepo(t)
	a := putChunk(t, repo, randBytes(700<<10, 51))
	b := putChunk(t, repo, randBytes(700<<10, 52))
	s := &Snapshot{Version: SnapshotVersion, ID: "20261208-000000-aaaa", Time: 1, Files: []FileEntry{
		{Path: "a", Size: 2 * 700 << 10, Chunks: []ChunkRef{{Digest: a, RawLen: 700 << 10}, {Digest: b, RawLen: 700 << 10}}},
		{Path: "b", Size: 700 << 10, Chunks: []ChunkRef{{Digest: a, RawLen: 700 << 10}}},
		{Path: "z", Size: 4096, Chunks: []ChunkRef{{Digest: ZeroDigest(4096), RawLen: 4096}}},
	}}
	if err := repo.SaveSnapshot(s); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(repo.chunkPath(b)); err != nil {
		t.Fatal(err)
	}
	res, err := repo.VerifySnapshot(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if res.Checked != 2 || res.Missing != 1 || res.Corrupt != 0 || res.OK() {
		t.Fatalf("want 2 检查 1 缺失 0 损坏, got %+v", res)
	}
	if _, err := repo.VerifySnapshot("20261208-999999-zzzz"); err == nil {
		t.Fatal("不存在的快照应报错")
	}
}

func TestStatsIgnoresTempFiles(t *testing.T) {
	repo := openTestRepo(t)
	putChunk(t, repo, randBytes(700<<10, 61))
	dir := filepath.Join(repo.Root(), "data", "ff", "ff")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".tmp-123456"), []byte("写入中断的残留"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := repo.Stats()
	if err != nil {
		t.Fatal(err)
	}
	if st.Chunks != 1 || st.TempFiles != 1 || st.TempBytes != int64(len("写入中断的残留")) {
		t.Fatalf("临时文件应与块分开统计, got %+v", st)
	}
	res, err := repo.VerifyAll()
	if err != nil {
		t.Fatal(err)
	}
	if res.Checked != 1 || !res.OK() {
		t.Fatalf("临时文件不应参与校验, got %+v", res)
	}
}

func TestRepoOpenChecksLayout(t *testing.T) {
	root := t.TempDir()
	if _, err := Open(root); !errors.Is(err, ErrRepoNotInit) {
		t.Fatalf("未初始化的目录应报 ErrRepoNotInit, got %v", err)
	}
	repo, err := Init(root)
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(repo.Root()) {
		t.Fatalf("仓库根目录应为绝对路径: %s", repo.Root())
	}
	if _, err := Init(root); err == nil {
		t.Fatal("重复初始化应报错")
	}
	if _, err := Open(root); err != nil {
		t.Fatalf("初始化后应能打开: %v", err)
	}

	// 存储未挂载（data/ 缺失）时必须拒绝打开，否则会在空目录里悄悄写出新仓库
	if err := os.RemoveAll(filepath.Join(root, "data")); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(root); !errors.Is(err, ErrRepoNotInit) {
		t.Fatalf("data/ 缺失应报 ErrRepoNotInit, got %v", err)
	}

	// 版本不兼容
	other := t.TempDir()
	repo2, err := Init(other)
	if err != nil {
		t.Fatal(err)
	}
	cfg := repo2.cfg
	cfg.Version = repoVersion + 1
	b, _ := json.Marshal(cfg)
	if err := os.WriteFile(filepath.Join(other, "config.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(other); err == nil {
		t.Fatal("不兼容的仓库版本应报错")
	}
}
