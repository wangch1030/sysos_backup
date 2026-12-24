package storage

import (
	"bytes"
	"errors"
	"io"
	"math/rand"
	"testing"
)

func randBytes(n int, seed int64) []byte {
	r := rand.New(rand.NewSource(seed))
	b := make([]byte, n)
	_, _ = r.Read(b)
	return b
}

// makeData 生成不同特征的测试数据：incompressible 随机数据、全零、
// 周期性重复（压缩率高、易出现哈希规律）与文本样数据。
func makeData(n int, kind string, seed int64) []byte {
	switch kind {
	case "random":
		return randBytes(n, seed)
	case "zeros":
		return make([]byte, n)
	case "periodic":
		unit := randBytes(4096, seed)
		b := make([]byte, n)
		for i := range b {
			b[i] = unit[i%len(unit)]
		}
		return b
	default: // "text"
		words := []string{"backup", "snapshot", "chunk", "restore", "去重", "压缩", "快照"}
		r := rand.New(rand.NewSource(seed))
		b := make([]byte, 0, n+32)
		for len(b) < n {
			b = append(b, words[r.Intn(len(words))]...)
			b = append(b, ' ')
		}
		return b[:n]
	}
}

func chunkAll(t *testing.T, data []byte) [][]byte {
	t.Helper()
	return chunkAllWith(t, data, readBufSize)
}

func chunkAllWith(t *testing.T, data []byte, readSize int) [][]byte {
	t.Helper()
	ck := newChunker(bytes.NewReader(data), readSize)
	var out [][]byte
	for {
		c, err := ck.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("chunker: %v", err)
		}
		out = append(out, bytes.Clone(c))
	}
	return out
}

// referenceChunks 是分块器的朴素参考实现：从块首开始逐字节计算完整历史的滚动哈希，
// 不做任何跳过、缓冲复用等优化。它只用于测试，证明 Chunker 的优化没有改变切分结果。
func referenceChunks(data []byte) [][]byte {
	var out [][]byte
	var hash uint64
	start := 0
	for i := 0; i < len(data); i++ {
		hash = (hash << 1) + gearTable[data[i]]
		l := i - start + 1
		if l >= MinSize {
			m := maskS
			if l >= 2*MinSize {
				m = maskL
			}
			if l == MaxSize || hash&m == 0 {
				out = append(out, data[start:i+1])
				start = i + 1
				hash = 0
			}
		}
	}
	if start < len(data) {
		out = append(out, data[start:])
	}
	return out
}

// assertSameChunks 断言两份切分结果逐块相同。
func assertSameChunks(t *testing.T, got, want [][]byte) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("块数不同: got=%d want=%d", len(got), len(want))
	}
	for i := range want {
		if !bytes.Equal(got[i], want[i]) {
			t.Fatalf("块 %d 不同: got len=%d want len=%d", i, len(got[i]), len(want[i]))
		}
	}
}

// assertCovers 断言各块拼接后与输入完全一致（分块不能丢数据或重复数据）。
func assertCovers(t *testing.T, chunks [][]byte, data []byte) {
	t.Helper()
	var total int
	for i, c := range chunks {
		if len(c) == 0 {
			t.Fatalf("块 %d 为空", i)
		}
		total += len(c)
	}
	if total != len(data) {
		t.Fatalf("切块总长不守恒: want=%d got=%d（丢失 %d 字节）", len(data), total, len(data)-total)
	}
	if got := bytes.Join(chunks, nil); !bytes.Equal(got, data) {
		t.Fatal("各块拼接后与输入不一致")
	}
}

func TestChunkerBoundsAndCoverage(t *testing.T) {
	data := randBytes(16<<20, 42)
	chunks := chunkAll(t, data)

	// 1. 块大小约束与总长守恒
	for i, c := range chunks {
		if len(c) > MaxSize {
			t.Fatalf("块 %d 超过 MaxSize: %d", i, len(c))
		}
	}
	assertCovers(t, chunks, data)

	// 2. 平均块大小接近目标（±40% 容差，统计意义上足够）
	var total int
	for _, c := range chunks {
		total += len(c)
	}
	avg := total / len(chunks)
	t.Logf("块数=%d 平均块长=%d 字节 (%.3f MiB)", len(chunks), avg, float64(avg)/(1<<20))
	if avg < AvgSize*6/10 || avg > AvgSize*16/10 {
		t.Fatalf("平均块大小偏离目标: got=%d want≈%d (块数=%d)", avg, AvgSize, len(chunks))
	}
}

