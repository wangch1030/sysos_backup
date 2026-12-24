package image

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"strconv"

	"sysos_backup/storage"
)

// 分区布局解析：从磁盘头部字节识别 GPT / MBR / 无表，给出"要采集哪些区域"。
// 解析只服务于采集决策与展示；恢复时直接回放头部/尾部原始字节，保证结构保真。

// gptSignature 是 GPT 头部签名 "EFI PART"。
var gptSignature = [8]byte{'E', 'F', 'I', ' ', 'P', 'A', 'R', 'T'}

const (
	mbrSigOffset      = 510
	gptHeaderMinSize  = 92 // GPT 头部有效字节数
	gptMaxPartEntries = 1024
	gptMinEntrySize   = 128
	gptMaxEntrySize   = 512
	probeSize         = 1 << 20 // 布局探测读取的头部字节数
	defaultSectorSize = 512
)

// Layout 是解析出的磁盘布局。
type Layout struct {
	Style          string // "gpt" | "mbr" | "none"
	SectorSize     uint32
	DiskGUID       string
	Partitions     []storage.ImagePartition
	FirstUsableLBA uint64
	LastUsableLBA  uint64
	// FullDiskScan 为 true 表示布局不可靠（无表/扩展 MBR/解析失败），
	// 采集端应退化为全盘扫描，仅靠零块检测跳空。
	FullDiskScan bool
}

// ParseLayout 从源读取头部并解析分区布局。探测失败（既非 GPT 也非 MBR）
// 返回 Style=none 且 FullDiskScan=true 的布局，不视为错误——盘上没有
// 可识别分区表时，全盘扫描 + 零块检测是唯一安全的选择。
func ParseLayout(src SizeReaderAt) (*Layout, error) {
	probe := make([]byte, probeSize)
	n, err := src.ReadAt(probe, 0)
	if err != nil && err != io.EOF {
		return nil, fmt.Errorf("image: 读取磁盘头部失败: %w", err)
	}
	probe = probe[:n]
	diskSize := src.Size()
	if l, err := parseGPT(probe, diskSize); err == nil {
		return l, nil
	}
	if l, err := parseMBR(probe, diskSize); err == nil {
		return l, nil
	}
	return &Layout{Style: "none", SectorSize: defaultSectorSize, FullDiskScan: true}, nil
}

