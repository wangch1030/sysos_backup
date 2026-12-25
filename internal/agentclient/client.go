// Package agentclient 是备份 agent 的服务端客户端：
// mTLS 拨号、帧协议收发，并把服务端包装成 backup.Repository——
// backup 包对本地仓库与远程仓库一视同仁。
//
// E2E 语义：块在本地压缩加密后上传（RemoteRepository.PutChunk），
// 快照文档同样本地加密后上传；服务端只见不透明密文与索引元数据。
package agentclient

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"sync"
	"time"

	"sysos_backup/internal/ratelimit"
	"sysos_backup/internal/wire"
	"sysos_backup/storage"
)

// DialTimeout 拨号与握手超时。
const DialTimeout = 15 * time.Second

// OpTimeout 单次帧操作的超时：握手后清除绝对期限，改为每个操作
// 重新上弦——大备份流式传输可持续数小时，而单帧卡死 10 分钟即判异常。
const OpTimeout = 10 * time.Minute

// Client 一条到服务端 mTLS 连接。
// 写侧加锁：agent 守护进程里心跳 goroutine 与任务执行 goroutine 并发写
// （读侧始终只有一个 goroutine，无需锁）。
type Client struct {
	conn *tls.Conn
	w    *bufio.Writer
	r    *bufio.Reader
	host string
	wmu  sync.Mutex
}

// Dial 拨号并完成 hello 鉴权（一次性客户端：remote-backup 等命令）。
// hostID 必须与客户端证书的 CN 一致。
func Dial(addr, hostID string, certPEM, keyPEM, caPEM []byte) (*Client, error) {
	c, err := dial(addr, hostID, certPEM, keyPEM, caPEM)
	if err != nil {
		return nil, err
	}
	if err := c.Hello(false); err != nil {
		c.Close()
		return nil, err
	}
	c.conn.SetDeadline(time.Time{}) // 握手完成：清除拨号期限，按操作上弦
	return c, nil
}

// DialAgent 拨号并声明这是常驻 agent 连接（服务端进入任务派发模式，
// 见 internal/agentd）。hostID 必须与客户端证书的 CN 一致。
func DialAgent(addr, hostID string, certPEM, keyPEM, caPEM []byte) (*Client, error) {
	c, err := dial(addr, hostID, certPEM, keyPEM, caPEM)
	if err != nil {
		return nil, err
	}
	if err := c.Hello(true); err != nil {
		c.Close()
		return nil, err
	}
	c.conn.SetDeadline(time.Time{}) // 常驻连接：无绝对期限，按操作上弦
	return c, nil
}

// dial 建立 TLS 连接（不做 hello）。
func dial(addr, hostID string, certPEM, keyPEM, caPEM []byte) (*Client, error) {
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("agent: 客户端证书加载失败: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("agent: CA 证书解析失败")
	}
	serverName := addr
	if h, _, err := net.SplitHostPort(addr); err == nil && h != "" {
		serverName = h
	}
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: DialTimeout}, "tcp", addr, &tls.Config{
		Certificates: []tls.Certificate{cert},
		RootCAs:      pool,
		ServerName:   serverName,
		MinVersion:   tls.VersionTLS12,
	})
	if err != nil {
		return nil, fmt.Errorf("agent: 连接服务端失败 %s: %w", addr, err)
	}
	if err := conn.SetDeadline(time.Now().Add(DialTimeout)); err != nil {
		conn.Close()
		return nil, err
	}
	return &Client{conn: conn, w: bufio.NewWriter(conn), r: bufio.NewReader(conn), host: hostID}, nil
}

// Close 关闭连接。
func (c *Client) Close() error { return c.conn.Close() }

// Hello 发送 hello；agent=true 表示这是常驻 agent 连接（服务端进入任务派发模式）。
func (c *Client) Hello(agent bool) error {
	resp, err := c.call(&wire.Control{Op: "hello", Host: c.host, Agent: agent})
	if err != nil {
		return err
	}
	if resp.Session != c.host && resp.Session != "" {
		return fmt.Errorf("agent: 服务端会话标识异常: %q", resp.Session)
	}
	return nil
}

