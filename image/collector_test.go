package image

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"testing"

	"sysos_backup/storage"
)

// ---- 合成 ext4 文件系统构造（测试专用）----

// ext4Spec 描述一块手工构造的 ext4（语法合法的子集，覆盖解析所需字段）。
type ext4Spec struct {
	BlockSize      int64
	BlocksCount    uint64
	BlocksPerGroup uint64
	BitmapBlocks   []uint64 // 各组位图所在块（顺序即组号）
	// Allocated 是已分配块号集合（其余块视为空闲，会被采集器跳过）
	Allocated map[uint64]bool
	// desc64 为 true 时使用 64 字节组描述符（64bit 特性）
	desc64 bool
}

// buildExt4 在 buf 的 base 偏移处构造 ext4 超级块/GDT/位图：
// 先逐块填内容（已分配=随机数据，空闲=非零垃圾），最后写结构区
// （超级块/GDT/位图位于已分配块内，最后写入以保证盘上内容自洽）。
// 返回"已分配块号 → 盘上最终内容"的快照供比对。
func buildExt4(buf []byte, base int64, spec ext4Spec, r *rand.Rand) map[uint64][]byte {
	for b := uint64(0); b < spec.BlocksCount; b++ {
		seg := buf[base+int64(b)*spec.BlockSize : base+(int64(b)+1)*spec.BlockSize]
		if spec.Allocated[b] {
			if _, err := r.Read(seg); err != nil {
				panic(err)
			}
		} else {
			for i := range seg {
				seg[i] = 0xA5
			}
		}
	}

	sb := make([]byte, 1024)
	binary.LittleEndian.PutUint16(sb[56:58], ext4Magic)
	binary.LittleEndian.PutUint32(sb[4:8], uint32(spec.BlocksCount))
	binary.LittleEndian.PutUint32(sb[20:24], 0) // first_data_block
	binary.LittleEndian.PutUint32(sb[24:28], 2) // log_block_size → 4KiB
	binary.LittleEndian.PutUint32(sb[32:36], uint32(spec.BlocksPerGroup))
	if spec.desc64 {
		binary.LittleEndian.PutUint32(sb[100:104], 0x80)  // incompat: 64bit
		binary.LittleEndian.PutUint16(sb[0xFE:0x100], 64) // s_desc_size
	}
	copy(sb[112:128], []byte("ext4-test-uuid-123"))
	copy(buf[base+ext4SuperOffset:], sb)

	groups := (spec.BlocksCount + spec.BlocksPerGroup - 1) / spec.BlocksPerGroup
	descSize := ext4LegacyDescSize
	if spec.desc64 {
		descSize = ext4Compat64DescSize
	}
	gdt := make([]byte, int(groups)*descSize)
	for g := uint64(0); g < groups; g++ {
		d := gdt[int(g)*descSize:]
		bm := spec.BitmapBlocks[g]
		binary.LittleEndian.PutUint32(d[0:4], uint32(bm))
		if spec.desc64 {
			binary.LittleEndian.PutUint32(d[48:52], uint32(bm>>32))
		}
	}
	copy(buf[base+4096:], gdt)

	for g := uint64(0); g < groups; g++ {
		bm := make([]byte, spec.BlockSize)
		first := g * spec.BlocksPerGroup
		for b := first; b < first+spec.BlocksPerGroup && b < spec.BlocksCount; b++ {
			if spec.Allocated[b] {
				bit := b - first
				bm[bit/8] |= 1 << (bit % 8)
			}
		}
		copy(buf[base+int64(spec.BitmapBlocks[g])*spec.BlockSize:], bm)
	}

	data := map[uint64][]byte{}
	for b := range spec.Allocated {
		data[b] = append([]byte(nil), buf[base+int64(b)*spec.BlockSize:base+(int64(b)+1)*spec.BlockSize]...)
	}
	return data
}

