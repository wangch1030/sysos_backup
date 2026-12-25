package storage

import (
	"bytes"
	"encoding/hex"
	"errors"
	"os"
	"strings"
	"testing"
)

const testPass = "正确的口令-2026"

func openEncryptedRepo(t *testing.T) *Repo {
	t.Helper()
	root := t.TempDir()
	repo, err := InitEncrypted(root, testPass)
	if err != nil {
		t.Fatalf("init encrypted: %v", err)
	}
	return repo
}

func unlockEncrypted(t *testing.T, root string) *Repo {
	t.Helper()
	cred, err := NewCredentialPassphrase(testPass)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := OpenWithCredential(root, cred)
	if err != nil {
		t.Fatalf("open encrypted: %v", err)
	}
	return repo
}

func TestEncryptedRepoRoundTrip(t *testing.T) {
	repo := openEncryptedRepo(t)
	if !repo.Encrypted() {
		t.Fatal("仓库应处于加密状态")
	}

	// 块往返 + 去重 + 零块
	for i, size := range []int{1, 700 << 10, MaxSize} {
		raw := makeData(size, "random", int64(i)+5)
		id, written, isNew, err := repo.PutChunk(raw)
		if err != nil || !isNew || written <= 0 {
			t.Fatalf("首次写入: written=%d isNew=%v err=%v", written, isNew, err)
		}
		// 加密仓库的指纹是密文指纹，不等于明文 SHA-256。
		if id == ChunkDigest(raw) {
			t.Fatal("加密仓库的指纹不应是明文哈希（会向无密钥者泄露内容寻址）")
		}
		got, err := repo.GetChunk(id)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, raw) {
			t.Fatal("读回内容与原始不一致")
		}
		if _, written, isNew, err := repo.PutChunk(raw); err != nil || isNew || written != 0 {
			t.Fatalf("重复写入应去重: isNew=%v written=%d err=%v", isNew, written, err)
		}
	}
	zeroID, _, isNew, err := repo.PutChunk(make([]byte, 1<<20))
	if err != nil || isNew || zeroID != ZeroDigest(1<<20) {
		t.Fatalf("零块应跳过: id=%s isNew=%v err=%v", zeroID, isNew, err)
	}

	// 落盘检查：块文件是 .enc，内容不含明文片段
	raw := makeData(600<<10, "text", 77)
	id, _, _, err := repo.PutChunk(raw)
	if err != nil {
		t.Fatal(err)
	}
	path := repo.chunkPath(id)
	if !strings.HasSuffix(path, ".enc") {
		t.Fatalf("加密仓库的块文件应为 .enc: %s", path)
	}
	blob, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	probe := raw[:1024]
	if bytes.Contains(blob, probe) {
		t.Fatal("密文中出现了明文片段")
	}

	// 快照往返：元数据在磁盘上不可读
	snap := &Snapshot{Version: SnapshotVersion, ID: "20261217-000000-c0de", Time: 1, Host: "h", Source: "/secret/data",
		Files: []FileEntry{{
			Path: "secret/path.txt", Size: int64(len(raw)), Mode: 0o600, ModTime: 1,
			Chunks: []ChunkRef{{Digest: id, RawLen: len(raw), CompLen: 1}},
		}}}
	if err := repo.SaveSnapshot(snap); err != nil {
		t.Fatal(err)
	}
	onDisk, err := os.ReadFile(repo.snapshotPath(snap.ID))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(repo.snapshotPath(snap.ID), ".enc") {
		t.Fatal("加密仓库的快照文件应为 .enc")
	}
	for _, s := range []string{"secret", "path.txt", "/secret/data", `"path"`} {
		if bytes.Contains(onDisk, []byte(s)) {
			t.Fatalf("快照密文中出现明文 %q", s)
		}
	}
	loaded, err := repo.LoadSnapshot(snap.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Files) != 1 || loaded.Files[0].Path != "secret/path.txt" {
		t.Fatalf("解密后的快照内容不对: %+v", loaded.Files)
	}
	if list, err := repo.ListSnapshots(); err != nil || len(list) != 1 {
		t.Fatalf("列表: %v %+v", err, list)
	}

	// verify 与 stats 在加密仓库上工作
	if res, err := repo.VerifySnapshot(snap.ID); err != nil || !res.OK() || res.Checked != 1 {
		t.Fatalf("VerifySnapshot: %v %+v", err, res)
	}
	if res, err := repo.VerifyAll(); err != nil || !res.OK() || res.Checked < 3 {
		t.Fatalf("VerifyAll: %v %+v", err, res)
	}
	st, err := repo.Stats()
	if err != nil {
		t.Fatal(err)
	}
	if st.Chunks < 3 || st.DiskBytes <= 0 {
		t.Fatalf("Stats: %+v", st)
	}
	if st.TempFiles != 0 {
		t.Fatalf("不应残留临时文件: %+v", st)
	}
}

