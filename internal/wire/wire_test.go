package wire

import (
	"bytes"
	"testing"
)

func TestControlFrameRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	want := &Control{Op: "hello", Host: "h1", OK: true, Session: "h1"}
	if err := WriteControl(&buf, want); err != nil {
		t.Fatal(err)
	}
	got, err := ReadControl(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if got.Op != want.Op || got.Host != want.Host || !got.OK || got.Session != want.Session {
		t.Fatalf("往返不一致: %+v", got)
	}
}

func TestChunkFrameRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	blob := bytes.Repeat([]byte{0xAB}, 1024*1024)
	digest := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if err := WriteChunk(&buf, digest, blob); err != nil {
		t.Fatal(err)
	}
	gotDigest, gotBlob, err := ReadChunk(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if gotDigest != digest || !bytes.Equal(gotBlob, blob) {
		t.Fatal("块帧往返不一致")
	}
}

func TestFrameInterleaved(t *testing.T) {
	// 控制帧与块帧交错收发
	var buf bytes.Buffer
	if err := WriteControl(&buf, &Control{Op: "hello"}); err != nil {
		t.Fatal(err)
	}
	if err := WriteChunk(&buf, "aa", []byte{1, 2, 3}); err != nil {
		t.Fatal(err)
	}
	if err := WriteControl(&buf, &Control{Op: "begin", Tag: "t"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadControl(&buf); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadChunk(&buf); err != nil {
		t.Fatal(err)
	}
	c, err := ReadControl(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if c.Tag != "t" {
		t.Fatalf("第三个控制帧内容错: %+v", c)
	}
}

func TestOversizedFrameRejected(t *testing.T) {
	// 手工构造声明超大长度的帧头
	var buf bytes.Buffer
	var l [4]byte
	l[0] = 0xFF
	l[1] = 0xFF
	l[2] = 0xFF
	l[3] = 0xF0 // > MaxFrameLen
	buf.Write(l[:])
	buf.WriteByte(TagControl)
	if _, _, err := ReadFrame(&buf); err == nil {
		t.Fatal("超大帧应被拒绝")
	}
}

func TestTruncatedFrameRejected(t *testing.T) {
	var buf bytes.Buffer
	buf.Write([]byte{TagChunk, 0, 0, 1, 0, 0x61, 0x62}) // 声明长度但数据不全
	if _, err := ReadControl(&buf); err == nil {
		t.Fatal("截断帧应报错")
	}
}

func TestChunkDigestLengthGuard(t *testing.T) {
	// 指纹长度字段超界
	var buf bytes.Buffer
	buf.Write([]byte{TagChunk, 0, 0, 0, 10, 0x00})
	if _, _, err := ReadChunk(&buf); err == nil {
		t.Fatal("非法指纹长度应报错")
	}
}
