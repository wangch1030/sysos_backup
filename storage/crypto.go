package storage

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"unicode/utf8"

	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/scrypt"
)

// 静态加密（数据落盘前加密）的密钥与封装。
//
// 设计（repokey 模式，与 Borg/restic 的公开设计同类）：
//   - 仓库密钥：32 字节随机数，是一切加解密的根；
//   - 口令不直接做密钥，而是经 scrypt 派生"口令密钥"，用它包裹（加密）仓库密钥
//     存进 config.json。GCM 认证标签天然校验口令正误；
//   - 块的 nonce 由 HMAC(仓库密钥, 明文指纹) 派生（合成 IV 构造）：
//     同一明文 → 同一 nonce → 同一密文 → 同一密文指纹，去重得以保留；
//     攻击者没有密钥就无法对任意内容计算指纹，也无法通过文件名确认某个
//     已知内容是否在仓库中（确认攻击）；
//   - 快照元数据整体加密（随机 nonce）：路径、权限、零块分布等不落明文。
//
// 已知泄露面（有意取舍，见 docs/design.md）：仓库布局、块数量、压缩后大小、
// 快照时间。加密仓库在创建时决定，不做明文仓库的加密迁移。

const (
	// KeyLen 是仓库密钥长度（两种算法都用 256 位密钥）。
	KeyLen = 32

	// SaltLen 是 scrypt 盐的长度。
	SaltLen = 32

	// NonceLen 是 AEAD nonce 长度（AES-GCM 与 ChaCha20-Poly1305 都是 12 字节）。
	NonceLen = 12

	// MinPassphraseLen 是口令的最短长度。
	MinPassphraseLen = 8

	// chunkNonceDomain 是块 nonce 派生的域分隔符。
	chunkNonceDomain = "sysos_backup/chunk-nonce/v1"

	// SchemeAESGCM 是默认加密算法（AES-256-GCM，硬件加速普及）。
	SchemeAESGCM = "aes-256-gcm"

	// SchemeChacha20 是备选算法（ChaCha20-Poly1305，无 AES-NI 的设备上更快）。
	SchemeChacha20 = "chacha20-poly1305"
)

// ValidScheme 报告加密算法名是否受支持（空串按默认 aes-256-gcm 处理）。
func ValidScheme(scheme string) bool {
	switch scheme {
	case "", SchemeAESGCM, SchemeChacha20:
		return true
	}
	return false
}

// normalizeScheme 把空串归一为默认算法。
func normalizeScheme(scheme string) string {
	if scheme == "" {
		return SchemeAESGCM
	}
	return scheme
}

// newAEAD 按算法构造 AEAD。两种算法的密钥都是 32 字节、nonce 都是 12 字节，
// 密文格式一致（nonce||ciphertext||tag），仅底层原语不同。
func newAEAD(key []byte, scheme string) (cipher.AEAD, error) {
	switch normalizeScheme(scheme) {
	case SchemeAESGCM:
		block, err := aes.NewCipher(key)
		if err != nil {
			return nil, err
		}
		return cipher.NewGCM(block)
	case SchemeChacha20:
		return chacha20poly1305.New(key)
	default:
		return nil, fmt.Errorf("storage: 不支持的加密算法 %q", scheme)
	}
}

// ErrBadCredential 口令错误或密钥不符。
var ErrBadCredential = errors.New("storage: 口令错误或密钥不符，无法解锁仓库")

// KDFParams 是 scrypt 的成本参数。
type KDFParams struct {
	N int `json:"n"`
	R int `json:"r"`
	P int `json:"p"`
}

// CryptoConfig 是 config.json 中的加密配置；普通仓库无此字段。
type CryptoConfig struct {
	// Scheme 是加密算法："aes-256-gcm"（默认/历史值，空串同义）或
	// "chacha20-poly1305"。创建仓库时由 -cipher 决定，之后不可变。
	Scheme     string    `json:"scheme"`
	KDF        string    `json:"kdf"`         // 固定 "scrypt"
	KDFParams  KDFParams `json:"kdf_params"`  // n=32768, r=8, p=1（约 32MiB 内存）
	Salt       string    `json:"salt"`        // hex
	WrappedKey string    `json:"wrapped_key"` // hex：口令密钥包裹的仓库密钥（nonce||密文）
	KeyCheck   string    `json:"key_check"`   // hex：仓库密钥自包裹的校验串，用于校验凭据（含原始密钥）
}

// keyCheckPlain 是 KeyCheck 的明文内容。
var keyCheckPlain = []byte("sysos_backup/key-check/v1")

