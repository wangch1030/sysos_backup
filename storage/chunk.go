// Package storage 实现内容寻址（content-addressed）备份存储引擎：
//
//	内容定义分块（CDC）→ SHA-256 指纹 → 零块检测 → zstd 压缩 → 去重落盘
//
// 分块算法参考 FastCDC 论文（Wen Xia 等，SIGMOD 2016）提出的归一化分块思路，
// 为本项目的独立实现。
package storage

import (
	"crypto/sha256"
	"encoding/binary"
	"io"
)

// 分块参数。文件备份使用内容定义分块（CDC），目标平均块长 1MiB。
const (
	MinSize = 512 << 10 // 512 KiB：短于此长度的块不判定边界
	AvgSize = 1 << 20   // 1 MiB：目标平均块长
	MaxSize = 2 << 20   // 2 MiB：硬上限，到达即强制切分
)

// gearTable 是滚动哈希的查表，由固定种子确定性生成：
// 同一内容在任何机器、任何架构上切分结果完全一致，这是跨机器去重与增量比对的前提。
// 表的生成方式属于存储格式的一部分，不可变更。
var gearTable [256]uint64

func init() {
	h := sha256.Sum256([]byte("sysos_backup-gear-table-v1"))
	s := binary.BigEndian.Uint64(h[:8])
	for i := range gearTable {
		s ^= s << 13
		s ^= s >> 7
		s ^= s << 17
		gearTable[i] = s
	}
}

// 归一化掩码（简化实现，只有两个区间）：
//
//	[MinSize, 2*MinSize)  maskS：19 位，单点边界概率 2^-19，期望在此区间切分
//	[2*MinSize, MaxSize)  maskL：17 位，单点边界概率 2^-17，用于尽快结束过长的块
//
// 理论平均块长约 0.86 MiB。
const (
	maskS = ((uint64(1) << 19) - 1) << 13
	maskL = ((uint64(1) << 17) - 1) << 15
)

const (
	// readBufSize 是每次从底层 Reader 读取的字节数。
	readBufSize = 128 << 10

	// skipZone 是每个块开头无需计算滚动哈希的字节数。
	// Gear 哈希每处理一个字节左移一次，64 次之后早期贡献全部溢出归零，
	// 即只有最近 64 个字节影响哈希值；而边界判定从 MinSize 才开始，
	// 所以块开头 MinSize-64 个字节只需拷贝、无需参与哈希。
	skipZone = MinSize - 64

	// maxEmptyReads 是连续读到 (0, nil) 的容忍次数，防止行为异常的 Reader 导致死循环。
	maxEmptyReads = 100
)

// Chunker 把输入流切分为内容定义块。
//
// 对同一内容，切分边界只取决于内容本身，因此插入/删除数据只影响插入点附近的块，
// 其余块的指纹保持不变——这是增量备份只需传输差异块的关键。
type Chunker struct {
	r     io.Reader
	bufs  [2][]byte // 交替使用的两个块缓冲，容量均为 MaxSize
	which int       // 当前正在填充的缓冲下标
	n     int       // 当前块已填充的字节数
	hash  uint64    // 当前块的滚动哈希
	tmp   []byte    // 读缓冲
	pos   int       // 读缓冲内已消费的位置
	end   int       // 读缓冲内有效数据的末尾
	done  bool      // 输入已耗尽
}

// NewChunker 创建分块器。
func NewChunker(r io.Reader) *Chunker {
	return newChunker(r, readBufSize)
}

// newChunker 允许指定读缓冲大小（测试用：用极小的读缓冲覆盖"边界落在缓冲中间"的情形）。
func newChunker(r io.Reader, readSize int) *Chunker {
	return &Chunker{
		r:     r,
		bufs:  [2][]byte{make([]byte, MaxSize), make([]byte, MaxSize)},
		tmp:   make([]byte, readSize),
		which: 0,
	}
}

// Next 返回下一个块；输入耗尽后返回 io.EOF。
// 读取中途出错时返回该错误，不把残缺数据当作完整块输出。
//
// 返回的切片由 Chunker 持有：在调用方再次调用 Next 之前有效，调用方需在此之前完成消费
// （或自行拷贝）。
func (c *Chunker) Next() ([]byte, error) {
	if c.done {
		return nil, io.EOF
	}
	buf := c.bufs[c.which]
	for {
		if c.pos == c.end {
			if err := c.fill(); err != nil {
				c.done = true
				if err == io.EOF && c.n > 0 {
					return buf[:c.n], nil // 最后一块
				}
				return nil, err
			}
		}
		data := c.tmp[c.pos:c.end]

		// ① 块开头的 skipZone 字节不影响边界判定，成段拷贝即可。
		if c.n < skipZone {
			k := skipZone - c.n
			if k > len(data) {
				k = len(data)
			}
			copy(buf[c.n:], data[:k])
			c.n += k
			c.pos += k
			data = data[k:]
		}

		// ② 逐字节滚动哈希并判定边界。
		for i := 0; i < len(data); i++ {
			c.hash = (c.hash << 1) + gearTable[data[i]]
			buf[c.n] = data[i]
			c.n++
			if c.n >= MinSize {
				m := maskS
				if c.n >= 2*MinSize {
					m = maskL
				}
				if c.n == MaxSize || c.hash&m == 0 {
					c.pos += i + 1
					return c.emit(buf), nil
				}
			}
		}
		c.pos = c.end
	}
}

// emit 结束当前块并返回其内容，同时为下一个块复位状态（并切换到另一块缓冲）。
func (c *Chunker) emit(buf []byte) []byte {
	out := buf[:c.n]
	c.hash = 0
	c.n = 0
	c.which ^= 1
	return out
}

// fill 重新填充读缓冲。返回 nil 表示缓冲区内有新数据可消费；
// 输入耗尽时返回 io.EOF，其他读取错误原样返回（此时缓冲区内没有未消费的数据）。
func (c *Chunker) fill() error {
	for tries := 0; tries < maxEmptyReads; tries++ {
		n, err := c.r.Read(c.tmp)
		if n > 0 {
			// 即使同时返回了错误，也先让调用方消费这批数据；错误由后续读取再次报告。
			c.pos, c.end = 0, n
			return nil
		}
		if err != nil {
			return err
		}
	}
	return io.ErrNoProgress
}
