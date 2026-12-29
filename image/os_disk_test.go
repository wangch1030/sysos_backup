package image

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sysos_backup/storage"
)

// 操作系统整机备份的全链路测试：构造一块"真实 OS 磁盘"形态的合成盘
// （保护性 MBR + GPT 主/备表 + ext4 根分区带真实空闲簇 + 数据分区 +
// 盘尾空隙），验证整机备份的采集行为、恢复一致性与结构完好。
//
// 说明：ext4 为语法合法子集（字段布局与解析器一致，见 buildExt4），
// 不是 mkfs.ext4 的真实产物——块级备份只关心字节与结构区，不依赖
// 完整文件系统语义。真实 Linux 设备上的端到端验证见 deploy/smoke-linux.sh。

// osDisk 布局常量（64MiB 盘，512B 扇区）。
const (
	osDiskSectors = 131072 // 64MiB
	osP1Start     = 2 << 20
	osP1End       = 34 << 20 // ext4 根分区 [2MiB,34MiB)
	osP2Start     = 34 << 20
	osP2End       = 42 << 20 // 数据分区 [34MiB,42MiB)
	osExt4Block   = 4096
	osExt4Blocks  = 8192 // 32MiB / 4KiB
)

// buildOSDisk 构造 OS 磁盘文件，返回其内容与 ext4 已分配块号集合。
func buildOSDisk(t *testing.T, path string) ([]byte, map[uint64]bool) {
	t.Helper()
	disk := make([]byte, osDiskSectors*512)
	r := rand.New(rand.NewSource(2027))

	// 分区 1：ext4 根分区。已分配 ~995 块（超级块/GDT/位图 + 目录/inode 区
	// + 文件数据区 + 盘尾块），其余 ~7200 块为空闲簇（0xA5 垃圾填充——
	// 采集器必须按位图跳过它们）。
	allocated := map[uint64]bool{0: true, 1: true, 2: true}
	for b := uint64(100); b < 300; b++ {
		allocated[b] = true
	}
	for b := uint64(2000); b < 2600; b++ {
		allocated[b] = true
	}
	for b := uint64(8000); b < osExt4Blocks; b++ {
		allocated[b] = true
	}
	spec := ext4Spec{
		BlockSize: osExt4Block, BlocksCount: osExt4Blocks,
		BlocksPerGroup: osExt4Blocks, BitmapBlocks: []uint64{2},
		Allocated: allocated,
	}
	buildExt4(disk, osP1Start, spec, r)
	// 在若干已分配块里写可识别的"OS 文件内容"
	copy(disk[osP1Start+100*osExt4Block:], []byte("root:x:0:0:root:/root:/bin/bash\n"))
	copy(disk[osP1Start+101*osExt4Block:], []byte("daemon:x:1:1:daemon:/usr/sbin:/usr/sbin/nologin\n"))
	copy(disk[osP1Start+2000*osExt4Block:], []byte("OS-DISK-FILE-CONTENT "))

	// 分区 2：数据分区（前 2MiB 随机，其余为零）
	if _, err := r.Read(disk[osP2Start : osP2Start+(2<<20)]); err != nil {
		t.Fatal(err)
	}

	// GPT：分区表两项（rootfs = Linux 文件系统，efi = EFI 系统分区）
	entries := make([]byte, 128*128)
	partGUID := [16]byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x00}
	linuxFSGUID := [16]byte{0xaf, 0x3d, 0xc6, 0x0f, 0x83, 0x48, 0x72, 0x47, 0x8e, 0x79, 0x3d, 0x69, 0xd8, 0x47, 0x7d, 0xe4}
	efiGUID := [16]byte{0xc1, 0x2a, 0x73, 0x28, 0xf8, 0x1f, 0x11, 0xd2, 0xba, 0x4b, 0x00, 0xa0, 0xc9, 0x3e, 0xc9, 0x3b}
	copy(entries[0:16], linuxFSGUID[:])
	copy(entries[16:32], partGUID[:])
	binary.LittleEndian.PutUint64(entries[32:40], uint64(osP1Start/512))
	binary.LittleEndian.PutUint64(entries[40:48], uint64(osP1End/512-1))
	for i, c := range "rootfs" {
		entries[56+2*i] = byte(c) // ASCII 的 UTF-16LE 低字节，高字节保持 0
	}
	copy(entries[128:144], efiGUID[:])
	copy(entries[144:160], partGUID[:])
	binary.LittleEndian.PutUint64(entries[160:168], uint64(osP2Start/512))
	binary.LittleEndian.PutUint64(entries[168:176], uint64(osP2End/512-1))
	for i, c := range "efi" {
		entries[128+64+2*i] = byte(c)
	}

	// 保护性 MBR（LBA0）
	disk[510], disk[511] = 0x55, 0xAA
	disk[446+4] = 0xEE // GPT 保护分区类型
	binary.LittleEndian.PutUint32(disk[446+8:446+12], 1)
	binary.LittleEndian.PutUint32(disk[446+12:446+16], 0xFFFFFFFF)

	// 主 GPT：头在 LBA1，表在 LBA2；备份 GPT 在盘尾
	firstUsable := uint64(2048) // 1MiB 对齐（真实磁盘惯例）
	lastUsable := uint64(osDiskSectors) - 34 - 1
	var guid [16]byte
	if _, err := r.Read(guid[:]); err != nil {
		t.Fatal(err)
	}
	copy(disk[512:512+92], gptHeader(uint64(osDiskSectors), firstUsable, lastUsable, entries, 1, uint64(osDiskSectors)-1, guid))
	copy(disk[2*512:], entries)
	backupEntriesLBA := lastUsable + 1
	copy(disk[int64(backupEntriesLBA)*512:], entries)
	copy(disk[(osDiskSectors-1)*512:], gptHeader(uint64(osDiskSectors), firstUsable, lastUsable, entries, uint64(osDiskSectors)-1, 1, guid))

	if err := os.WriteFile(path, disk, 0o644); err != nil {
		t.Fatal(err)
	}
	return disk, allocated
}

