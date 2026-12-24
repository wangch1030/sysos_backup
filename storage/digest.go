package storage

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
)

// ErrBadDigest 非法指纹。
var ErrBadDigest = errors.New("storage: 非法指纹")

// digestHexLen 是 SHA-256 十六进制指纹的长度。
const digestHexLen = 64

const zeroPrefix = "zero-"

// ChunkDigest 计算块的 SHA-256 指纹（64 位小写十六进制）。
func ChunkDigest(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// ValidDigest 报告 digest 是否为合法的块指纹：SHA-256 十六进制，或带合法长度的零块指纹。
// 所有来自外部输入（快照文件、网络）的指纹在使用前都必须经过校验。
func ValidDigest(digest string) bool {
	if IsZeroDigest(digest) {
		_, err := ZeroRawLen(digest)
		return err == nil
	}
	if len(digest) != digestHexLen {
		return false
	}
	for i := 0; i < digestHexLen; i++ {
		c := digest[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// IsZero reports whether data 全为零字节。
func IsZero(data []byte) bool {
	for len(data) >= 8 {
		if binary.LittleEndian.Uint64(data) != 0 {
			return false
		}
		data = data[8:]
	}
	for _, b := range data {
		if b != 0 {
			return false
		}
	}
	return true
}

// ZeroDigest 返回零块的特殊指纹（"zero-<原始长度>"）。零块不落盘、不传输。
func ZeroDigest(rawLen int) string {
	return zeroPrefix + strconv.Itoa(rawLen)
}

// IsZeroDigest 判断指纹是否为零块指纹（不校验长度部分是否合法）。
func IsZeroDigest(digest string) bool {
	return strings.HasPrefix(digest, zeroPrefix)
}

// ZeroRawLen 从零块指纹解析原始长度。
func ZeroRawLen(digest string) (int, error) {
	if !IsZeroDigest(digest) {
		return 0, ErrBadDigest
	}
	digits := digest[len(zeroPrefix):]
	// 至多 9 位、全部为数字且不以 0 开头：排除空串与前导零，同时把长度限定在 1GB 以内，
	// 防止被篡改的快照元数据触发超大内存分配。
	if len(digits) == 0 || len(digits) > 9 || digits[0] == '0' {
		return 0, ErrBadDigest
	}
	n := 0
	for i := 0; i < len(digits); i++ {
		c := digits[i]
		if c < '0' || c > '9' {
			return 0, ErrBadDigest
		}
		n = n*10 + int(c-'0')
	}
	return n, nil
}
