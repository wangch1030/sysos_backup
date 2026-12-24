package image

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"math/rand"
	"os"
	"path/filepath"
	"testing"

	"sysos_backup/storage"
)

// ---- 合成磁盘构造（测试专用）----

const (
	testSector   = 512
	testDiskLBAs = 65536 // 32MiB
)

// 合成盘的分区与数据布局（4MiB 块边界对齐，便于断言零块/去重行为）。
const (
	testP1Start = 1 << 20  // 1MiB
	testP1End   = 9 << 20  // 9MiB（8MiB：块0 非零，块1 [5,9MiB) 全零）
	testP2Start = 10 << 20 // 10MiB
	testP2End   = 18 << 20 // 18MiB（8MiB：块0 [10,14MiB) 全零，块1 含 1MiB 随机）
)

// gptHeader 按 GPT 规范填充 92 字节头部并计算 CRC。
func gptHeader(diskLBAs uint64, firstUsable, lastUsable uint64, entries []byte, currentLBA, backupLBA uint64, diskGUID [16]byte) []byte {
	h := make([]byte, 92)
	copy(h[0:8], gptSignature[:])
	binary.LittleEndian.PutUint32(h[8:12], 0x00010000) // revision 1.0
	binary.LittleEndian.PutUint32(h[12:16], 92)
	binary.LittleEndian.PutUint64(h[24:32], currentLBA)
	binary.LittleEndian.PutUint64(h[32:40], backupLBA)
	binary.LittleEndian.PutUint64(h[40:48], firstUsable)
	binary.LittleEndian.PutUint64(h[48:56], lastUsable)
	copy(h[56:72], diskGUID[:])
	binary.LittleEndian.PutUint64(h[72:80], 2) // entries at LBA2
	binary.LittleEndian.PutUint32(h[80:84], 128)
	binary.LittleEndian.PutUint32(h[84:88], 128)
	binary.LittleEndian.PutUint32(h[88:92], crc32.ChecksumIEEE(entries))
	binary.LittleEndian.PutUint32(h[16:20], crc32.ChecksumIEEE(h))
	return h
}

// makeGPTDisk 构造一块 32MiB 的合成 GPT 磁盘文件：
// p1 = [1MiB, 9MiB)：块0 [1MiB,5MiB) 含随机+零+随机（非零），块1 [5MiB,9MiB) 全零
// p2 = [10MiB, 18MiB)：块0 [10MiB,14MiB) 全零，块1 [14MiB,18MiB) 含 1MiB 随机（非零）
// 其余（含结构间空隙、分区间空隙、盘尾）全零。
func makeGPTDisk(t *testing.T, path string) []byte {
	t.Helper()
	disk := make([]byte, testDiskLBAs*testSector)
	r := rand.New(rand.NewSource(2026))
	for _, seg := range [][2]int64{{1 << 20, 2 << 20}, {4 << 20, 5 << 20}, {14 << 20, 15 << 20}} {
		if _, err := r.Read(disk[seg[0]:seg[1]]); err != nil {
			t.Fatal(err)
		}
	}

	// 分区表（LBA2 起，128×128B）
	entries := make([]byte, 128*128)
	partGUID := [16]byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x00}
	// p1：type = Linux 文件系统
	copy(entries[0:16], []byte{0xaf, 0x3d, 0xc6, 0x0f, 0x83, 0x48, 0x72, 0x47, 0x8e, 0x79, 0x3d, 0x69, 0xd8, 0x47, 0x7d, 0xe4})
	copy(entries[16:32], partGUID[:])
	binary.LittleEndian.PutUint64(entries[32:40], testP1Start/512)
	binary.LittleEndian.PutUint64(entries[40:48], testP1End/512-1)
	copy(entries[56:128], []byte{116, 0, 101, 0, 115, 0, 116, 0, 49, 0}) // "test1" UTF-16LE
	// p2：type = Microsoft 基本数据
	copy(entries[128:144], []byte{0xa2, 0xa0, 0xd0, 0xeb, 0xe5, 0xb9, 0x33, 0x44, 0x87, 0xc0, 0x68, 0xb6, 0xb7, 0x26, 0x99, 0xc7})
	copy(entries[144:160], partGUID[:])
	binary.LittleEndian.PutUint64(entries[160:168], testP2Start/512)
	binary.LittleEndian.PutUint64(entries[168:176], testP2End/512-1)

	// 保护性 MBR（LBA0）
	disk[510], disk[511] = 0x55, 0xAA
	disk[446+4] = 0xEE // GPT 保护分区类型
	binary.LittleEndian.PutUint32(disk[446+8:446+12], 1)
	binary.LittleEndian.PutUint32(disk[446+12:446+16], 0xFFFFFFFF)

	// 主 GPT：头在 LBA1，表在 LBA2
	firstUsable := uint64(34)
	lastUsable := uint64(testDiskLBAs) - 34 - 1
	var guid [16]byte
	if _, err := r.Read(guid[:]); err != nil {
		t.Fatal(err)
	}
	copy(disk[512:512+92], gptHeader(uint64(testDiskLBAs), firstUsable, lastUsable, entries, 1, uint64(testDiskLBAs)-1, guid))
	copy(disk[2*512:], entries)

	// 备份 GPT：表在 lastUsable+1，头在最后一个 LBA
	backupEntriesLBA := lastUsable + 1
	copy(disk[int64(backupEntriesLBA)*512:], entries)
	bh := gptHeader(uint64(testDiskLBAs), firstUsable, lastUsable, entries, uint64(testDiskLBAs)-1, 1, guid)
	copy(disk[(testDiskLBAs-1)*512:], bh)

	if err := os.WriteFile(path, disk, 0o644); err != nil {
		t.Fatal(err)
	}
	return disk
}

