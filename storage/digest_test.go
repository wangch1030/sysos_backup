package storage

import (
	"errors"
	"strings"
	"testing"
)

func TestZeroDigest(t *testing.T) {
	for _, n := range []int{1, 4096, MaxSize, 999999999} {
		d := ZeroDigest(n)
		if !IsZeroDigest(d) {
			t.Fatalf("零块指纹 %q 未被识别", d)
		}
		got, err := ZeroRawLen(d)
		if err != nil || got != n {
			t.Fatalf("ZeroRawLen(%q)=%d,%v want %d", d, got, err, n)
		}
		if !ValidDigest(d) {
			t.Fatalf("合法零块指纹 %q 未通过校验", d)
		}
	}
	// SHA-256 指纹只含十六进制字符，不可能以 "zero-" 开头，两种指纹不会冲突。
	for seed := int64(1); seed < 200; seed++ {
		if IsZeroDigest(ChunkDigest(randBytes(64, seed))) {
			t.Fatal("SHA-256 指纹被误判为零块指纹")
		}
	}
}

func TestValidDigest(t *testing.T) {
	good := ChunkDigest(randBytes(100, 1))

	// 把首个字符换成一个确定的非法十六进制字符。
	tampered := []byte(good)
	if tampered[0] == 'g' {
		tampered[0] = 'h'
	} else {
		tampered[0] = 'g'
	}

	valid := []string{good, "zero-1", "zero-999999999"}
	invalid := []string{
		"", "abc", good[:63], good + "0",
		"zero-", "zero-0", "zero-01", "zero-+5", "zero-1a",
		"zero-1000000000", "zero-99999999999999999999", // 超 1GB：防止畸形元数据触发超大分配
		"ZERO-5", "zero-5\x00",
		// 指纹规范化为小写十六进制，同一内容不能有两种合法写法
		"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		strings.ToUpper(good),
		string(tampered),
	}
	for _, d := range valid {
		if !ValidDigest(d) {
			t.Errorf("合法指纹被拒绝: %q", d)
		}
	}
	for _, d := range invalid {
		if ValidDigest(d) {
			t.Errorf("非法指纹被接受: %q", d)
		}
	}
}

func TestZeroRawLenRejectsMalformed(t *testing.T) {
	bad := []string{"zero-", "zero-0", "zero-01", "zero-1000000000", "zero-99999999999999999999", "zero-x", "abc", ""}
	for _, d := range bad {
		if _, err := ZeroRawLen(d); !errors.Is(err, ErrBadDigest) {
			t.Errorf("ZeroRawLen(%q) 应返回 ErrBadDigest, got %v", d, err)
		}
	}
}