// parseGPT 解析 GPT。头部必在 LBA1，扇区大小据此推断（512 或 4096 等）。
// 分区表必须落在探测区内（本实现要求分区表位于磁盘前 1MiB，标准工具均如此）。
func parseGPT(probe []byte, diskSize int64) (*Layout, error) {
	if len(probe) < defaultSectorSize+gptHeaderMinSize {
		return nil, errors.New("image: 头部过短，不可能是 GPT")
	}
	// 在扇区边界上找 "EFI PART"；它所在的偏移即 LBA1 = 1×扇区大小。
	off := bytes.Index(probe[defaultSectorSize:], gptSignature[:])
	if off < 0 {
		return nil, errors.New("image: 未找到 GPT 签名")
	}
	off += defaultSectorSize
	if off%defaultSectorSize != 0 {
		return nil, fmt.Errorf("image: GPT 签名未落在扇区边界: %d", off)
	}
	sector := uint32(off) // LBA1 的字节偏移 = 扇区大小

	h := probe[off : off+gptHeaderMinSize]
	headerSize := binary.LittleEndian.Uint32(h[12:16])
	if headerSize < gptHeaderMinSize || int(headerSize) > int(sector) {
		return nil, fmt.Errorf("image: GPT 头部大小非法 %d", headerSize)
	}
	// 头部 CRC：把 CRC 字段清零后对前 headerSize 字节重算比对。
	crcStored := binary.LittleEndian.Uint32(h[16:20])
	hcpy := append([]byte(nil), probe[off:off+int(headerSize)]...)
	binary.LittleEndian.PutUint32(hcpy[16:20], 0)
	if crc32.ChecksumIEEE(hcpy) != crcStored {
		return nil, errors.New("image: GPT 头部 CRC 校验失败")
	}

	firstUsable := binary.LittleEndian.Uint64(h[40:48])
	lastUsable := binary.LittleEndian.Uint64(h[48:56])
	entriesLBA := binary.LittleEndian.Uint64(h[72:80])
	numEntries := binary.LittleEndian.Uint32(h[80:84])
	entrySize := binary.LittleEndian.Uint32(h[84:88])

	if numEntries == 0 || numEntries > gptMaxPartEntries || entrySize < gptMinEntrySize || entrySize > gptMaxEntrySize {
		return nil, fmt.Errorf("image: GPT 分区表参数非法 entries=%d size=%d", numEntries, entrySize)
	}
	diskLBAs := uint64(diskSize) / uint64(sector)
	if firstUsable == 0 || lastUsable <= firstUsable || diskLBAs < lastUsable+1 {
		return nil, fmt.Errorf("image: GPT 可用区越界 first=%d last=%d diskLBAs=%d", firstUsable, lastUsable, diskLBAs)
	}

	entriesBytes := int64(numEntries) * int64(entrySize)
	entriesOff := int64(entriesLBA) * int64(sector)
	if entriesOff+entriesBytes > int64(len(probe)) {
		return nil, errors.New("image: 分区表超出探测区（本实现要求分区表位于磁盘前 1MiB）")
	}
	entries := probe[entriesOff : entriesOff+entriesBytes]
	if crc32.ChecksumIEEE(entries) != binary.LittleEndian.Uint32(h[88:92]) {
		return nil, errors.New("image: GPT 分区表 CRC 校验失败")
	}

	l := &Layout{
		Style:          "gpt",
		SectorSize:     sector,
		DiskGUID:       formatGUID(h[56:72]),
		FirstUsableLBA: firstUsable,
		LastUsableLBA:  lastUsable,
	}
	for i := 0; i < int(numEntries); i++ {
		e := entries[i*int(entrySize) : (i+1)*int(entrySize)]
		if zero16(e[0:16]) {
			continue // 空表项
		}
		start := binary.LittleEndian.Uint64(e[32:40])
		end := binary.LittleEndian.Uint64(e[40:48])
		// 表项未使用（起止为 0）或非法（越过可用区）时跳过。
		if start == 0 || end < start || start < firstUsable || end > lastUsable {
			continue
		}
		l.Partitions = append(l.Partitions, storage.ImagePartition{
			Index:     len(l.Partitions) + 1,
			StartLBA:  start,
			EndLBA:    end,
			Type:      partitionTypeName(formatGUID(e[0:16])),
			Name:      decodeUTF16Name(e[56:128]),
			StartByte: int64(start) * int64(sector),
			EndByte:   int64(end+1) * int64(sector),
		})
	}
	return l, nil
}

// parseMBR 解析传统 MBR。扩展分区（EBR 链在空隙中）无法可靠枚举，置 FullDiskScan。
func parseMBR(probe []byte, diskSize int64) (*Layout, error) {
	if len(probe) < 512 || probe[mbrSigOffset] != 0x55 || probe[mbrSigOffset+1] != 0xAA {
		return nil, errors.New("image: 无 MBR 签名")
	}
	l := &Layout{Style: "mbr", SectorSize: defaultSectorSize}
	extended := false
	for i := 0; i < 4; i++ {
		e := probe[446+i*16 : 446+(i+1)*16]
		typ := e[4]
		if typ == 0 {
			continue
		}
		startLBA := uint64(binary.LittleEndian.Uint32(e[8:12]))
		sectors := uint64(binary.LittleEndian.Uint32(e[12:16]))
		if startLBA == 0 || sectors == 0 {
			continue
		}
		isExt := typ == 0x05 || typ == 0x0F || typ == 0x85
		extended = extended || isExt
		l.Partitions = append(l.Partitions, storage.ImagePartition{
			Index:     i + 1,
			StartLBA:  startLBA,
			EndLBA:    startLBA + sectors - 1,
			Type:      mbrTypeName(typ),
			Bootable:  e[0] == 0x80,
			Extended:  isExt,
			StartByte: int64(startLBA) * 512,
			EndByte:   int64(startLBA+sectors) * 512,
		})
	}
	if extended {
		l.FullDiskScan = true
	}
	for _, p := range l.Partitions {
		if p.EndByte > diskSize {
			return nil, errors.New("image: MBR 分区越出磁盘")
		}
	}
	return l, nil
}