func TestEncryptedRepoUnlock(t *testing.T) {
	root := t.TempDir()
	if _, err := InitEncrypted(root, testPass); err != nil {
		t.Fatal(err)
	}

	// 无凭据 → ErrRepoEncrypted
	if _, err := Open(root); !errors.Is(err, ErrRepoEncrypted) {
		t.Fatalf("want ErrRepoEncrypted, got %v", err)
	}
	// 错误口令 → ErrBadCredential
	wrong, _ := NewCredentialPassphrase("错误的口令-xyz")
	if _, err := OpenWithCredential(root, wrong); !errors.Is(err, ErrBadCredential) {
		t.Fatalf("want ErrBadCredential, got %v", err)
	}
	// 正确口令 → OK，并能读回数据
	repo := unlockEncrypted(t, root)
	raw := makeData(300<<10, "random", 9)
	id, _, _, err := repo.PutChunk(raw)
	if err != nil {
		t.Fatal(err)
	}

	// 导出的密钥可以独立解锁（口令丢失后的救援通道）
	keyHex, err := repo.ExportKey(credPass(t, testPass))
	if err != nil {
		t.Fatal(err)
	}
	if k, err := hex.DecodeString(keyHex); err != nil || len(k) != KeyLen {
		t.Fatalf("导出密钥应为 %d 字节 hex: %v", KeyLen, err)
	}
	credKey, err := NewCredentialKey(keyHex)
	if err != nil {
		t.Fatal(err)
	}
	repo2, err := OpenWithCredential(root, credKey)
	if err != nil {
		t.Fatalf("用导出密钥解锁失败: %v", err)
	}
	if got, err := repo2.GetChunk(id); err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("密钥解锁后读块: %v", err)
	}
	// 错误密钥
	badKey, _ := NewCredentialKey(strings.Repeat("ab", 32))
	if _, err := OpenWithCredential(root, badKey); !errors.Is(err, ErrBadCredential) {
		t.Fatalf("错误密钥应报 ErrBadCredential, got %v", err)
	}
	// 非法密钥格式
	if _, err := NewCredentialKey("xyz"); err == nil {
		t.Fatal("非法 hex 密钥应报错")
	}
}