// TestExt4UsedRanges 用合成 ext4 验证位图→范围的折算。
func TestExt4UsedRanges(t *testing.T) {
	r := rand.New(rand.NewSource(11))
	spec := ext4Spec{
		BlockSize:      4096,
		BlocksCount:    100,
		BlocksPerGroup: 32,
		BitmapBlocks:   []uint64{5, 6, 7, 8},
		Allocated: map[uint64]bool{
			0: true, 1: true, 2: true, // 元数据
			5: true, 6: true, 7: true, 8: true, // 位图块自身
			10: true, 11: true, 12: true, 13: true, 14: true, 15: true, // 文件数据
			33: true, 40: true, 41: true,
			96: true, // 末组部分块
		},
	}
	buf := make([]byte, 100*4096)
	buildExt4(buf, 0, spec, r)
	src := &memSource{buf: buf}

	sb, err := readExt4Super(src, 0)
	if err != nil {
		t.Fatal(err)
	}
	if sb.BlockSize != 4096 || sb.GroupCount != 4 || sb.BlocksCount != 100 {
		t.Fatalf("超级块解析不对: %+v", sb)
	}

	region := storage.ByteRange{Offset: 0, Length: int64(len(buf))}
	ranges, err := ext4UsedRanges(sb, region, src)
	if err != nil {
		t.Fatal(err)
	}
	want := []storage.ByteRange{
		{Offset: 0, Length: 3 * 4096},
		{Offset: 5 * 4096, Length: 4 * 4096},  // 位图块 5-8
		{Offset: 10 * 4096, Length: 6 * 4096}, // 数据块 10-15
		{Offset: 33 * 4096, Length: 4096},
		{Offset: 40 * 4096, Length: 2 * 4096}, // 40-41
		{Offset: 96 * 4096, Length: 4096},
	}
	if len(ranges) != len(want) {
		t.Fatalf("范围数: got %d want %d\n%+v", len(ranges), len(want), ranges)
	}
	for i := range want {
		if ranges[i] != want[i] {
			t.Fatalf("范围 %d: got %+v want %+v", i, ranges[i], want[i])
		}
	}
	// 已用合计
	if got := rangesBytes(ranges); got != int64(len(spec.Allocated))*4096 {
		t.Fatalf("已用合计: got %d want %d", got, len(spec.Allocated)*4096)
	}

	// 整盘视角（分区起点非 0）：base 偏移必须正确
	base := int64(1 << 20)
	buf2 := make([]byte, base+int64(len(buf)))
	copy(buf2[base:], buf)
	ranges2, err := ext4UsedRanges(sb, storage.ByteRange{Offset: base, Length: int64(len(buf))}, &memSource{buf: buf2})
	if err != nil {
		t.Fatal(err)
	}
	for i := range want {
		if ranges2[i].Offset != base+want[i].Offset || ranges2[i].Length != want[i].Length {
			t.Fatalf("整盘视角范围 %d: got %+v want 基点 %d", i, ranges2[i], base)
		}
	}
}

// TestExt4CollectorRejects 覆盖非 ext4 / bigalloc 的处理。
func TestExt4CollectorRejects(t *testing.T) {
	c := &ext4Collector{}
	region := storage.ByteRange{Offset: 0, Length: 1 << 20}

	// 非 ext4 → ErrCollectorNotSupported
	junk := &memSource{buf: make([]byte, 1<<20)}
	if _, err := c.UsedRanges(region, junk); !errors.Is(err, ErrCollectorNotSupported) {
		t.Fatalf("非 ext4 应返回 ErrCollectorNotSupported, got %v", err)
	}

	// bigalloc → 普通错误（整区兜底）
	buf := make([]byte, 1<<20)
	sb := make([]byte, 1024)
	binary.LittleEndian.PutUint16(sb[56:58], ext4Magic)
	sb[100] |= 0x02 // bigalloc
	copy(buf[ext4SuperOffset:], sb)
	if _, err := c.UsedRanges(region, &memSource{buf: buf}); err == nil || errors.Is(err, ErrCollectorNotSupported) {
		t.Fatalf("bigalloc 应返回普通错误（整区兜底）, got %v", err)
	}
}