// dataRegions 返回合成盘上"应当被采集回放"的数据区列表。
func dataRegions() [][2]int64 {
	return [][2]int64{{testP1Start, testP1End}, {testP2Start, testP2End}}
}

// TestImageBackupRestoreGPT 是块级镜像的全链路回归：
// 分区感知采集（跳空隙 + 零块检测）→ 恢复 → 与"期望的目标盘"逐字节一致。
func TestImageBackupRestoreGPT(t *testing.T) {
	repo, err := storage.Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "disk.img")
	disk := makeGPTDisk(t, src)

	meta, err := Backup(repo, src, "首次", Options{})
	if err != nil {
		t.Fatal(err)
	}
	if meta.Layout.Style != "gpt" || len(meta.Layout.Partitions) != 2 {
		t.Fatalf("布局解析不对: %+v", meta.Layout)
	}
	// 跳空：结构间空隙 + 分区间空隙（9→10MiB）+ 盘尾（18MiB 后）
	if meta.Stats.SkippedGapBytes < 12<<20 {
		t.Fatalf("空隙未跳过: skipped=%d", meta.Stats.SkippedGapBytes)
	}
	// 实际读取 = 头 + 两个分区（各 8MiB）+ 尾
	head, tail := meta.Head, meta.Tail
	wantRead := head.Length + tail.Length + int64(16<<20)
	if meta.Stats.BytesRead != wantRead {
		t.Fatalf("读取量: got %d want %d", meta.Stats.BytesRead, wantRead)
	}
	// 零块检测：p1 块1 [5,9MiB) + p2 块0 [10,14MiB)，各 4MiB
	if meta.Stats.ZeroBytes < 8<<20 {
		t.Fatalf("零块检测未生效: %d", meta.Stats.ZeroBytes)
	}
	if meta.Stats.ChunksNew == 0 {
		t.Fatal("应有新块")
	}
	t.Logf("32MiB 磁盘：读取 %d KiB，跳空 %d KiB，零块 %d KiB，落盘 %d KiB",
		meta.Stats.BytesRead>>10, meta.Stats.SkippedGapBytes>>10, meta.Stats.ZeroBytes>>10, meta.Stats.BytesStored>>10)

	// 恢复：期望目标 = 全零底 + 回放头/尾/分区数据
	dst := filepath.Join(t.TempDir(), "restored.img")
	written, err := Restore(repo, meta.ID, dst, RestoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(got)) != int64(len(disk)) {
		t.Fatalf("目标大小不对: %d", len(got))
	}
	expect := make([]byte, len(disk)) // 全零底
	copy(expect[head.Offset:head.Offset+head.Length], disk[head.Offset:head.Offset+head.Length])
	copy(expect[tail.Offset:tail.Offset+tail.Length], disk[tail.Offset:tail.Offset+tail.Length])
	copy(expect[testP1Start:testP1End], disk[testP1Start:testP1End])
	copy(expect[testP2Start:testP2End], disk[testP2Start:testP2End])
	if !bytes.Equal(got, expect) {
		for i := range got {
			if got[i] != expect[i] {
				t.Fatalf("恢复不一致 @%d (0x%x)", i, i)
			}
		}
	}
	if written < int64(3<<20) {
		t.Fatalf("写入量异常: %d", written)
	}

	// 校验所有引用块
	if res, err := repo.VerifyAll(); err != nil || !res.OK() {
		t.Fatalf("verify: %v %+v", err, res)
	}
	// 列表
	if list, err := repo.ListImages(); err != nil || len(list) != 1 || list[0].ID != meta.ID {
		t.Fatalf("ListImages: %v %+v", err, list)
	}
}