func credPass(t *testing.T, pass string) *Credential {
	t.Helper()
	c, err := NewCredentialPassphrase(pass)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestEncryptedRepoKeyIsolation(t *testing.T) {
	// 两个仓库、同一口令：随机密钥各不相同，同一内容得到不同指纹与不同密文。
	raw := makeData(600<<10, "random", 11)
	root1, root2 := t.TempDir(), t.TempDir()
	repo1, err := InitEncrypted(root1, testPass)
	if err != nil {
		t.Fatal(err)
	}
	repo2, err := InitEncrypted(root2, testPass)
	if err != nil {
		t.Fatal(err)
	}
	id1, _, _, err := repo1.PutChunk(raw)
	if err != nil {
		t.Fatal(err)
	}
	id2, _, _, err := repo2.PutChunk(raw)
	if err != nil {
		t.Fatal(err)
	}
	if id1 == id2 {
		t.Fatal("不同仓库的密钥应独立（随机生成），指纹不应相同")
	}
	blob1, _ := os.ReadFile(repo1.chunkPath(id1))
	blob2, _ := os.ReadFile(repo2.chunkPath(id2))
	if bytes.Equal(blob1, blob2) {
		t.Fatal("不同密钥下的密文不应相同")
	}
}

func TestEncryptedRepoTamperedChunk(t *testing.T) {
	repo := openEncryptedRepo(t)
	raw := randBytes(600<<10, 13)
	id, _, _, err := repo.PutChunk(raw)
	if err != nil {
		t.Fatal(err)
	}
	path := repo.chunkPath(id)
	blob, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	blob[len(blob)-1] ^= 0xFF
	if err := os.WriteFile(path, blob, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.GetChunk(id); err == nil {
		t.Fatal("被篡改的密文应报错")
	}
	res, err := repo.VerifyAll()
	if err != nil {
		t.Fatal(err)
	}
	if res.Corrupt != 1 {
		t.Fatalf("VerifyAll 应检出 1 个损坏块, got %+v", res)
	}
}

func TestEncryptedRepoOpenChecksLayout(t *testing.T) {
	// 未加密仓库 + 凭据 → 报错（防止拿错参数）
	repo := openTestRepo(t)
	if _, err := OpenWithCredential(repo.Root(), credPass(t, testPass)); err == nil {
		t.Fatal("未加密仓库不应接受凭据")
	}
	if repo.Encrypted() {
		t.Fatal("普通仓库不应报告加密状态")
	}
	if _, err := repo.ExportKey(credPass(t, testPass)); err == nil {
		t.Fatal("未加密仓库没有可导出的密钥")
	}
}

func TestEncryptedDeterministicChunkSeal(t *testing.T) {
	key := make([]byte, KeyLen)
	for i := range key {
		key[i] = byte(i)
	}
	cc, err := newChunkCipher(key, SchemeAESGCM)
	if err != nil {
		t.Fatal(err)
	}
	raw := makeData(100<<10, "text", 15)
	id1, blob1, err := cc.sealChunk(raw)
	if err != nil {
		t.Fatal(err)
	}
	id2, blob2, err := cc.sealChunk(raw)
	if err != nil {
		t.Fatal(err)
	}
	if id1 != id2 || !bytes.Equal(blob1, blob2) {
		t.Fatal("同一 (密钥, 内容) 的加密结果必须一致（去重前提）")
	}
	got, err := cc.openChunk(id1, blob1)
	if err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("解密往返失败: %v", err)
	}
	// 换密钥 → 不同密文
	key2 := bytes.Clone(key)
	key2[0] ^= 0xFF
	cc2, err := newChunkCipher(key2, SchemeAESGCM)
	if err != nil {
		t.Fatal(err)
	}
	id3, blob3, err := cc2.sealChunk(raw)
	if err != nil {
		t.Fatal(err)
	}
	if id3 == id1 || bytes.Equal(blob2, blob3) {
		t.Fatal("不同密钥的密文不应一致")
	}
	// 用 cc2 解 cc1 的密文 → 认证失败
	if _, err := cc2.openChunk(id1, blob1); err == nil {
		t.Fatal("错误密钥解密应失败")
	}
	// 篡改密文 → 认证失败
	bad := bytes.Clone(blob1)
	bad[NonceLen+3] ^= 0x01
	if _, err := cc.openChunk(id1, bad); err == nil {
		t.Fatal("被篡改的密文应解密失败")
	}
	// 密文与指纹不符
	if _, err := cc.openChunk(ChunkDigest([]byte("其他")), blob1); err == nil {
		t.Fatal("指纹不符应失败")
	}
}

func TestCredentialValidation(t *testing.T) {
	// 最短长度按字符数计：7 个汉字（21 字节）也必须拒绝。
	if _, err := NewCredentialPassphrase("七个汉字的口令"); err == nil {
		t.Fatal("字符数不足的口令应被拒绝")
	}
	c, err := NewCredentialPassphrase(testPass)
	if err != nil || len(c.Passphrase) == 0 {
		t.Fatalf("合法口令: %v", err)
	}
	if _, err := NewCredentialKey("zz"); err == nil {
		t.Fatal("非 hex 密钥应被拒绝")
	}
	if _, err := NewCredentialKey("abcd"); err == nil {
		t.Fatal("长度不符的密钥应被拒绝")
	}
}

func TestEncryptedSnapshotOverwriteRefused(t *testing.T) {
	repo := openEncryptedRepo(t)
	s := &Snapshot{Version: SnapshotVersion, ID: "20261217-000000-aaaa", Time: 1, Tag: "original"}
	if err := repo.SaveSnapshot(s); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(repo.snapshotPath(s.ID))
	if err != nil {
		t.Fatal(err)
	}
	s.Tag = "tampered"
	if err := repo.SaveSnapshot(s); !errors.Is(err, ErrSnapshotExists) {
		t.Fatalf("want ErrSnapshotExists, got %v", err)
	}
	after, err := os.ReadFile(repo.snapshotPath(s.ID))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("已有快照被改动")
	}
}

func TestUnencryptedRepoStillWorks(t *testing.T) {
	// 兼容性：不加密的仓库保持原有行为与文件布局。
	repo := openTestRepo(t)
	raw := randBytes(600<<10, 17)
	id, written, isNew, err := repo.PutChunk(raw)
	if err != nil || !isNew || written <= 0 {
		t.Fatalf("首次写入: %v", err)
	}
	if id != ChunkDigest(raw) {
		t.Fatal("未加密仓库指纹应为明文 SHA-256")
	}
	if !strings.HasSuffix(repo.chunkPath(id), ".zst") {
		t.Fatal("未加密仓库的块文件应为 .zst")
	}
	// 磁盘上是"块头 + zstd"的可识别格式，没有 nonce 前缀。
	blob, err := os.ReadFile(repo.chunkPath(id))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := decodeChunkBlob(blob); err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("未加密块文件格式变化: %v", err)
	}
}