// armDeadline 为本次阻塞操作重新设置超时（见 OpTimeout）。
func (c *Client) armDeadline() {
	_ = c.conn.SetDeadline(time.Now().Add(OpTimeout))
}

// Send 发送一个控制帧（不等响应）。
func (c *Client) Send(ctrl *wire.Control) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	c.armDeadline()
	if err := wire.WriteControl(c.w, ctrl); err != nil {
		return err
	}
	return c.w.Flush()
}

// Recv 接收一个控制帧。
func (c *Client) Recv() (*wire.Control, error) {
	c.armDeadline()
	return wire.ReadControl(c.r)
}

// call 发送控制请求并等待响应；!OK 时转为错误。
func (c *Client) call(req *wire.Control) (*wire.Control, error) {
	c.wmu.Lock()
	err := wire.WriteControl(c.w, req)
	if err == nil {
		err = c.w.Flush()
	}
	c.wmu.Unlock()
	if err != nil {
		return nil, err
	}
	c.armDeadline()
	resp, err := wire.ReadControl(c.r)
	if err != nil {
		return nil, err
	}
	if !resp.OK {
		return nil, fmt.Errorf("agent: %s 失败: %s", req.Op, resp.Error)
	}
	return resp, nil
}

// Begin 声明本次会话的备份源与标签（服务端记入索引）。
func (c *Client) Begin(tag, source string) error {
	_, err := c.call(&wire.Control{Op: "begin", Tag: tag, Source: source})
	return err
}

// StatMissing 批量查询块指纹，返回服务端缺失的子集（去重判定的网络化）。
func (c *Client) StatMissing(digests []string) ([]string, error) {
	resp, err := c.call(&wire.Control{Op: "stat", Digests: digests})
	if err != nil {
		return nil, err
	}
	return resp.Missing, nil
}

// PutChunk 上传一个已加密的块；返回是否新写入与落盘字节数。
func (c *Client) PutChunk(digest string, blob []byte) (isNew bool, written int64, err error) {
	c.wmu.Lock()
	err = wire.WriteChunk(c.w, digest, blob)
	if err == nil {
		err = c.w.Flush()
	}
	c.wmu.Unlock()
	if err != nil {
		return false, 0, err
	}
	c.armDeadline()
	resp, err := wire.ReadControl(c.r)
	if err != nil {
		return false, 0, err
	}
	if !resp.OK {
		return false, 0, fmt.Errorf("agent: 块上传失败: %s", resp.Error)
	}
	return resp.New, resp.Written, nil
}

// FetchChunk 按指纹拉取一个块（返回服务端存储的密文 blob，调用方解密）。
// 服务端成功时直接回块帧，失败时回控制帧错误——两种响应都要处理。
func (c *Client) FetchChunk(digest string) ([]byte, error) {
	c.wmu.Lock()
	err := wire.WriteControl(c.w, &wire.Control{Op: "fetch", Digests: []string{digest}})
	if err == nil {
		err = c.w.Flush()
	}
	c.wmu.Unlock()
	if err != nil {
		return nil, err
	}
	c.armDeadline()
	tag, payload, err := wire.ReadFrame(c.r)
	if err != nil {
		return nil, err
	}
	if tag == wire.TagControl {
		resp, perr := wire.ParseControl(payload)
		if perr != nil {
			return nil, perr
		}
		if !resp.OK {
			return nil, fmt.Errorf("agent: fetch 失败: %s", resp.Error)
		}
		return nil, fmt.Errorf("agent: fetch 未返回块数据")
	}
	if tag != wire.TagChunk {
		return nil, fmt.Errorf("agent: fetch 期望块帧，收到类型 %d", tag)
	}
	_, blob, err := wire.ParseChunk(payload)
	return blob, err
}

