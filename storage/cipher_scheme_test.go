package storage

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestChachaSchemeRoundTrip 验证 ChaCha20-Poly1305 仓库的完整语义：
// 块往返、去重（同内容同指纹）、篡改检出、快照文档往返、错误口令拒绝。
func TestChachaSchemeRoundTrip(t *testing.T) {
	dir := t.TempDir()
	repo, err := InitEncryptedWithScheme(dir, "chacha-pass-phrase", SchemeChacha20)
	if err != nil {
		t.Fatal(err)
	}
	if repo.CryptoScheme() != SchemeChacha20 {
		t.Fatalf("算法应为 chacha20: %q", repo.CryptoScheme())
	}

	raw := bytes.Repeat([]byte("x"), 5000)
	id, _, isNew, err := repo.PutChunk(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !isNew {
		t.Fatal("首写应为新块")
	}
	got, err := repo.GetChunk(id)
	if err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("块往返失败: %v", err)
	}

	// 去重：同内容 → 同指纹、非新写
	id2, _, isNew2, err := repo.PutChunk(raw)
	if err != nil || id2 != id || isNew2 {
		t.Fatalf("去重语义破坏: id2=%s isNew=%v err=%v", id2, isNew2, err)
	}

	// 篡改检出
	blob, err := os.ReadFile(chunkPathForTest(t, repo, id))
	if err != nil {
		t.Fatal(err)
	}
	blob[len(blob)/2] ^= 0xFF
	if err := os.WriteFile(chunkPathForTest(t, repo, id), blob, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.GetChunk(id); err == nil {
		t.Fatal("篡改块应被检出")
	}

	// 快照文档往返（整体加密）
	snap := &Snapshot{
		Version: SnapshotVersion, ID: "20261225-120000-cc01",
		Time: time.Now().UnixNano(), Host: "h", Source: "/src",
		Files: []FileEntry{{Path: "a.txt", Size: 5000, Mode: 0o644, ModTime: time.Now().UnixNano(),
			Chunks: []ChunkRef{{Digest: id, RawLen: 5000}}}},
	}
	if err := repo.SaveSnapshot(snap); err != nil {
		t.Fatal(err)
	}
	loaded, err := repo.LoadSnapshot(snap.ID)
	if err != nil || loaded.ID != snap.ID || len(loaded.Files) != 1 {
		t.Fatalf("快照往返失败: %v %+v", err, loaded)
	}

	// 错误口令拒绝
	wrong, _ := NewCredentialPassphrase("wrong-pass-phrase")
	if _, err := OpenWithCredential(dir, wrong); !errors.Is(err, ErrBadCredential) {
		t.Fatalf("错误口令应被拒绝: %v", err)
	}
}

// TestAesSchemeUnchanged 验证默认算法仓库仍按 aes-256-gcm 工作（回归）。
func TestAesSchemeUnchanged(t *testing.T) {
	dir := t.TempDir()
	repo, err := InitEncryptedWithScheme(dir, "aes-pass-phrase", "")
	if err != nil {
		t.Fatal(err)
	}
	if repo.CryptoScheme() != SchemeAESGCM {
		t.Fatalf("空算法应归一为默认: %q", repo.CryptoScheme())
	}
	id, _, _, err := repo.PutChunk([]byte("aes-data"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.GetChunk(id); err != nil {
		t.Fatal(err)
	}
}

// TestChangePassphrase 验证改口令：旧口令失效、新口令可用、
// 数据与仓库密钥不变（ExportKey 前后一致）、算法不变。
func TestChangePassphrase(t *testing.T) {
	dir := t.TempDir()
	repo, err := InitEncryptedWithScheme(dir, "old-pass-phrase", SchemeChacha20)
	if err != nil {
		t.Fatal(err)
	}
	raw := bytes.Repeat([]byte("k"), 3000)
	id, _, _, err := repo.PutChunk(raw)
	if err != nil {
		t.Fatal(err)
	}
	oldKey, err := repo.ExportKey(mustCred(t, "old-pass-phrase"))
	if err != nil {
		t.Fatal(err)
	}

	if err := repo.ChangePassphrase("new-pass-phrase"); err != nil {
		t.Fatal(err)
	}

	// 数据仍在、密钥未变
	got, err := repo.GetChunk(id)
	if err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("改口令后数据应完好: %v", err)
	}
	newKey, err := repo.ExportKey(mustCred(t, "new-pass-phrase"))
	if err != nil {
		t.Fatal(err)
	}
	if oldKey != newKey {
		t.Fatal("仓库密钥不应因改口令而变")
	}

	// 重新打开：旧口令失败、新口令成功
	if _, err := OpenWithCredential(dir, mustCred(t, "old-pass-phrase")); !errors.Is(err, ErrBadCredential) {
		t.Fatalf("旧口令应立即失效: %v", err)
	}
	repo2, err := OpenWithCredential(dir, mustCred(t, "new-pass-phrase"))
	if err != nil {
		t.Fatal(err)
	}
	if repo2.CryptoScheme() != SchemeChacha20 {
		t.Fatal("算法不应因改口令而变")
	}

	// 过短新口令被拒
	if err := repo2.ChangePassphrase("short"); err == nil {
		t.Fatal("过短新口令应被拒绝")
	}
	// VerifyPassphrase
	ok, err := repo2.VerifyPassphrase("new-pass-phrase")
	if err != nil || !ok {
		t.Fatalf("VerifyPassphrase 应通过: %v %v", ok, err)
	}
	ok, _ = repo2.VerifyPassphrase("nope-nope-nope")
	if ok {
		t.Fatal("错误口令应判否")
	}
}

// TestInvalidScheme 非法算法名被拒。
func TestInvalidScheme(t *testing.T) {
	dir := t.TempDir()
	if _, err := InitEncryptedWithScheme(dir, "pass-phrase-123", "rot13"); err == nil {
		t.Fatal("非法算法应报错")
	}
	if ValidScheme("aes-256-gcm") != true || ValidScheme("chacha20-poly1305") != true || ValidScheme("x") != false {
		t.Fatal("ValidScheme 判定不对")
	}
}

func mustCred(t *testing.T, pass string) *Credential {
	t.Helper()
	cred, err := NewCredentialPassphrase(pass)
	if err != nil {
		t.Fatal(err)
	}
	return cred
}

func chunkPathForTest(t *testing.T, r *Repo, digest string) string {
	t.Helper()
	return filepath.Join(r.root, "data", digest[:2], digest[2:4], digest+r.chunkExt())
}