// mib 是测试日志用的 MiB 格式化。
func mib(n int64) string {
	return fmt.Sprintf("%.1fMiB", float64(n)/(1<<20))
}

// TestOSDiskEndToEnd 是操作系统整机备份的全链路测试：
// 真实 OS 磁盘形态 → 整机镜像备份（ext4 空闲簇按位图跳过、盘尾空隙不读）
// → 恢复到新盘逐字节一致 → 引导结构（MBR/GPT）与文件系统签名完好
// → 对恢复盘再次备份：布局一致且全部块复用（零新写入）。
func TestOSDiskEndToEnd(t *testing.T) {
	repo, err := storage.Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "os-disk.img")
	disk, allocated := buildOSDisk(t, src)

	meta, err := Backup(repo, src, "os-full", Options{})
	if err != nil {
		t.Fatal(err)
	}
	// 布局解析：GPT、两个分区、p1 命中 ext4 位图采集器
	if meta.Layout.Style != "gpt" {
		t.Fatalf("布局应为 gpt: %+v", meta.Layout)
	}
	if len(meta.Layout.Partitions) != 2 {
		t.Fatalf("应有 2 个分区: %+v", meta.Layout.Partitions)
	}
	p1 := meta.Layout.Partitions[0]
	if !strings.HasPrefix(p1.Collector, "ext4") {
		t.Fatalf("p1 应命中 ext4 位图采集器: %+v", p1)
	}
	// 采集行为：ext4 空闲簇（~28MiB 0xA5 垃圾）必须被跳过
	if meta.Stats.SkippedFreeBytes < 20<<20 {
		t.Fatalf("应跳过 ext4 空闲簇（期望 ≥20MiB）: %d", meta.Stats.SkippedFreeBytes)
	}
	if meta.Stats.ZeroBytes == 0 {
		t.Fatal("零块应被检测（数据分区尾部/盘尾空隙）")
	}
	if meta.Stats.BytesRead >= int64(len(disk)) {
		t.Fatalf("不应读取整盘（盘尾空隙应跳过）: read=%d disk=%d", meta.Stats.BytesRead, len(disk))
	}
	t.Logf("OS 盘 64MiB：读取 %s，跳过空隙 %s，跳过空闲簇 %s，零块 %s，落盘 %s",
		mib(meta.Stats.BytesRead), mib(meta.Stats.SkippedGapBytes),
		mib(meta.Stats.SkippedFreeBytes), mib(meta.Stats.ZeroBytes),
		mib(meta.Stats.BytesStored))

	// 恢复 → 已分配数据逐字节一致；ext4 空闲簇不保留（预期行为：
	// 位图采集不备份未分配簇，恢复盘空闲区为零——既省空间也防残留
	// 数据泄露。原盘空闲区是 0xA5 垃圾，恢复盘对应区域应为全零）。
	dst := filepath.Join(t.TempDir(), "restored.img")
	if _, err := Restore(repo, meta.ID, dst, RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(disk) {
		t.Fatalf("恢复盘大小不一致: %d vs %d", len(got), len(disk))
	}
	for off := 0; off < len(disk); off += osExt4Block {
		inP1Free := off >= osP1Start && off < osP1End &&
			!allocated[uint64((off-osP1Start)/osExt4Block)]
		if inP1Free {
			for i := off; i < off+osExt4Block; i++ {
				if got[i] != 0 {
					t.Fatalf("恢复盘空闲簇块 %#x 应为零（thin 恢复不写入未分配簇）", off)
				}
			}
			continue
		}
		if !bytes.Equal(got[off:off+osExt4Block], disk[off:off+osExt4Block]) {
			t.Fatalf("恢复盘块 %#x 与原盘不一致", off)
		}
	}

	// 恢复盘上的引导与文件系统结构完好
	if got[510] != 0x55 || got[511] != 0xAA {
		t.Fatal("保护性 MBR 签名缺失")
	}
	if string(got[512:520]) != "EFI PART" {
		t.Fatal("GPT 签名缺失")
	}
	sbOff := osP1Start + 1024 + 56 // ext4 超级块魔数偏移
	if binary.LittleEndian.Uint16(got[sbOff:sbOff+2]) != ext4Magic {
		t.Fatal("ext4 超级块魔数缺失")
	}

	// 对恢复盘再次备份：布局解析一致，且全部块复用（内容相同 → 零新写入）
	meta2, err := Backup(repo, dst, "os-verify", Options{})
	if err != nil {
		t.Fatal(err)
	}
	if meta2.Layout.Style != meta.Layout.Style ||
		len(meta2.Layout.Partitions) != len(meta.Layout.Partitions) ||
		meta2.Layout.Partitions[0].Collector != p1.Collector {
		t.Fatalf("恢复后布局解析不一致: %+v", meta2.Layout)
	}
	if meta2.Stats.ChunksNew != 0 {
		t.Fatalf("二次备份应全部块复用: %+v", meta2.Stats)
	}
}