// TestImageIncrementalDedup 验证镜像增量：分区里改 1 个字节 → 只有其所在块重新上传。
func TestImageIncrementalDedup(t *testing.T) {
	repo, err := storage.Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "disk.img")
	disk := makeGPTDisk(t, src)

	first, err := Backup(repo, src, "", Options{})
	if err != nil {
		t.Fatal(err)
	}
	// 修改 p1 随机区内的 1 个字节（位于 p1 第 0 个 4MiB 块内）
	disk[testP1Start+123] ^= 0xFF
	if err := os.WriteFile(src, disk, 0o644); err != nil {
		t.Fatal(err)
	}
	second, err := Backup(repo, src, "增量", Options{})
	if err != nil {
		t.Fatal(err)
	}
	if second.Stats.ChunksNew != 1 || second.Stats.ChunksReused == 0 {
		t.Fatalf("增量块统计不对: %+v", second.Stats)
	}
	if second.Stats.BytesUploaded != int64(4<<20) {
		t.Fatalf("增量上传应恰为 1 块 4MiB: %d", second.Stats.BytesUploaded)
	}
	t.Logf("增量：新块 %d，复用 %d，上传 %d KiB", second.Stats.ChunksNew, second.Stats.ChunksReused, second.Stats.BytesUploaded>>10)

	// 恢复增量镜像，逐字节一致（含修改）
	dst := filepath.Join(t.TempDir(), "restored.img")
	if _, err := Restore(repo, second.ID, dst, RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []struct{ off, n int64 }{
		{first.Head.Offset, first.Head.Length}, {first.Tail.Offset, first.Tail.Length},
		{testP1Start, testP1End - testP1Start}, {testP2Start, testP2End - testP2Start},
	} {
		if !bytes.Equal(got[r.off:r.off+r.n], disk[r.off:r.off+r.n]) {
			t.Fatalf("区域 [%d,+%d) 恢复不一致", r.off, r.n)
		}
	}
}

// TestImageEncryptedRepo 验证加密仓库上的镜像备份/恢复。
func TestImageEncryptedRepo(t *testing.T) {
	repo, err := storage.InitEncrypted(t.TempDir(), "镜像加密测试口令-2026")
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "disk.img")
	disk := makeGPTDisk(t, src)
	meta, err := Backup(repo, src, "", Options{})
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "restored.img")
	if _, err := Restore(repo, meta.ID, dst, RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	for _, seg := range append(dataRegions(),
		[2]int64{meta.Head.Offset, meta.Head.Offset + meta.Head.Length},
		[2]int64{meta.Tail.Offset, meta.Tail.Offset + meta.Tail.Length}) {
		if !bytes.Equal(got[seg[0]:seg[1]], disk[seg[0]:seg[1]]) {
			t.Fatalf("加密恢复区域 [%d,%d) 不一致", seg[0], seg[1])
		}
	}
}

