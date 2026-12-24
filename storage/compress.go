package storage

import "fmt"

// 压缩采用 zstd（github.com/klauspost/compress，纯 Go 无 cgo，便于交叉编译），默认 SpeedDefault。
// 压缩必须在去重判定之后、以块为单位进行：指纹按原始内容计算，先压缩会破坏指纹一致性。

// compressChunk 压缩一个原始块，返回压缩后字节。
func compressChunk(raw []byte) ([]byte, error) {
	enc, err := zstdEncoder()
	if err != nil {
		return nil, err
	}
	return enc.EncodeAll(raw, nil), nil
}

// decompressChunk 解压一个压缩块。
// rawLen 是块文件头记录的原始长度，调用方须先确认其取值合理：既用于预分配输出缓冲，
// 也在解压后做严格校验。内容与指纹是否一致由调用方另行校验。
func decompressChunk(comp []byte, rawLen int) ([]byte, error) {
	dec, err := zstdDecoder()
	if err != nil {
		return nil, err
	}
	out, err := dec.DecodeAll(comp, make([]byte, 0, rawLen+64))
	if err != nil {
		return nil, fmt.Errorf("storage: 解压失败: %w", err)
	}
	if len(out) != rawLen {
		return nil, fmt.Errorf("storage: 解压长度不符 want=%d got=%d", rawLen, len(out))
	}
	return out, nil
}