// Commit 上传加密后的快照文档并登记索引。mode 为备份模式（明文索引字段）。
func (c *Client) Commit(snapshotID, tag string, doc []byte, files int, rawSize int64, mode string) error {
	_, err := c.call(&wire.Control{
		Op: "commit", SnapshotID: snapshotID, Tag: tag, Mode: mode,
		DocB64: base64.StdEncoding.EncodeToString(doc), Files: files, RawSize: rawSize,
	})
	return err
}

// List 列出索引中匹配 host/source 的恢复点（新→旧）。
func (c *Client) List(host, source string) ([]wire.IndexEntry, error) {
	resp, err := c.call(&wire.Control{Op: "list", Host: host, Source: source})
	if err != nil {
		return nil, err
	}
	return resp.Entries, nil
}

// Get 拉取一个快照的加密文档。
func (c *Client) Get(snapshotID string) ([]byte, error) {
	resp, err := c.call(&wire.Control{Op: "get", SnapshotID: snapshotID})
	if err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(resp.DocB64)
}

// RemoteRepository 把远程服务端包装为 backup.Repository。
// 加密在 agent 本地完成（E2E）：块与快照文档上传前均已压缩加密。
// limiter 非空时对上传/下载字节限速（见 internal/ratelimit）。
type RemoteRepository struct {
	c       *Client
	cipher  *storage.AgentCipher
	host    string
	source  string
	limiter *ratelimit.Limiter
}

// NewRemoteRepository 构造远程仓库代理。key 为仓库密钥（32 字节，
// 由服务端管理端 key-export 导出后分发）。
func NewRemoteRepository(c *Client, key []byte, host, source string) (*RemoteRepository, error) {
	cipher, err := storage.NewAgentCipher(key)
	if err != nil {
		return nil, err
	}
	return &RemoteRepository{c: c, cipher: cipher, host: host, source: source}, nil
}

// SetRateLimit 设置数据传输限速（字节/秒；0 = 不限速）。
// 作用于本仓库代理的块上传与块下载。
func (r *RemoteRepository) SetRateLimit(bytesPerSec int64) {
	r.limiter = ratelimit.New(bytesPerSec)
}

// 接口满足性。
var _ interface {
	StatChunk(digest string) (bool, int64, error)
	PutChunk(raw []byte) (string, int64, bool, error)
	GetChunk(id string) ([]byte, error)
	Sync() error
	SaveSnapshot(s *storage.Snapshot) error
	LoadSnapshot(id string) (*storage.Snapshot, error)
	LatestSnapshotFor(host, source string) (*storage.Snapshot, error)
	LatestFullSnapshotFor(host, source string) (*storage.Snapshot, error)
	SaveImage(m *storage.ImageMeta) error
	LoadImage(id string) (*storage.ImageMeta, error)
} = (*RemoteRepository)(nil)

// StatChunk 查询块是否存在（大小信息远程不可知，返回 0）。
// 零块与本地仓库一致：不落盘不传输，视为存在。
func (r *RemoteRepository) StatChunk(digest string) (bool, int64, error) {
	if storage.IsZeroDigest(digest) {
		if _, err := storage.ZeroRawLen(digest); err != nil {
			return false, 0, err
		}
		return true, 0, nil
	}
	missing, err := r.c.StatMissing([]string{digest})
	if err != nil {
		return false, 0, err
	}
	return len(missing) == 0, 0, nil
}

// PutChunk 本地压缩加密后上传。
func (r *RemoteRepository) PutChunk(raw []byte) (string, int64, bool, error) {
	if len(raw) == 0 {
		return "", 0, false, fmt.Errorf("agent: 块内容为空")
	}
	if storage.IsZero(raw) {
		return storage.ZeroDigest(len(raw)), 0, false, nil
	}
	id, blob, err := r.cipher.SealChunk(raw)
	if err != nil {
		return "", 0, false, err
	}
	r.limiter.Wait(int64(len(blob))) // 上传限速（nil = 不限）
	isNew, written, err := r.c.PutChunk(id, blob)
	return id, written, isNew, err
}