// memSource 是测试用的内存 SizeReaderAt。
type memSource struct{ buf []byte }

func (m *memSource) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || off > int64(len(m.buf)) {
		return 0, errors.New("out of range")
	}
	n := copy(p, m.buf[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}
func (m *memSource) Size() int64    { return int64(len(m.buf)) }
func (m *memSource) File() *os.File { return nil }

// ---- NTFS 纯逻辑测试 ----

func TestDecodeRunlist(t *testing.T) {
	// 单段：len=5 @ LCN 100
	runs, err := decodeRunlist([]byte{0x11, 0x05, 0x64})
	if err != nil || len(runs) != 1 || runs[0].StartLCN != 100 || runs[0].Length != 5 {
		t.Fatalf("单段: %v %+v", err, runs)
	}
	// 两段 + 相对偏移：100 → 102
	runs, err = decodeRunlist([]byte{0x11, 0x03, 0x64, 0x11, 0x02, 0x02})
	if err != nil || len(runs) != 2 || runs[1].StartLCN != 102 || runs[1].Length != 2 {
		t.Fatalf("两段: %v %+v", err, runs)
	}
	// 稀疏洞（负偏移，16 位补码 0xFA00 = -1536）：头 0x12 = 长度 2 字节 + 偏移 2 字节
	// 偏移 LE 编码 {0x00, 0xFA}，末尾 0x00 是规范的 runlist 终止符
	runs, err = decodeRunlist([]byte{0x11, 0x03, 0x64, 0x12, 0x10, 0x00, 0xFA, 0x00})
	if err != nil || len(runs) != 2 || runs[1].StartLCN != 100-1536 || runs[1].Length != 16 {
		t.Fatalf("稀疏洞: %v %+v", err, runs)
	}
	if got := runClusters(runs); got != 3 { // 负 LCN（稀疏）不计入物理簇
		t.Fatalf("物理簇合计: %d", got)
	}
	// 截断 → 报错
	if _, err := decodeRunlist([]byte{0x21, 0x03, 0x64}); err == nil {
		t.Fatal("截断的 runlist 应报错")
	}
}

func TestApplyMFTFixup(t *testing.T) {
	record := make([]byte, 1024)
	for i := range record {
		record[i] = byte(i % 251)
	}
	usaOffset := uint16(40)
	usaCount := uint16(3) // USN + 2 个扇区（1024B 记录 / 512B 扇区）
	usn := []byte{0xAB, 0xCD}
	sect1 := []byte{0x11, 0x22}
	sect2 := []byte{0x33, 0x44}
	// USA 内容：USN + 两份真实值
	copy(record[usaOffset:], usn)
	copy(record[usaOffset+2:], sect1)
	copy(record[usaOffset+4:], sect2)
	// 扇区末尾埋 USN
	copy(record[510:512], usn)
	copy(record[1022:1024], usn)

	if err := applyMFTFixup(record, usaOffset, usaCount, 512); err != nil {
		t.Fatal(err)
	}
	if !bytesEqual(record[510:512], sect1) || !bytesEqual(record[1022:1024], sect2) {
		t.Fatal("fixup 未还原真实值")
	}

	// USN 不匹配 → 报错
	bad := append([]byte(nil), record...)
	copy(bad[510:512], []byte{0x00, 0x00})
	if err := applyMFTFixup(bad, usaOffset, usaCount, 512); err == nil {
		t.Fatal("USN 不匹配应报错")
	}
}

func TestBitmapRanges(t *testing.T) {
	// 位 0,1,4,5 → 字节 [0,2) 与 [4,6) 个簇
	bm := []byte{0x33}
	ranges := bitmapRanges(bm, 1000, 8, 1000+80)
	want := []storage.ByteRange{{Offset: 1000, Length: 16}, {Offset: 1032, Length: 16}}
	if len(ranges) != 2 || ranges[0] != want[0] || ranges[1] != want[1] {
		t.Fatalf("折算不对: %+v", ranges)
	}
	// 相邻已分配段应合并
	ranges = bitmapRanges([]byte{0x0F}, 0, 8, 64)
	if len(ranges) != 1 || ranges[0].Length != 32 {
		t.Fatalf("相邻段未合并: %+v", ranges)
	}
	// 越界裁剪
	ranges = bitmapRanges([]byte{0xFF}, 1000, 8, 1010)
	if len(ranges) != 1 || ranges[0].Offset != 1000 || ranges[0].Length != 10 {
		t.Fatalf("越界裁剪不对: %+v", ranges)
	}
}

// TestImageWithExt4Collector 是"位图跳空"的全链路回归：
// 分区里是合成 ext4，空闲块填充垃圾（非零）——
// 若位图采集器没生效，垃圾会被零块检测漏掉并进入仓库。
func TestImageWithExt4Collector(t *testing.T) {
	repo, err := storage.Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// 16MiB GPT 盘：p1 = [1MiB, 9MiB) 放合成 ext4（100 块，其余扇区零底）
	const sector = 512
	const p1Start, p1End = 1 << 20, 9 << 20
	const ext4Blocks = 100
	disk := make([]byte, testDiskLBAs*sector)

	// ext4：分配 ~14 块（元数据+数据），空闲块填垃圾
	spec := ext4Spec{
		BlockSize:      4096,
		BlocksCount:    ext4Blocks,
		BlocksPerGroup: 32,
		BitmapBlocks:   []uint64{5, 6, 7, 8},
		Allocated: map[uint64]bool{
			0: true, 1: true, 2: true, 5: true, 6: true, 7: true, 8: true,
			10: true, 11: true, 12: true, 13: true, 14: true, 15: true,
			33: true, 96: true,
		},
	}
	r := rand.New(rand.NewSource(21))
	ext4Data := buildExt4(disk[p1Start:p1End], 0, spec, r)
	allocatedCount := len(spec.Allocated)

	// GPT 头/表：p1 覆盖 [1MiB, 9MiB)
	entries := make([]byte, 128*128)
	copy(entries[0:16], []byte{0xaf, 0x3d, 0xc6, 0x0f, 0x83, 0x48, 0x72, 0x47, 0x8e, 0x79, 0x3d, 0x69, 0xd8, 0x47, 0x7d, 0xe4})
	binary.LittleEndian.PutUint64(entries[32:40], p1Start/512)
	binary.LittleEndian.PutUint64(entries[40:48], p1End/512-1)
	disk[510], disk[511] = 0x55, 0xAA
	disk[446+4] = 0xEE
	binary.LittleEndian.PutUint32(disk[446+8:446+12], 1)
	binary.LittleEndian.PutUint32(disk[446+12:446+16], 0xFFFFFFFF)
	firstUsable, lastUsable := uint64(34), uint64(testDiskLBAs)-35
	var guid [16]byte
	if _, err := r.Read(guid[:]); err != nil {
		t.Fatal(err)
	}
	copy(disk[512:512+92], gptHeader(uint64(testDiskLBAs), firstUsable, lastUsable, entries, 1, uint64(testDiskLBAs)-1, guid))
	copy(disk[1024:], entries)
	copy(disk[int64(lastUsable+1)*512:], entries)
	bh := gptHeader(uint64(testDiskLBAs), firstUsable, lastUsable, entries, uint64(testDiskLBAs)-1, 1, guid)
	copy(disk[(testDiskLBAs-1)*512:], bh)

	src := filepath.Join(t.TempDir(), "disk.img")
	if err := os.WriteFile(src, disk, 0o644); err != nil {
		t.Fatal(err)
	}

	meta, err := Backup(repo, src, "", Options{})
	if err != nil {
		t.Fatal(err)
	}
	if got := meta.Layout.Partitions[0].Collector; got != "ext4 位图" {
		t.Fatalf("采集器未生效: %q", got)
	}
	// 分区内"未被采集器选中"的字节全部跳过：ext4 空闲簇 + 文件系统未覆盖的分区尾部
	//（空闲块里的垃圾没进仓库）
	if want := (p1End - p1Start) - int64(allocatedCount)*4096; meta.Stats.SkippedFreeBytes != want {
		t.Fatalf("跳过空闲字节: got %d want %d", meta.Stats.SkippedFreeBytes, want)
	}
	// 读取量 = 头 + 尾 + 已分配范围（位图块对齐到扇区，恰好整块对齐）
	if want := meta.Head.Length + meta.Tail.Length + int64(allocatedCount)*4096; meta.Stats.BytesRead != want {
		t.Fatalf("读取量: got %d want %d", meta.Stats.BytesRead, want)
	}
	if meta.Stats.ZeroBytes != 0 {
		t.Fatalf("垃圾块不应计入零块: %d", meta.Stats.ZeroBytes)
	}
	if len(meta.Notes) != 0 {
		t.Fatalf("不应有注记: %v", meta.Notes)
	}
	t.Logf("位图采集：分区 8MiB → 已用 %d KiB，空闲垃圾跳过 %d KiB",
		(allocatedCount*4096)>>10, meta.Stats.SkippedFreeBytes>>10)

	// 恢复：已分配块内容一致；空闲区域恢复为"零"（thin 写入不回放垃圾）
	dst := filepath.Join(t.TempDir(), "restored.img")
	if _, err := Restore(repo, meta.ID, dst, RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	for b, payload := range ext4Data {
		off := p1Start + int64(b)*4096
		if !bytes.Equal(got[off:off+4096], payload) {
			t.Fatalf("块 %d 恢复不一致", b)
		}
	}
	// 空闲块在恢复目标里是零（垃圾没被回放，也不会出现在镜像里）
	for _, b := range []uint64{20, 50, 64, 97} {
		if spec.Allocated[b] {
			continue
		}
		off := p1Start + int64(b)*4096
		if !bytes.Equal(got[off:off+4096], make([]byte, 4096)) {
			t.Fatalf("空闲块 %d 不应为零底", b)
		}
	}
	if res, err := repo.VerifyAll(); err != nil || !res.OK() {
		t.Fatalf("verify: %v %+v", err, res)
	}
}

// TestImageExt4DriftNote 验证位图漂移检测：采集后位图变化 → 元数据记注。
func TestImageExt4DriftNote(t *testing.T) {
	// 用一个会"变脸"的源：实现 SizeReaderAt + File()（nil），包装两次读取返回不同位图
	region := storage.ByteRange{Offset: 0, Length: 100 * 4096}
	spec := ext4Spec{
		BlockSize:      4096,
		BlocksCount:    100,
		BlocksPerGroup: 32,
		BitmapBlocks:   []uint64{5, 6, 7, 8},
		Allocated:      map[uint64]bool{0: true, 1: true, 2: true, 10: true},
	}
	r := rand.New(rand.NewSource(31))
	buf := make([]byte, 100*4096)
	buildExt4(buf, 0, spec, r)

	// 直接验证 Verify 的比较逻辑：同一位图两次读取应相等
	c := &ext4Collector{}
	before, err := c.UsedRanges(region, &memSource{buf: buf})
	if err != nil {
		t.Fatal(err)
	}
	if !c.Verify(region, before, &memSource{buf: buf}) {
		t.Fatal("位图未变化时 Verify 应为 true")
	}
	// 变化：把块 20 变为已分配
	spec2 := spec
	spec2.Allocated = map[uint64]bool{}
	for b := range spec.Allocated {
		spec2.Allocated[b] = true
	}
	spec2.Allocated[20] = true
	buf2 := make([]byte, 100*4096)
	buildExt4(buf2, 0, spec2, r)
	if c.Verify(region, before, &memSource{buf: buf2}) {
		t.Fatal("位图变化后 Verify 应为 false")
	}
}