// TestImageFallbacks 验证退化路径：GPT 头损坏 / 无分区表
// 两种情况都退化为全盘扫描（零块检测跳空），恢复仍逐字节一致。
func TestImageFallbacks(t *testing.T) {
	mkRepo := func() *storage.Repo {
		r, err := storage.Init(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return r
	}

	t.Run("GPT头部CRC损坏退化为全盘扫描", func(t *testing.T) {
		repo := mkRepo()
		src := filepath.Join(t.TempDir(), "disk.img")
		disk := makeGPTDisk(t, src)
		disk[512+16] ^= 0xFF // 破坏 GPT 头 CRC
		if err := os.WriteFile(src, disk, 0o644); err != nil {
			t.Fatal(err)
		}
		meta, err := Backup(repo, src, "", Options{})
		if err != nil {
			t.Fatal(err)
		}
		if !meta.Layout.FullDiskScan {
			t.Fatalf("应退化为全盘扫描: %+v", meta.Layout)
		}
		if meta.Stats.SkippedGapBytes != 0 {
			t.Fatalf("全盘扫描不应有空隙统计: %d", meta.Stats.SkippedGapBytes)
		}
		dst := filepath.Join(t.TempDir(), "restored.img")
		if _, err := Restore(repo, meta.ID, dst, RestoreOptions{}); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(dst)
		if err != nil {
			t.Fatal(err)
		}
		// 全盘扫描存了所有非零块；恢复后应与原盘一致（原盘零区域天然为零）
		if !bytes.Equal(got, disk) {
			for i := range got {
				if got[i] != disk[i] {
					t.Fatalf("全盘恢复不一致 @%d", i)
				}
			}
		}
	})

	t.Run("无分区表退化为全盘扫描", func(t *testing.T) {
		repo := mkRepo()
		src := filepath.Join(t.TempDir(), "disk.img")
		disk := make([]byte, 4<<20)
		r := rand.New(rand.NewSource(7))
		if _, err := r.Read(disk[512<<10 : 1<<20]); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(src, disk, 0o644); err != nil {
			t.Fatal(err)
		}
		meta, err := Backup(repo, src, "", Options{})
		if err != nil {
			t.Fatal(err)
		}
		if meta.Layout.Style != "none" || !meta.Layout.FullDiskScan {
			t.Fatalf("布局应为 none+全盘扫描: %+v", meta.Layout)
		}
		dst := filepath.Join(t.TempDir(), "restored.img")
		if _, err := Restore(repo, meta.ID, dst, RestoreOptions{}); err != nil {
			t.Fatal(err)
		}
		got, _ := os.ReadFile(dst)
		if !bytes.Equal(got, disk) {
			t.Fatal("无表盘恢复不一致")
		}
	})
}

// TestImageZeroFill 验证 ZeroFill：分区内未存储的区域（快照里的零块）被显式写零，
// 不开启时 thin 恢复保留目标现状。
func TestImageZeroFill(t *testing.T) {
	repo, err := storage.Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "disk.img")
	disk := makeGPTDisk(t, src) // p1 块1 [5MiB,9MiB) 全零 → 不存储
	meta, err := Backup(repo, src, "", Options{})
	if err != nil {
		t.Fatal(err)
	}

	dirty := make([]byte, testDiskLBAs*testSector)
	r := rand.New(rand.NewSource(9))
	if _, err := r.Read(dirty); err != nil {
		t.Fatal(err)
	}

	// thin：目标预埋脏数据，未存储区域保持脏
	dst := filepath.Join(t.TempDir(), "thin.img")
	if err := os.WriteFile(dst, dirty, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(repo, meta.ID, dst, RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(dst)
	if !bytes.Equal(got[5<<20:7<<20], dirty[5<<20:7<<20]) {
		t.Fatal("thin 恢复不应改写未存储区域")
	}
	if !bytes.Equal(got[testP1Start:testP1Start+1<<20], disk[testP1Start:testP1Start+1<<20]) {
		t.Fatal("thin 恢复的已存储区域不一致")
	}

	// ZeroFill：目标预埋脏数据，分区内未存储区域被清零
	dst2 := filepath.Join(t.TempDir(), "zerofill.img")
	if err := os.WriteFile(dst2, dirty, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(repo, meta.ID, dst2, RestoreOptions{ZeroFill: true}); err != nil {
		t.Fatal(err)
	}
	got2, _ := os.ReadFile(dst2)
	if !bytes.Equal(got2[5<<20:9<<20], make([]byte, 4<<20)) {
		t.Fatal("ZeroFill 未清零分区内未存储区域")
	}
	if !bytes.Equal(got2[1<<20:5<<20], disk[1<<20:5<<20]) {
		t.Fatal("ZeroFill 破坏了已存储区域")
	}
}

// TestLoadImageRejectsTampered 验证绕过保存直接写盘的畸形镜像元数据在加载时被拒绝。
func TestLoadImageRejectsTampered(t *testing.T) {
	repo, err := storage.Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "disk.img")
	makeGPTDisk(t, src)
	meta, err := Backup(repo, src, "", Options{})
	if err != nil {
		t.Fatal(err)
	}
	goodRef := meta.Extents[0].Chunks[0]

	tampered := []*storage.ImageMeta{
		{Version: storage.ImageVersion, ID: "20261217-000000-taaa", DiskSize: meta.DiskSize, SectorSize: 512,
			Extents: []storage.ImageExtent{{Offset: -1, Chunks: []storage.ChunkRef{{Digest: goodRef.Digest, RawLen: 4096}}}}},
		{Version: storage.ImageVersion, ID: "20261217-000000-tbbb", DiskSize: meta.DiskSize, SectorSize: 512,
			Extents: []storage.ImageExtent{{Offset: 0, Chunks: []storage.ChunkRef{{Digest: storage.ZeroDigest(4096), RawLen: 4096}}}}},
		{Version: storage.ImageVersion, ID: "20261217-000000-tccc", DiskSize: meta.DiskSize, SectorSize: 3, // 非法扇区
			Extents: meta.Extents},
		{Version: storage.ImageVersion, ID: "20261217-000000-tddd", DiskSize: 100, SectorSize: 512, // 区域越界
			Extents: meta.Extents},
		{Version: storage.ImageVersion, ID: "20261217-000000-teee", DiskSize: meta.DiskSize, SectorSize: 512, // 指纹非法
			Extents: []storage.ImageExtent{{Offset: 0, Chunks: []storage.ChunkRef{{Digest: "abc", RawLen: 4096}}}}},
	}
	for i, m := range tampered {
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(repo.Root(), "images", m.ID+".json")
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := repo.LoadImage(m.ID); err == nil {
			t.Fatalf("被篡改的镜像元数据 %d 应在加载时被拒绝", i)
		}
	}
	// 原镜像不受影响，仍可加载
	if _, err := repo.LoadImage(meta.ID); err != nil {
		t.Fatalf("合法镜像应能加载: %v", err)
	}
}

// TestParseGPTUnit 布局解析的单元检查：签名/扇区推断/分区枚举/区域函数。
func TestParseGPTUnit(t *testing.T) {
	src := filepath.Join(t.TempDir(), "disk.img")
	makeGPTDisk(t, src)
	f, size, err := OpenSource(src)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	l, err := ParseLayout(&sizeReaderAt{f: f, size: size})
	if err != nil {
		t.Fatal(err)
	}
	if l.Style != "gpt" || l.SectorSize != 512 {
		t.Fatalf("样式/扇区: %+v", l)
	}
	if len(l.Partitions) != 2 || l.Partitions[0].StartLBA != testP1Start/512 || l.Partitions[1].StartLBA != testP2Start/512 {
		t.Fatalf("分区枚举不对: %+v", l.Partitions)
	}
	if l.Partitions[0].Name != "test1" || l.Partitions[0].Type == "" {
		t.Fatalf("分区名/类型: %+v", l.Partitions[0])
	}
	if l.DiskGUID == "" || l.FirstUsableLBA != 34 {
		t.Fatalf("GUID/可用区: %+v", l)
	}
	if l.FullDiskScan {
		t.Fatal("合法 GPT 不应退化全盘扫描")
	}
	if got := l.HeadRange(); got.Offset != 0 || got.Length != 34*512 {
		t.Fatalf("头部区: %+v", got)
	}
	diskSize := int64(testDiskLBAs) * 512
	if tail := l.TailRange(diskSize); tail.Length != 34*512 {
		t.Fatalf("尾都区: %+v", tail)
	}
	if regions := l.DataRegions(diskSize); len(regions) != 2 {
		t.Fatalf("数据区: %+v", regions)
	}
}