// GetChunk 拉取并解密一个块。
// 零块不在服务端：与本地仓库一致，直接在本地生成全零切片。
func (r *RemoteRepository) GetChunk(id string) ([]byte, error) {
	if storage.IsZeroDigest(id) {
		n, err := storage.ZeroRawLen(id)
		if err != nil {
			return nil, err
		}
		return make([]byte, n), nil
	}
	r.limiter.Wait(chunkFetchHint) // 下载限速：按块均值预估，取回后不再补偿
	blob, err := r.c.FetchChunk(id)
	if err != nil {
		return nil, err
	}
	return r.cipher.OpenChunk(id, blob)
}

// chunkFetchHint 是下载限速的预估块大小：镜像块为固定块长，
// 文件块接近 CDC 均值；限速只需量级正确。
const chunkFetchHint = 1 << 20

// Sync 为空操作：服务端在 commit 时统一 Sync。
func (r *RemoteRepository) Sync() error { return nil }

// SaveSnapshot 本地加密快照文档后上传登记。
func (r *RemoteRepository) SaveSnapshot(s *storage.Snapshot) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	doc, err := r.cipher.SealDoc(b)
	if err != nil {
		return err
	}
	if err := r.c.Begin(s.Tag, r.source); err != nil {
		return err
	}
	return r.c.Commit(s.ID, s.Tag, doc, len(s.Files), s.Info().RawSize, s.Mode)
}

// LoadSnapshot 拉取并解密一个快照。
func (r *RemoteRepository) LoadSnapshot(id string) (*storage.Snapshot, error) {
	doc, err := r.c.Get(id)
	if err != nil {
		return nil, err
	}
	return r.decodeDoc(doc)
}

// LatestSnapshotFor 列出并解密指定主机/备份源的最新快照。
func (r *RemoteRepository) LatestSnapshotFor(host, source string) (*storage.Snapshot, error) {
	entries, err := r.c.List(host, source)
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, nil
	}
	doc, err := r.c.Get(entries[0].ID)
	if err != nil {
		return nil, err
	}
	return r.decodeDoc(doc)
}

// LatestFullSnapshotFor 返回指定主机/备份源最近一次完全备份的快照
// （累计增量基线）。索引按时间倒序，取第一个 mode=full 的条目。
func (r *RemoteRepository) LatestFullSnapshotFor(host, source string) (*storage.Snapshot, error) {
	entries, err := r.c.List(host, source)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.Mode != "full" {
			continue
		}
		doc, err := r.c.Get(e.ID)
		if err != nil {
			return nil, err
		}
		return r.decodeDoc(doc)
	}
	return nil, nil
}

// SaveImage 把镜像元数据（明文 JSON）登记到服务端索引。
// 镜像内容块已经本地加密上传；元数据与快照索引同一暴露模型。
func (r *RemoteRepository) SaveImage(m *storage.ImageMeta) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	_, err = r.c.call(&wire.Control{Op: "image-save", Meta: b})
	return err
}

// LoadImage 从服务端索引拉取镜像元数据（异机恢复的入口：
// 源主机做的镜像，目标主机的 agent 也能按 ID 取到）。
func (r *RemoteRepository) LoadImage(id string) (*storage.ImageMeta, error) {
	resp, err := r.c.call(&wire.Control{Op: "image-load", ImageID: id})
	if err != nil {
		return nil, err
	}
	var m storage.ImageMeta
	if err := json.Unmarshal(resp.Meta, &m); err != nil {
		return nil, fmt.Errorf("agent: 镜像元数据解析失败: %w", err)
	}
	return &m, nil
}

func (r *RemoteRepository) decodeDoc(doc []byte) (*storage.Snapshot, error) {
	plain, err := r.cipher.OpenDoc(doc)
	if err != nil {
		return nil, fmt.Errorf("agent: 快照文档解密失败: %w", err)
	}
	var s storage.Snapshot
	if err := json.Unmarshal(plain, &s); err != nil {
		return nil, fmt.Errorf("agent: 快照解析失败: %w", err)
	}
	if err := s.Validate(); err != nil {
		return nil, err
	}
	return &s, nil
}
