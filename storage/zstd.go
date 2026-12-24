package storage

import (
	"sync"

	"github.com/klauspost/compress/zstd"
)

// maxDecodeMemory 限制单次解码的输出规模。块的原始长度不超过 maxChunkSize，
// 这里放宽到 64MiB 留足余量；作用是让被篡改/损坏的块文件（zstd 炸弹）快速报错，
// 而不是按库默认上限（64GB）去分配内存。
const maxDecodeMemory = 64 << 20

var (
	encOnce sync.Once
	decOnce sync.Once
	enc     *zstd.Encoder
	dec     *zstd.Decoder
	encErr  error
	decErr  error
)

func zstdEncoder() (*zstd.Encoder, error) {
	encOnce.Do(func() {
		// 无底层 writer 模式，仅使用 EncodeAll
		enc, encErr = zstd.NewWriter(nil,
			zstd.WithEncoderLevel(zstd.SpeedDefault),
			zstd.WithEncoderConcurrency(1))
	})
	return enc, encErr
}

func zstdDecoder() (*zstd.Decoder, error) {
	decOnce.Do(func() {
		dec, decErr = zstd.NewReader(nil,
			zstd.WithDecoderConcurrency(1),
			zstd.WithDecoderMaxMemory(maxDecodeMemory))
	})
	return dec, decErr
}
