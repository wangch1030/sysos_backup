package blobstore

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func openStore(t *testing.T) *Store {
	t.Helper()
	s, err := Init(filepath.Join(t.TempDir(), "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestPutGetRoundTrip(t *testing.T) {
	s := openStore(t)
	blob := bytes.Repeat([]byte("sysos_backup blob "), 1000)
	id, written, isNew, err := s.Put(blob)
	if err != nil || !isNew || written != int64(len(blob)) {
		t.Fatalf("首次写入: %d %v %v", written, isNew, err)
	}
	if got, err := s.Get(id); err != nil || !bytes.Equal(got, blob) {
		t.Fatalf("读回不一致: %v", err)
	}
	// 去重
	id2, written2, isNew2, err := s.Put(blob)
	if err != nil || isNew2 || written2 != 0 || id2 != id {
		t.Fatalf("重复写入应去重: %s %d %v %v", id2, written2, isNew2, err)
	}
	// Stat
	exists, size, err := s.Stat(id)
	if err != nil || !exists || size != int64(len(blob)) {
		t.Fatalf("Stat: %v %d %v", exists, size, err)
	}
}

func TestConcurrentPutSameBlob(t *testing.T) {
	s := openStore(t)
	blob := bytes.Repeat([]byte{7}, 4096)
	var newCount int32
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, isNew, err := s.Put(blob)
			if err != nil {
				t.Error(err)
				return
			}
			if isNew {
				newCount++
			}
		}()
	}
	wg.Wait()
	if newCount != 1 {
		t.Fatalf("并发写同一 blob 应恰好记一次新写入, got %d", newCount)
	}
}

func TestCorruptedBlobDetected(t *testing.T) {
	s := openStore(t)
	blob := bytes.Repeat([]byte("x"), 1024)
	id, _, _, err := s.Put(blob)
	if err != nil {
		t.Fatal(err)
	}
	path := s.blobPath(id)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	b[len(b)-1] ^= 0xFF
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(id); err == nil {
		t.Fatal("损坏 blob 应报错")
	}
}

func TestMissingBlob(t *testing.T) {
	s := openStore(t)
	id := Digest([]byte("never stored"))
	if _, err := s.Get(id); !errors.Is(err, ErrBlobNotFound) {
		t.Fatalf("want ErrBlobNotFound, got %v", err)
	}
}

func TestInvalidDigest(t *testing.T) {
	s := openStore(t)
	for _, d := range []string{"", "abc", "../x", strings.Repeat("z", 64), strings.ToUpper(Digest([]byte("x")))} {
		if _, _, err := s.Stat(d); err == nil {
			t.Errorf("非法指纹 %q 应报错", d)
		}
	}
}