// HeadRange 返回头部结构区（保护性 MBR + GPT 头 + 分区表，或 MBR 的 LBA0）。
func (l *Layout) HeadRange() storage.ByteRange {
	switch l.Style {
	case "gpt":
		return storage.ByteRange{Offset: 0, Length: int64(l.FirstUsableLBA) * int64(l.SectorSize)}
	case "mbr":
		return storage.ByteRange{Offset: 0, Length: int64(l.SectorSize)}
	default:
		return storage.ByteRange{}
	}
}

// TailRange 返回尾部结构区（GPT 备份头/表；其余布局为空）。
func (l *Layout) TailRange(diskSize int64) storage.ByteRange {
	if l.Style != "gpt" {
		return storage.ByteRange{}
	}
	start := int64(l.LastUsableLBA+1) * int64(l.SectorSize)
	if start <= 0 || start >= diskSize {
		return storage.ByteRange{}
	}
	return storage.ByteRange{Offset: start, Length: diskSize - start}
}

// DataRegions 返回要逐块采集的分区数据区（按偏移排序、不含结构区）。
// FullDiskScan 时返回整盘。
func (l *Layout) DataRegions(diskSize int64) []storage.ByteRange {
	if l.FullDiskScan {
		return []storage.ByteRange{{Offset: 0, Length: diskSize}}
	}
	var out []storage.ByteRange
	for _, p := range l.Partitions {
		if p.Extended {
			// 扩展分区容器随全盘扫描处理，不在此列（Extended 必伴随 FullDiskScan）。
			continue
		}
		out = append(out, storage.ByteRange{Offset: p.StartByte, Length: p.EndByte - p.StartByte})
	}
	return out
}

func zero16(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// formatGUID 按微软风格（前三个字段小端）格式化 16 字节 GUID。
func formatGUID(b []byte) string {
	if len(b) != 16 {
		return ""
	}
	rev := append([]byte(nil), b[0:16]...)
	swap := func(i, j int) { rev[i], rev[j] = rev[j], rev[i] }
	swap(0, 3)
	swap(1, 2)
	swap(4, 5)
	swap(6, 7)
	h := hex.EncodeToString(rev)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// decodeUTF16Name 解码 GPT 分区名（UTF-16LE，最多 36 个码元，零终结）。
func decodeUTF16Name(b []byte) string {
	var runes []rune
	for i := 0; i+1 < len(b); i += 2 {
		u := binary.LittleEndian.Uint16(b[i : i+2])
		if u == 0 {
			break
		}
		runes = append(runes, rune(u))
	}
	return string(runes)
}

// partitionTypeName 映射常见 GPT 分区类型。
func partitionTypeName(guid string) string {
	m := map[string]string{
		"c12a7328-f81f-11d2-ba4b-00a0c93ec93b": "EFI 系统分区",
		"ebd0a0a2-b9e5-4433-87c0-68b6b72699c7": "Microsoft 基本数据",
		"e6d6d37a-f507-4174-a46b-056f3b0a2ff5": "Linux LVM",
		"0fc63daf-8483-4772-8e79-3d69d8477de4": "Linux 文件系统",
		"0657fd6d-a4ab-43c4-84e5-0933c84b4f4f": "Linux swap",
		"21686148-6449-6e6f-744e-656564454649": "BIOS boot",
		"bc13c2ff-59e6-4262-a352-b275fd6f9712": "FreeBSD boot",
	}
	if name, ok := m[guid]; ok {
		return name
	}
	return guid
}

// mbrTypeName 映射常见 MBR 分区类型字节。
func mbrTypeName(t byte) string {
	m := map[byte]string{
		0x07: "NTFS/exFAT", 0x0B: "FAT32", 0x0C: "FAT32 (LBA)",
		0x83: "Linux", 0x82: "Linux swap", 0x8E: "Linux LVM", 0xFD: "Linux RAID",
		0xAF: "HFS+", 0xEE: "GPT 保护分区",
	}
	if name, ok := m[t]; ok {
		return name
	}
	return "0x" + strconv.FormatUint(uint64(t), 16)
}