// Credential 解锁仓库的凭据：口令（走 KDF）或导出的原始密钥（二选一）。
type Credential struct {
	Passphrase []byte
	RawKey     []byte
}

// NewCredentialPassphrase 用口令构造凭据。最短长度按字符数计（中文口令同样适用）。
func NewCredentialPassphrase(passphrase string) (*Credential, error) {
	if utf8.RuneCountInString(passphrase) < MinPassphraseLen {
		return nil, fmt.Errorf("storage: 口令至少 %d 个字符", MinPassphraseLen)
	}
	return &Credential{Passphrase: []byte(passphrase)}, nil
}

// NewCredentialKey 用导出的原始密钥（hex）构造凭据。
func NewCredentialKey(hexKey string) (*Credential, error) {
	key, err := hex.DecodeString(hexKey)
	if err != nil || len(key) != KeyLen {
		return nil, fmt.Errorf("storage: 密钥须为 %d 字节的 hex 编码（%d 字节）", KeyLen, KeyLen)
	}
	return &Credential{RawKey: key}, nil
}

// newCryptoConfig 生成新的加密配置：随机仓库密钥 + 随机盐，口令包裹入库。
// scheme 选择加密算法（空串 = 默认 aes-256-gcm）。返回配置与仓库密钥。
func newCryptoConfig(passphrase []byte, scheme string) (*CryptoConfig, []byte, error) {
	scheme = normalizeScheme(scheme)
	if _, err := newAEAD(make([]byte, KeyLen), scheme); err != nil {
		return nil, nil, err // 算法名合法性（用零密钥探测构造）
	}
	key := make([]byte, KeyLen)
	if _, err := rand.Read(key); err != nil {
		return nil, nil, err
	}
	salt := make([]byte, SaltLen)
	if _, err := rand.Read(salt); err != nil {
		return nil, nil, err
	}
	params := KDFParams{N: 32768, R: 8, P: 1}
	kdfKey, err := scrypt.Key(passphrase, salt, params.N, params.R, params.P, KeyLen)
	if err != nil {
		return nil, nil, err
	}
	wrapped, err := sealRandom(kdfKey, key, scheme)
	if err != nil {
		return nil, nil, err
	}
	keyCheck, err := sealRandom(key, keyCheckPlain, scheme)
	if err != nil {
		return nil, nil, err
	}
	cfg := &CryptoConfig{
		Scheme:     scheme,
		KDF:        "scrypt",
		KDFParams:  params,
		Salt:       hex.EncodeToString(salt),
		WrappedKey: hex.EncodeToString(wrapped),
		KeyCheck:   hex.EncodeToString(keyCheck),
	}
	return cfg, key, nil
}

// unlockKey 按凭据取出仓库密钥：原始密钥直接用；口令经 KDF 解开被包裹的密钥。
// 无论哪条路径，都必须先用候选密钥解开 KeyCheck，凭据错误在这里就被拒绝，
// 而不是留到后续读写时才以"解密失败"的形式冒出来。
func unlockKey(cfg *CryptoConfig, cred *Credential) ([]byte, error) {
	if !ValidScheme(cfg.Scheme) || cfg.KDF != "scrypt" {
		return nil, fmt.Errorf("storage: 不支持的加密配置 scheme=%s kdf=%s", cfg.Scheme, cfg.KDF)
	}
	scheme := normalizeScheme(cfg.Scheme)
	if cfg.KeyCheck == "" {
		return nil, fmt.Errorf("storage: config.json 缺少 key_check")
	}
	var key []byte
	switch {
	case len(cred.RawKey) > 0:
		if len(cred.RawKey) != KeyLen {
			return nil, fmt.Errorf("storage: 密钥须为 %d 字节", KeyLen)
		}
		key = cred.RawKey
	default:
		salt, err := hex.DecodeString(cfg.Salt)
		if err != nil || len(salt) != SaltLen {
			return nil, fmt.Errorf("storage: config.json 的 salt 非法")
		}
		wrapped, err := hex.DecodeString(cfg.WrappedKey)
		if err != nil {
			return nil, fmt.Errorf("storage: config.json 的 wrapped_key 非法")
		}
		kdfKey, err := scrypt.Key(cred.Passphrase, salt,
			cfg.KDFParams.N, cfg.KDFParams.R, cfg.KDFParams.P, KeyLen)
		if err != nil {
			return nil, err
		}
		if key, err = openRandom(kdfKey, wrapped, scheme); err != nil {
			return nil, ErrBadCredential
		}
	}
	// 校验候选密钥确实是这把仓库的密钥。
	check, err := hex.DecodeString(cfg.KeyCheck)
	if err != nil {
		return nil, fmt.Errorf("storage: config.json 的 key_check 非法")
	}
	if plain, err := openRandom(key, check, scheme); err != nil || !bytes.Equal(plain, keyCheckPlain) {
		return nil, ErrBadCredential
	}
	return key, nil
}