func TestChunkerDeterministic(t *testing.T) {
	data := randBytes(5<<20, 7)
	a := chunkAll(t, data)
	b := chunkAll(t, data)
	assertSameChunks(t, a, b)
}

// TestChunkerInsertionLocality 验证内容定义分块的关键特性：文件中部插入数据时，
// 只有插入点附近的块指纹改变，之后的大部分块保持不变（定长分块会从此处起全部错位）。
func TestChunkerInsertionLocality(t *testing.T) {
	base := randBytes(8<<20, 99)
	mut := make([]byte, 0, len(base)+4096)
	mut = append(mut, base[:4<<20]...)
	mut = append(mut, randBytes(4096, 100)...)
	mut = append(mut, base[4<<20:]...)

	a := chunkAll(t, base)
	b := chunkAll(t, mut)

	ad := make(map[string]int) // digest -> count
	for _, c := range a {
		ad[ChunkDigest(c)]++
	}
	changed := 0
	for _, c := range b {
		d := ChunkDigest(c)
		if ad[d] > 0 {
			ad[d]--
		} else {
			changed++
		}
	}
	// 插入 4KB 后，变化块应远少于总块数（约 8 块以内）
	if changed > 8 {
		t.Fatalf("插入局部性差: %d MiB 数据插入 4KiB 后有 %d 个新块", len(base)>>20, changed)
	}
}

// TestChunkerMatchesReference 用朴素参考实现验证分块器的正确性，
// 覆盖空输入、不足一块、恰好一块、多块以及块首/块尾的各种边界长度。
func TestChunkerMatchesReference(t *testing.T) {
	sizes := []int{0, 1, 1000, MinSize - 1, MinSize, MinSize + 1, MaxSize - 1, MaxSize, MaxSize + 1, 3*MaxSize + 12345, 5 << 20}
	for _, kind := range []string{"random", "zeros", "periodic", "text"} {
		for _, size := range sizes {
			data := makeData(size, kind, int64(size)+1)
			want := referenceChunks(data)
			assertCovers(t, want, data)
			got := chunkAll(t, data)
			assertSameChunks(t, got, want)
			assertCovers(t, got, data)
		}
	}
}

// TestChunkerReadGranularity 是丢数据 bug 的回归用例：
// 分块器按块返回时，底层读缓冲里位于边界之后、尚未处理的字节必须留到下一次调用，
// 切分结果不能依赖底层 Reader 每次返回多少字节。
func TestChunkerReadGranularity(t *testing.T) {
	data := randBytes(6<<20, 5)
	want := chunkAll(t, data)
	for _, readSize := range []int{1, 2, 3, 7, 100, 4096, 65536, readBufSize - 1, readBufSize, readBufSize + 1} {
		got := chunkAllWith(t, data, readSize)
		assertSameChunks(t, got, want)
		assertCovers(t, got, data)
	}
}

func TestChunkerEmptyInput(t *testing.T) {
	ck := NewChunker(bytes.NewReader(nil))
	for i := 0; i < 3; i++ {
		c, err := ck.Next()
		if err != io.EOF || c != nil {
			t.Fatalf("第 %d 次调用: want (nil, io.EOF), got (%d 字节, %v)", i+1, len(c), err)
		}
	}
}

// TestChunkerExhausted 验证输入耗尽后继续调用 Next 始终返回 io.EOF。
func TestChunkerExhausted(t *testing.T) {
	ck := NewChunker(bytes.NewReader(randBytes(1000, 3)))
	if _, err := ck.Next(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := ck.Next(); err != io.EOF {
			t.Fatalf("输入耗尽后应返回 io.EOF, got %v", err)
		}
	}
}

// errReader 返回若干字节后报错。
type errReader struct {
	data []byte
	pos  int
	err  error
}

func (r *errReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, r.err
	}
	n := copy(p, r.data[r.pos:])
	r.pos += n
	return n, nil
}

