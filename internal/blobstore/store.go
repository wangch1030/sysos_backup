// Package blobstore 服务端的"不透明块"存储。
//
// agent 已在本地完成压缩与加密（E2E），上传的 blob 对服务端是密文：
// blobstore 只按 SHA-256 指纹存字节、去重，不做任何解释。
// 写入沿用"临时文件 → fsync → rename"与分片锁，语义与 storage.Repo 一致。
package blobstore

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

// ErrBlobNotFound 块不存在。
var ErrBlobNotFound = errors.New("blobstore: 块不存在")

// Store 按内容指纹存储不透明字节块。
type Store struct {
	root string

	mu      sync.Mutex
	locks   [64]sync.Mutex // 按指纹分片的写入锁：检查存在与落盘必须原子
	touched map[string]struct{}
}

// Init 在 root 创建或打开 blob 存储。
func Init(root string) (*Store, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(root); err != nil {
		if err := os.MkdirAll(filepath.Join(root, "data"), 0o755); err != nil {
			return nil, err
		}
	}
	return &Store{root: root, touched: map[string]struct{}{}}, nil
}

// Root 返回存储根目录。
func (s *Store) Root() string { return s.root }

func (s *Store) blobPath(digest string) string {
	return filepath.Join(s.root, "data", digest[:2], digest[2:4], digest+".bin")
}

// Digest 计算内容的指纹（SHA-256 hex）。
func Digest(blob []byte) string {
	h := sha256.Sum256(blob)
	return hex.EncodeToString(h[:])
}

// Stat 查询块是否存在及大小。
func (s *Store) Stat(digest string) (bool, int64, error) {
	if len(digest) != 64 || strings.IndexFunc(digest, func(r rune) bool {
		return !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f'))
	}) >= 0 {
		return false, 0, fmt.Errorf("blobstore: 非法指纹 %.64q", digest)
	}
	fi, err := os.Stat(s.blobPath(digest))
	if os.IsNotExist(err) {
		return false, 0, nil
	}
	if err != nil {
		return false, 0, err
	}
	return true, fi.Size(), nil
}

// Put 存一个块（内容寻址去重）。返回指纹、落盘字节数（已存在时为 0）、是否新写入。
func (s *Store) Put(blob []byte) (string, int64, bool, error) {
	id := Digest(blob)
	exists, _, err := s.Stat(id)
	if err != nil {
		return "", 0, false, err
	}
	if exists {
		return id, 0, false, nil
	}
	path := s.blobPath(id)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", 0, false, err
	}

	stripe := &s.locks[int(crc32.ChecksumIEEE([]byte(id)))%len(s.locks)]
	stripe.Lock()
	defer stripe.Unlock()
	if exists, _, err = s.Stat(id); err != nil || exists {
		return id, 0, false, err
	}
	if err := writeFileAtomic(dir, filepath.Base(path), blob); err != nil {
		if exists, _, _ := s.Stat(id); exists {
			return id, 0, false, nil
		}
		return "", 0, false, err
	}
	s.mu.Lock()
	s.touched[dir] = struct{}{}
	s.mu.Unlock()
	return id, int64(len(blob)), true, nil
}

// Get 读一个块并校验指纹。
func (s *Store) Get(digest string) ([]byte, error) {
	exists, _, err := s.Stat(digest)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("blobstore: %w %s", ErrBlobNotFound, digest[:8])
	}
	blob, err := os.ReadFile(s.blobPath(digest))
	if err != nil {
		return nil, err
	}
	if Digest(blob) != digest {
		return nil, fmt.Errorf("blobstore: 块校验失败（内容与指纹不符） %s", digest[:8])
	}
	return blob, nil
}

// Sync 持久化已 rename 的目录项（POSIX）。
func (s *Store) Sync() error {
	s.mu.Lock()
	dirs := s.touched
	s.touched = map[string]struct{}{}
	s.mu.Unlock()
	var firstErr error
	for dir := range dirs {
		if err := syncDir(dir); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func writeFileAtomic(dir, name string, data []byte) error {
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, filepath.Join(dir, name))
}

func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil // Windows 目录不支持 fsync（NTFS 日志保证元数据一致性）
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
