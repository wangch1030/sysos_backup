package storage

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/scrypt"
)

const (
	// repoVersion 是仓库布局版本（写入 config.json）。
	repoVersion = 1

	// maxChunkSize 是仓库接受的块原始长度上限。文件分块的硬上限是 MaxSize（2MiB），
	// 这里留出余量给后续的镜像备份固定块。
	maxChunkSize = 8 << 20

	// chunkHeaderLen 是块文件头的长度：8 字节小端 rawLen。
	chunkHeaderLen = 8
)

// 块文件格式（未加密仓库）：8 字节小端 rawLen + zstd 压缩数据，文件名 <sha256hex>.zst。
// 块文件格式（加密仓库）：12 字节 nonce + AES-256-GCM(8 字节 rawLen + zstd 数据)，
// 文件名 <sha256(密文)hex>.enc。加密设计见 crypto.go 与 docs/design.md。

// Config 仓库配置。
type Config struct {
	Version   int           `json:"version"`
	ChunkAvg  int           `json:"chunk_avg"`
	Compress  string        `json:"compress"`
	CreatedAt int64         `json:"created_at"`
	Crypto    *CryptoConfig `json:"crypto,omitempty"` // 存在即静态加密仓库
}

// ErrRepoEncrypted 仓库已启用加密，需要凭据解锁。
var ErrRepoEncrypted = errors.New("storage: 仓库已启用加密，需用口令或密钥解锁（--pass-file / --key-file）")

// Repo 内容寻址备份仓库。可被多个 goroutine 同时使用。
//
// 目录布局（v0.1：一块一文件；pack 打包合并是后续里程碑）：
//
//	<root>/
//	  config.json                       仓库配置
//	  data/<2hex>/<2hex>/<sha256>.zst    分片存储的压缩块
//	  snapshots/<id>.json                快照（恢复点）元数据
//
// 所有写入都遵循"临时文件 → fsync → rename"，任意时刻断电都不会留下半截文件。
// 块文件 rename 之后，还需调用 Sync 持久化目录项，再保存引用这些块的快照。
type Repo struct {
	root string
	cfg  Config
	key  []byte // 加密仓库的仓库密钥；未加密仓库为 nil

	// encrypted/scheme 是打开时确定的不可变快照：加密热路径（块后缀、
	// 加解密算法）读它们而不是 r.cfg，避免与 ChangePassphrase 的
	// config 更新产生数据竞争。
	encrypted bool
	scheme    string // 归一化后的加密算法名（未加密为空）

	// putLocks 按指纹前两位（16×16）分片。"检查是否已存在"与"落盘"必须在同一把锁内完成，
	// 否则并发写入同一块时双方都会认为自己写入了新块。
	putLocks [256]sync.Mutex

	mu      sync.Mutex
	touched map[string]struct{} // 自上次 Sync 以来有文件 rename 落盘的目录
}

// Encrypted 报告仓库是否启用静态加密。
func (r *Repo) Encrypted() bool { return r.encrypted }

// CryptoScheme 返回加密算法名（未加密仓库返回空串）。
func (r *Repo) CryptoScheme() string { return r.scheme }

// cipherScheme 供文档/块加解密使用（未加密仓库不会走到）。
func (r *Repo) cipherScheme() string { return r.scheme }

// ErrRepoNotInit 仓库未初始化。
var ErrRepoNotInit = errors.New("storage: 仓库未初始化或已损坏（缺少 config.json）")

// Init 在 root 创建新仓库（不加密）；已存在 config.json 时报错。
func Init(root string) (*Repo, error) {
	return initRepo(root, nil, nil)
}

// InitEncrypted 在 root 创建启用静态加密的仓库（默认算法 AES-256-GCM）：
// 生成随机仓库密钥，用口令（经 scrypt）包裹后写入 config.json（repokey 模式）。
// 口令丢失即数据不可恢复，务必离线备份口令或用 ExportKey 导出密钥。
func InitEncrypted(root string, passphrase string) (*Repo, error) {
	return InitEncryptedWithScheme(root, passphrase, SchemeAESGCM)
}