// TestChunkerReadError 验证读取中途出错时返回该错误，
// 且不把出错前的残缺数据当作一个完整块输出（否则会把坏数据写进仓库）。
func TestChunkerReadError(t *testing.T) {
	boom := errors.New("disk I/O error")
	data := randBytes(3<<20, 11)
	chunks := chunkAll(t, data)
	if len(chunks) < 2 {
		t.Fatal("测试数据应切出至少 2 块")
	}
	// 只提供前 2 块 + 第 3 块的一部分，然后报错
	cut := len(chunks[0]) + len(chunks[1]) + 12345
	ck := NewChunker(&errReader{data: data[:cut], err: boom})
	for i := 0; i < 2; i++ {
		c, err := ck.Next()
		if err != nil {
			t.Fatalf("第 %d 块不应出错: %v", i+1, err)
		}
		if !bytes.Equal(c, chunks[i]) {
			t.Fatalf("第 %d 块内容不对", i+1)
		}
	}
	c, err := ck.Next()
	if !errors.Is(err, boom) {
		t.Fatalf("want 底层错误, got %v", err)
	}
	if c != nil {
		t.Fatalf("出错时不应返回残缺块, got %d 字节", len(c))
	}
	if _, err := ck.Next(); err != io.EOF && !errors.Is(err, boom) {
		t.Fatalf("出错后继续调用应保持报错或 EOF, got %v", err)
	}
}

// noProgressReader 永远返回 (0, nil)。
type noProgressReader struct{}

func (noProgressReader) Read([]byte) (int, error) { return 0, nil }

func TestChunkerNoProgress(t *testing.T) {
	ck := NewChunker(noProgressReader{})
	if _, err := ck.Next(); !errors.Is(err, io.ErrNoProgress) {
		t.Fatalf("底层 Reader 一直无进展时应返回 io.ErrNoProgress, got %v", err)
	}
}

// TestChunkerAllocationsDoNotScale 验证分块不再"每块分配一次"：
// 输入扩大 8 倍，分配次数基本不变。
func TestChunkerAllocationsDoNotScale(t *testing.T) {
	small := randBytes(4<<20, 17)
	big := randBytes(32<<20, 19)
	run := func(data []byte) {
		ck := NewChunker(bytes.NewReader(data))
		for {
			if _, err := ck.Next(); err != nil {
				break
			}
		}
	}
	allocsSmall := testing.AllocsPerRun(3, func() { run(small) })
	allocsBig := testing.AllocsPerRun(3, func() { run(big) })
	t.Logf("分配次数: 4MiB=%v 32MiB=%v", allocsSmall, allocsBig)
	if allocsBig > allocsSmall+2 {
		t.Fatalf("分配次数随输入增长: 4MiB=%v 32MiB=%v", allocsSmall, allocsBig)
	}
}

func TestIsZero(t *testing.T) {
	cases := []struct {
		data []byte
		want bool
	}{
		{nil, true},
		{[]byte{}, true},
		{make([]byte, 1), true},
		{make([]byte, 7), true},
		{make([]byte, 8), true},
		{make([]byte, 9), true},
		{make([]byte, 100), true},
		{[]byte{1}, false},
		{[]byte{0, 0, 0, 0, 0, 0, 0, 0, 1}, false},
		{append(make([]byte, 63), 1), false},
		{append([]byte{1}, make([]byte, 63)...), false},
	}
	for _, c := range cases {
		if got := IsZero(c.data); got != c.want {
			t.Errorf("IsZero(len=%d)=%v want %v", len(c.data), got, c.want)
		}
	}
}

func BenchmarkChunker(b *testing.B) {
	data := randBytes(64<<20, 23)
	b.SetBytes(int64(len(data)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ck := NewChunker(bytes.NewReader(data))
		for {
			if _, err := ck.Next(); err != nil {
				break
			}
		}
	}
}

func BenchmarkChunkHashCompress(b *testing.B) {
	data := randBytes(64<<20, 29)
	b.SetBytes(int64(len(data)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ck := NewChunker(bytes.NewReader(data))
		for {
			c, err := ck.Next()
			if err != nil {
				break
			}
			_ = ChunkDigest(c)
			_, _ = compressChunk(c)
		}
	}
}