// chunkCipher 对块与文档做加解密。
// AEAD 实例可安全并发使用（两种算法皆是）；hmac.Hash 不是，使用前 clone。
type chunkCipher struct {
	aead   cipher.AEAD
	key    []byte
	scheme string
}

func newChunkCipher(key []byte, scheme string) (*chunkCipher, error) {
	aead, err := newAEAD(key, scheme)
	if err != nil {
		return nil, err
	}
	return &chunkCipher{aead: aead, key: key, scheme: normalizeScheme(scheme)}, nil
}

// chunkNonce 由明文指纹派生块的 nonce（合成 IV）：同一明文永远得到同一 nonce，
// 不同明文得到不同 nonce（SHA-256 碰撞除外，可忽略）。
func (c *chunkCipher) chunkNonce(plainDigest [sha256.Size]byte) []byte {
	m := hmac.New(sha256.New, c.key)
	m.Write([]byte(chunkNonceDomain))
	m.Write(plainDigest[:])
	return m.Sum(nil)[:NonceLen]
}

// sealChunk 加密一个原始块，返回密文指纹与落盘内容（nonce||密文）。
// 密文内容 = nonce || AEAD( 8字节LE原始长度 || zstd(raw) )；
// 指纹 = SHA-256(nonce||密文)。同一 (密钥, 内容) 的结果完全一致，去重得以保留。
func (c *chunkCipher) sealChunk(raw []byte) (id string, blob []byte, err error) {
	comp, err := compressChunk(raw)
	if err != nil {
		return "", nil, err
	}
	plain := make([]byte, chunkHeaderLen+len(comp))
	binary.LittleEndian.PutUint64(plain[:chunkHeaderLen], uint64(len(raw)))
	copy(plain[chunkHeaderLen:], comp)

	digest := sha256.Sum256(raw)
	nonce := c.chunkNonce(digest)
	sealed := c.aead.Seal(nil, nonce, plain, nil)

	blob = make([]byte, 0, NonceLen+len(sealed))
	blob = append(blob, nonce...)
	blob = append(blob, sealed...)
	id = ChunkDigest(blob)
	return id, blob, nil
}

// openChunk 解密一个块文件内容并校验：密文指纹一致、GCM 认证通过、
// 原始长度合理、解压长度相符。任何一环失败都视为损坏。
func (c *chunkCipher) openChunk(id string, blob []byte) ([]byte, error) {
	if len(blob) < NonceLen+chunkHeaderLen+c.aead.Overhead() {
		return nil, errors.New("文件过短")
	}
	if ChunkDigest(blob) != id {
		return nil, errors.New("内容与指纹不符")
	}
	plain, err := c.aead.Open(nil, blob[:NonceLen], blob[NonceLen:], nil)
	if err != nil {
		return nil, fmt.Errorf("解密失败（损坏或密钥不符）: %w", err)
	}
	if len(plain) < chunkHeaderLen {
		return nil, errors.New("明文过短")
	}
	u := binary.LittleEndian.Uint64(plain[:chunkHeaderLen])
	if u == 0 || u > maxChunkSize {
		return nil, fmt.Errorf("块头非法 rawLen=%d", u)
	}
	return decompressChunk(plain[chunkHeaderLen:], int(u))
}

// sealDoc 加密一段文档（快照元数据、密钥包裹），随机 nonce，返回 nonce||密文。
func sealDoc(key, plaintext []byte, scheme string) ([]byte, error) {
	return sealRandom(key, plaintext, scheme)
}

// openDoc 解密 sealDoc 的输出。
func openDoc(key, blob []byte, scheme string) ([]byte, error) {
	return openRandom(key, blob, scheme)
}

func sealRandom(key, plaintext []byte, scheme string) ([]byte, error) {
	cc, err := newChunkCipher(key, scheme)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, NonceLen)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	sealed := cc.aead.Seal(nil, nonce, plaintext, nil)
	blob := make([]byte, 0, NonceLen+len(sealed))
	blob = append(blob, nonce...)
	blob = append(blob, sealed...)
	return blob, nil
}

func openRandom(key, blob []byte, scheme string) ([]byte, error) {
	cc, err := newChunkCipher(key, scheme)
	if err != nil {
		return nil, err
	}
	if len(blob) < NonceLen+cc.aead.Overhead() {
		return nil, errors.New("数据过短")
	}
	return cc.aead.Open(nil, blob[:NonceLen], blob[NonceLen:], nil)
}