// InitEncryptedWithScheme 创建加密仓库并选择算法：
// SchemeAESGCM（默认）或 SchemeChacha20。算法在创建时决定，之后不可变
// （换算法 = 新建仓库迁移，不做明文/密文仓库的在线转换）。
func InitEncryptedWithScheme(root string, passphrase string, scheme string) (*Repo, error) {
	cred, err := NewCredentialPassphrase(passphrase)
	if err != nil {
		return nil, err
	}
	cfgCrypto, key, err := newCryptoConfig(cred.Passphrase, scheme)
	if err != nil {
		return nil, err
	}
	return initRepo(root, cfgCrypto, key)
}

func initRepo(root string, cfgCrypto *CryptoConfig, key []byte) (*Repo, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(filepath.Join(root, "config.json")); err == nil {
		return nil, fmt.Errorf("storage: %s 已是仓库，无需重复初始化", root)
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	// 仓库目录含备份数据与口令文件：0700，仅属主可访问。
	for _, d := range []string{filepath.Join(root, "snapshots"), filepath.Join(root, "data")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	cfg := Config{Version: repoVersion, ChunkAvg: AvgSize, Compress: "zstd", CreatedAt: time.Now().Unix(), Crypto: cfgCrypto}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := writeFileAtomic(root, "config.json", b); err != nil {
		return nil, err
	}
	return newRepo(root, cfg, key), nil
}

// newRepo 组装 Repo 实例：加密属性取不可变快照。
func newRepo(root string, cfg Config, key []byte) *Repo {
	r := &Repo{root: root, cfg: cfg, key: key, touched: map[string]struct{}{}}
	if cfg.Crypto != nil {
		r.encrypted = true
		r.scheme = normalizeScheme(cfg.Crypto.Scheme)
	}
	return r
}

// Open 打开已存在的仓库。加密仓库会返回 ErrRepoEncrypted；
// 请改用 OpenWithCredential 提供口令或密钥。
func Open(root string) (*Repo, error) {
	return openRepo(root, nil)
}

// OpenWithCredential 打开（加密的）仓库。未加密仓库提供凭据会报错——
// 这通常意味着传错了参数或拿错了仓库。
func OpenWithCredential(root string, cred *Credential) (*Repo, error) {
	if cred == nil {
		return nil, fmt.Errorf("storage: 凭据为空")
	}
	return openRepo(root, cred)
}

func openRepo(root string, cred *Credential) (*Repo, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(filepath.Join(root, "config.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrRepoNotInit
		}
		return nil, err
	}
	var cfg Config
	if err := json.Unmarshal(b, &cfg); err != nil {
		return nil, fmt.Errorf("storage: config.json 解析失败: %w", err)
	}
	if cfg.Version != repoVersion {
		return nil, fmt.Errorf("storage: 仓库版本不兼容 want=%d got=%d", repoVersion, cfg.Version)
	}
	// data/ 或 snapshots/ 缺失通常意味着存放仓库的存储没有挂载上。
	// 此时必须报错而不是继续：否则会在空目录里写出一个"新仓库"，
	// 增量基线丢失、旧数据看似全部消失。
	for _, d := range []string{"data", "snapshots"} {
		fi, err := os.Stat(filepath.Join(root, d))
		if err != nil || !fi.IsDir() {
			return nil, fmt.Errorf("storage: %w（%s/ 目录缺失，请确认存储已挂载）", ErrRepoNotInit, d)
		}
	}

	var key []byte
	switch {
	case cfg.Crypto == nil:
		if cred != nil {
			return nil, fmt.Errorf("storage: 仓库未启用加密，无需提供口令或密钥")
		}
	case cred == nil:
		return nil, ErrRepoEncrypted
	default:
		key, err = unlockKey(cfg.Crypto, cred)
		if err != nil {
			return nil, err
		}
	}
	return newRepo(root, cfg, key), nil
}

// ExportKey 校验凭据并返回仓库密钥的 hex 编码。
// 结果请按敏感介质离线保存（建议至少两份，见 docs/design.md 密钥管理）。
func (r *Repo) ExportKey(cred *Credential) (string, error) {
	if !r.Encrypted() {
		return "", fmt.Errorf("storage: 仓库未启用加密，没有可导出的密钥")
	}
	key, err := unlockKey(r.cfg.Crypto, cred)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(key), nil
}

// Root 返回仓库根目录（绝对路径）。
func (r *Repo) Root() string { return r.root }

// chunkExt 返回本仓库块文件的后缀：未加密 .zst，加密 .enc。
func (r *Repo) chunkExt() string {
	if r.Encrypted() {
		return ".enc"
	}
	return ".zst"
}

func (r *Repo) chunkPath(digest string) string {
	return filepath.Join(r.root, "data", digest[:2], digest[2:4], digest+r.chunkExt())
}

func (r *Repo) snapshotDir() string {
	return filepath.Join(r.root, "snapshots")
}

// snapshotExt 返回本仓库快照文件的后缀：未加密 .json，加密 .enc。
func (r *Repo) snapshotExt() string {
	if r.Encrypted() {
		return ".enc"
	}
	return ".json"
}

func (r *Repo) snapshotPath(id string) string {
	return filepath.Join(r.snapshotDir(), id+r.snapshotExt())
}

// StatChunk 查询块是否存在；存在时返回其落盘大小（含块头）。
func (r *Repo) StatChunk(digest string) (bool, int64, error) {
	if !ValidDigest(digest) {
		return false, 0, fmt.Errorf("storage: 非法指纹 %.64q", digest)
	}
	if IsZeroDigest(digest) {
		return true, 0, nil
	}
	fi, err := os.Stat(r.chunkPath(digest))
	if os.IsNotExist(err) {
		return false, 0, nil
	}
	if err != nil {
		return false, 0, err
	}
	return true, fi.Size(), nil
}

// PutChunk 写入一个原始块。内容寻址：仓库已有该块（加密仓库按密文指纹判断）则跳过。
// 返回：块指纹、新写入的落盘字节数（已存在时为 0）、是否新写入、错误。
// 全零内容视为零块：不落盘，返回 "zero-<长度>" 指纹。
func (r *Repo) PutChunk(raw []byte) (string, int64, bool, error) {
	if len(raw) == 0 {
		return "", 0, false, fmt.Errorf("storage: 块内容为空")
	}
	if len(raw) > maxChunkSize {
		return "", 0, false, fmt.Errorf("storage: 块过长 %d > %d", len(raw), maxChunkSize)
	}
	if IsZero(raw) {
		// 零块不落盘。其指纹（"zero-<len>"）只出现在（加密的）快照元数据里，
		// 不落明文，因此加密仓库同样不泄露零块分布。
		return ZeroDigest(len(raw)), 0, false, nil
	}

	var id string
	var blob []byte
	var err error
	if r.Encrypted() {
		// 加密：压缩后加密，指纹 = SHA-256(密文)。同一 (密钥, 内容) 结果一致，去重保留。
		id, blob, err = r.cipher().sealChunk(raw)
		if err != nil {
			return "", 0, false, err
		}
	} else {
		id = ChunkDigest(raw)
		comp, err := compressChunk(raw)
		if err != nil {
			return "", 0, false, err
		}
		blob = make([]byte, chunkHeaderLen+len(comp))
		binary.LittleEndian.PutUint64(blob[:chunkHeaderLen], uint64(len(raw)))
		copy(blob[chunkHeaderLen:], comp)
	}

	exists, _, err := r.StatChunk(id)
	if err != nil {
		return "", 0, false, err
	}
	if exists {
		return id, 0, false, nil
	}
	path := r.chunkPath(id)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", 0, false, err
	}

	lock := &r.putLocks[stripeIndex(id)]
	lock.Lock()
	defer lock.Unlock()
	// 拿到锁后复查：同一块可能已被并发的另一方写入。
	if exists, _, err = r.StatChunk(id); err != nil || exists {
		return id, 0, false, err
	}
	if err := writeFileAtomic(dir, filepath.Base(path), blob); err != nil {
		// 目标被其他进程占用等情况导致 rename 失败时，块可能已由别处写入；内容相同即视为成功。
		if exists, _, _ := r.StatChunk(id); exists {
			return id, 0, false, nil
		}
		return "", 0, false, err
	}
	r.noteTouchedDir(dir)
	return id, int64(len(blob)), true, nil
}

// cipher 返回加密仓库的加解密器；仅在加密仓库上调用。
func (r *Repo) cipher() *chunkCipher {
	cc, err := newChunkCipher(r.key, r.scheme)
	if err != nil {
		// 密钥来自 unlockKey 的成功校验，构造失败只可能是程序错误。
		panic("storage: " + err.Error())
	}
	return cc
}

// ChangePassphrase 用新口令重新包裹仓库密钥（config.json 原子更新）。
//
// 仓库密钥与全部数据不变——换的只是"锁"，无需重加密任何块或文档；
// 旧口令随之立即失效。salt 重新随机生成（同一口令两次修改得到不同 config）。
func (r *Repo) ChangePassphrase(newPassphrase string) error {
	if !r.encrypted {
		return fmt.Errorf("storage: 仓库未启用静态加密，没有可修改的口令")
	}
	if utf8.RuneCountInString(newPassphrase) < MinPassphraseLen {
		return fmt.Errorf("storage: 新口令至少 %d 个字符", MinPassphraseLen)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	params := r.cfg.Crypto.KDFParams
	salt := make([]byte, SaltLen)
	if _, err := rand.Read(salt); err != nil {
		return err
	}
	kdfKey, err := scrypt.Key([]byte(newPassphrase), salt, params.N, params.R, params.P, KeyLen)
	if err != nil {
		return err
	}
	wrapped, err := sealRandom(kdfKey, r.key, r.scheme)
	if err != nil {
		return err
	}
	newCrypto := *r.cfg.Crypto
	newCrypto.Salt = hex.EncodeToString(salt)
	newCrypto.WrappedKey = hex.EncodeToString(wrapped)
	updated := r.cfg
	updated.Crypto = &newCrypto
	b, err := json.MarshalIndent(updated, "", "  ")
	if err != nil {
		return err
	}
	if err := writeFileAtomic(r.root, "config.json", b); err != nil {
		return err
	}
	r.cfg = updated // scheme/key 不变，加密热路径不受影响
	return nil
}

// VerifyPassphrase 校验口令能否解锁本仓库（不改变任何状态）。
// 口令过短直接判否；scrypt 派生 + KeyCheck 解开即通过。
func (r *Repo) VerifyPassphrase(p string) (bool, error) {
	if !r.encrypted {
		return true, nil
	}
	cred, err := NewCredentialPassphrase(p)
	if err != nil {
		return false, nil // 过短等输入问题：判否而不报错误状态
	}
	r.mu.Lock()
	cryptoCfg := r.cfg.Crypto
	r.mu.Unlock()
	_, err = unlockKey(cryptoCfg, cred)
	if err != nil {
		return false, nil
	}
	return true, nil
}

// hexVal 返回十六进制小写字符的数值（0-15）。
func hexVal(c byte) int {
	if c <= '9' {
		return int(c - '0')
	}
	return int(c-'a') + 10
}

// stripeIndex 由指纹前两位计算 putLocks 的分片下标（调用前指纹已通过校验）。
func stripeIndex(digest string) int {
	return hexVal(digest[0])<<4 | hexVal(digest[1])
}

// GetChunk 读取一个块并校验完整性（零块返回全零切片）。
func (r *Repo) GetChunk(digest string) ([]byte, error) {
	if !ValidDigest(digest) {
		return nil, fmt.Errorf("storage: 非法指纹 %.64q", digest)
	}
	if IsZeroDigest(digest) {
		n, _ := ZeroRawLen(digest)
		return make([]byte, n), nil
	}
	blob, err := os.ReadFile(r.chunkPath(digest))
	if err != nil {
		return nil, fmt.Errorf("storage: 读取块失败 %s: %w", digest[:8], err)
	}
	var raw []byte
	if r.Encrypted() {
		// GCM 认证标签保证密文未篡改；指纹比对保证文件名与内容对应。
		raw, err = r.cipher().openChunk(digest, blob)
		if err != nil {
			return nil, fmt.Errorf("storage: 块损坏 %s: %w", digest[:8], err)
		}
		return raw, nil
	}
	raw, err = decodeChunkBlob(blob)
	if err != nil {
		return nil, fmt.Errorf("storage: 块损坏 %s: %w", digest[:8], err)
	}
	if ChunkDigest(raw) != digest {
		return nil, fmt.Errorf("storage: 块校验失败（内容与指纹不符） %s", digest[:8])
	}
	return raw, nil
}

// decodeChunkBlob 解析块文件内容：8 字节小端 rawLen + zstd 数据。
// 块头来自磁盘，可能已损坏，所以在解压前就校验 rawLen，避免按畸形长度分配内存。
func decodeChunkBlob(blob []byte) ([]byte, error) {
	if len(blob) < chunkHeaderLen {
		return nil, errors.New("文件过短")
	}
	u := binary.LittleEndian.Uint64(blob[:chunkHeaderLen])
	if u == 0 || u > maxChunkSize {
		return nil, fmt.Errorf("块头非法 rawLen=%d", u)
	}
	return decompressChunk(blob[chunkHeaderLen:], int(u))
}

func (r *Repo) noteTouchedDir(dir string) {
	r.mu.Lock()
	r.touched[dir] = struct{}{}
	r.mu.Unlock()
}

// Sync 把"块文件已 rename 进目录"这一事实持久化到磁盘。
// 必须在保存引用这些块的快照之前调用，否则断电后可能出现"快照在、块不在"。
func (r *Repo) Sync() error {
	r.mu.Lock()
	dirs := r.touched
	r.touched = map[string]struct{}{}
	r.mu.Unlock()

	var firstErr error
	for dir := range dirs {
		if err := syncDir(dir); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// ---- 快照 ----

// ErrSnapshotExists 同 ID 的快照已存在。
var ErrSnapshotExists = errors.New("storage: 同 ID 的快照已存在")

// SaveSnapshot 校验并原子保存快照元数据。恢复点只增不改：同 ID 已存在时拒绝覆盖。
// 加密仓库对整个元数据加密（随机 nonce）：路径、权限、零块分布等不落明文。
func (r *Repo) SaveSnapshot(s *Snapshot) error {
	if err := s.Validate(); err != nil {
		return err
	}
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if r.Encrypted() {
		b, err = sealDoc(r.key, b, r.cipherScheme())
		if err != nil {
			return err
		}
	}
	dir := r.snapshotDir()
	if _, err := os.Lstat(r.snapshotPath(s.ID)); err == nil {
		return fmt.Errorf("storage: 快照 %s: %w", s.ID, ErrSnapshotExists)
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := writeFileAtomic(dir, s.ID+r.snapshotExt(), b); err != nil {
		return err
	}
	return syncDir(dir)
}

// snapshotIDs 返回全部快照 ID，按文件名倒序。ID 以时间戳开头，文件名顺序即时间顺序。
func (r *Repo) snapshotIDs() ([]string, error) {
	entries, err := os.ReadDir(r.snapshotDir())
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || strings.HasPrefix(name, ".tmp-") {
			continue
		}
		for _, ext := range []string{".json", ".enc"} {
			if strings.HasSuffix(name, ext) {
				ids = append(ids, strings.TrimSuffix(name, ext))
			}
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(ids)))
	return ids, nil
}

// ListSnapshots 返回全部快照摘要（按时间倒序）。
func (r *Repo) ListSnapshots() ([]SnapshotInfo, error) {
	ids, err := r.snapshotIDs()
	if err != nil {
		return nil, err
	}
	var out []SnapshotInfo
	for _, id := range ids {
		s, err := r.LoadSnapshot(id)
		if err != nil {
			continue
		}
		out = append(out, s.Info())
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Time != out[j].Time {
			return out[i].Time > out[j].Time
		}
		return out[i].ID > out[j].ID
	})
	return out, nil
}

// Info 返回快照的列表摘要。
func (s *Snapshot) Info() SnapshotInfo {
	info := SnapshotInfo{
		ID: s.ID, Time: s.Time, Host: s.Host, Source: s.Source, Tag: s.Tag,
		Mode:        s.Mode,
		LockedUntil: s.LockedUntil,
		Files:       len(s.Files),
		FileErrors:  len(s.Errors),
	}
	for i := range s.Files {
		info.RawSize += s.Files[i].Size
	}
	return info
}

// LoadSnapshot 按 ID 加载快照，并校验元数据。
func (r *Repo) LoadSnapshot(id string) (*Snapshot, error) {
	if !ValidSnapshotID(id) {
		return nil, fmt.Errorf("storage: 非法快照 ID %.64q", id)
	}
	b, err := os.ReadFile(r.snapshotPath(id))
	if err != nil {
		return nil, fmt.Errorf("storage: 快照不存在 %s: %w", id, err)
	}
	if r.Encrypted() {
		b, err = openDoc(r.key, b, r.cipherScheme())
		if err != nil {
			return nil, fmt.Errorf("storage: 快照解密失败 %s: %w", id, err)
		}
	}
	var s Snapshot
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("storage: 快照解析失败 %s: %w", id, err)
	}
	if err := s.Validate(); err != nil {
		return nil, err
	}
	return &s, nil
}

// LatestSnapshot 返回全仓库最新的快照；仓库为空时返回 (nil, nil)。
func (r *Repo) LatestSnapshot() (*Snapshot, error) {
	ids, err := r.snapshotIDs()
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	return r.LoadSnapshot(ids[0])
}

// LatestSnapshotFor 返回指定主机与备份源的最新快照；没有时返回 (nil, nil)。
//
// 增量备份必须以"同一主机、同一备份源"的上一个快照为基线。不同来源之间可能出现
// 路径、大小、修改时间都相同而内容不同的文件，若跨来源复用块清单，
// 就会把别的来源的数据写进本次恢复点。
//
// "最新"按快照的创建时间（Time）判定，而非 ID 字符串顺序：ID 的时间戳只到秒，
// 同一秒内的多个快照其 ID 先后与创建先后无关。
func (r *Repo) LatestSnapshotFor(host, source string) (*Snapshot, error) {
	ids, err := r.snapshotIDs()
	if err != nil {
		return nil, err
	}
	var best *Snapshot
	for _, id := range ids {
		s, err := r.LoadSnapshot(id)
		if err != nil {
			continue
		}
		if s.Host != host || s.Source != source {
			continue
		}
		if best == nil || s.Time > best.Time {
			best = s
		}
	}
	return best, nil
}

// LatestFullSnapshotFor 返回指定主机与备份源最近一次完全备份（full）的快照；
// 没有时返回 (nil, nil)。累计增量（differential）以它为基线。
// 排序语义同 LatestSnapshotFor（按 Time，而非 ID）。
func (r *Repo) LatestFullSnapshotFor(host, source string) (*Snapshot, error) {
	ids, err := r.snapshotIDs()
	if err != nil {
		return nil, err
	}
	var best *Snapshot
	for _, id := range ids {
		s, err := r.LoadSnapshot(id)
		if err != nil {
			continue
		}
		if s.Host != host || s.Source != source || s.Mode != "full" {
			continue
		}
		if best == nil || s.Time > best.Time {
			best = s
		}
	}
	return best, nil
}

// ---- 校验 ----

// VerifyResult 校验结果。
type VerifyResult struct {
	Checked int      `json:"checked"`
	Missing int      `json:"missing"`
	Corrupt int      `json:"corrupt"`
	Details []string `json:"details,omitempty"`
}

// OK 报告校验是否全部通过。
func (v *VerifyResult) OK() bool { return v.Missing == 0 && v.Corrupt == 0 }

// VerifySnapshot 校验一个快照引用的全部块（读回 + 解压 + 重算 SHA-256）。
func (r *Repo) VerifySnapshot(id string) (*VerifyResult, error) {
	s, err := r.LoadSnapshot(id)
	if err != nil {
		return nil, err
	}
	res := &VerifyResult{}
	seen := map[string]bool{}
	for i := range s.Files {
		for j := range s.Files[i].Chunks {
			d := s.Files[i].Chunks[j].Digest
			if IsZeroDigest(d) || seen[d] {
				continue
			}
			seen[d] = true
			res.Checked++
			if err := r.checkChunk(d); err != nil {
				res.add(err)
			}
		}
	}
	return res, nil
}

// chunkFileSuffix 报告路径是否是块文件（兼容两种后缀）。
func chunkFileSuffix(path string) bool {
	return strings.HasSuffix(path, ".zst") || strings.HasSuffix(path, ".enc")
}

// VerifyAll 校验 data/ 下的全部块文件。
func (r *Repo) VerifyAll() (*VerifyResult, error) {
	res := &VerifyResult{}
	err := filepath.WalkDir(filepath.Join(r.root, "data"), func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !chunkFileSuffix(path) {
			return nil
		}
		name := filepath.Base(path)
		if i := strings.LastIndexByte(name, '.'); i > 0 {
			name = name[:i]
		}
		res.Checked++
		if err := r.checkChunk(name); err != nil {
			res.add(err)
		}
		return nil
	})
	if os.IsNotExist(err) {
		return res, nil
	}
	return res, err
}

// add 把一次块校验失败计入结果。
func (v *VerifyResult) add(err error) {
	if errors.Is(err, os.ErrNotExist) {
		v.Missing++
	} else {
		v.Corrupt++
	}
	v.Details = append(v.Details, err.Error())
}

func (r *Repo) checkChunk(digest string) error {
	if !ValidDigest(digest) {
		return fmt.Errorf("损坏块 %.64q: 文件名不是合法指纹", digest)
	}
	blob, err := os.ReadFile(r.chunkPath(digest))
	if err != nil {
		return fmt.Errorf("缺失块 %s: %w", digest[:8], err)
	}
	if r.Encrypted() {
		if _, err := r.cipher().openChunk(digest, blob); err != nil {
			return fmt.Errorf("损坏块 %s: %w", digest[:8], err)
		}
		return nil
	}
	raw, err := decodeChunkBlob(blob)
	if err != nil {
		return fmt.Errorf("损坏块 %s: %w", digest[:8], err)
	}
	if ChunkDigest(raw) != digest {
		return fmt.Errorf("损坏块 %s: 内容与指纹不符", digest[:8])
	}
	return nil
}

// ---- 统计 ----

// RepoStats 仓库级统计。
type RepoStats struct {
	Chunks    int   `json:"chunks"`     // 块文件数
	DiskBytes int64 `json:"disk_bytes"` // data/ 下块文件实际占用
	TempFiles int   `json:"temp_files"` // 残留的临时文件数（写入中断遗留，未被任何快照引用）
	TempBytes int64 `json:"temp_bytes"` // 残留临时文件占用
}

// Stats 遍历 data/ 统计块数与占用。
func (r *Repo) Stats() (*RepoStats, error) {
	st := &RepoStats{}
	err := filepath.WalkDir(filepath.Join(r.root, "data"), func(path string, d os.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if chunkFileSuffix(path) {
			st.Chunks++
			st.DiskBytes += info.Size()
		} else {
			st.TempFiles++
			st.TempBytes += info.Size()
		}
		return nil
	})
	return st, err
}
