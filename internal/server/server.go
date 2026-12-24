// Package server 实现备份服务端：mTLS 接入、块存储代理、快照文档存储、索引。
//
// 安全模型（E2E）：agent 在本地完成压缩与加密，上传的块与快照文档对服务端
// 是不透明密文；服务端只额外持有"索引"（id/时间/host/source/tag/统计）——
// 泄露面仅限"哪台机器何时备份了什么规模的源"，不含任何路径与内容。
//
// 传输：标准库 TLS + 内部 wire 帧协议（见 internal/wire）。
// gRPC 留作后续可选传输层，核心协议与传输解耦。
package server

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"sysos_backup/internal/blobstore"
	"sysos_backup/internal/pki"
	"sysos_backup/internal/wire"
	"sysos_backup/storage"
)

// Config 服务端配置。
type Config struct {
	// Dir 是服务端数据目录：data/（块）、index.json、ca.pem、tls/。
	Dir string

	// HostName 是服务端证书的 DNS 名（默认 localhost）。
	HostName string

	// AllowedHosts 限定可接入的主机标识（对应 agent 证书 CN）；
	// 为空表示接受任何由本 CA 签发的客户端证书。
	AllowedHosts []string

	// IdleTimeout 是连接空闲超时（读帧等待上限）。
	IdleTimeout time.Duration
}

func (c *Config) withDefaults() {
	if c.HostName == "" {
		c.HostName = "localhost"
	}
	if c.IdleTimeout == 0 {
		c.IdleTimeout = 5 * time.Minute
	}
}

// Server 备份服务端。
type Server struct {
	cfg     Config
	store   *blobstore.Store
	index   *Index
	tlsConf *tls.Config
}

// Index 服务端索引：快照 id → 加密文档 blob 与明文元数据。
// 索引文件 index.json 原子写入，进程内互斥保护。
type Index struct {
	mu      sync.Mutex
	Entries []wire.IndexEntry `json:"entries"`
	path    string
}

func loadIndex(path string) (*Index, error) {
	idx := &Index{path: path}
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return idx, nil
		}
		return nil, err
	}
	if err := json.Unmarshal(b, idx); err != nil {
		return nil, fmt.Errorf("server: index.json 解析失败: %w", err)
	}
	return idx, nil
}

// Add 追加索引条目（含文档 blob 指纹）并原子落盘。
func (ix *Index) Add(e wire.IndexEntry) error {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	for _, old := range ix.Entries {
		if old.ID == e.ID {
			return fmt.Errorf("server: 快照 %s 已存在（索引只增不改）", e.ID)
		}
	}
	ix.Entries = append(ix.Entries, e)
	return ix.persistLocked()
}

// SetBlob 补写文档 blob 指纹（commit 分两步：先存文档再登记索引）。
func (ix *Index) SetBlob(id, blobDigest string) error {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	for i := range ix.Entries {
		if ix.Entries[i].ID == id {
			ix.Entries[i].Blob = blobDigest
			return ix.persistLocked()
		}
	}
	return fmt.Errorf("server: 索引中无快照 %s", id)
}

func (ix *Index) persistLocked() error {
	b, err := json.MarshalIndent(ix, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(ix.path), ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(b); err != nil {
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
	return os.Rename(tmpName, ix.path)
}

// List 返回匹配 host/source 的索引条目（source 为空表示不过滤），按时间倒序。
func (ix *Index) List(host, source string) []wire.IndexEntry {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	var out []wire.IndexEntry
	for _, e := range ix.Entries {
		if host != "" && e.Host != host {
			continue
		}
		if source != "" && e.Source != source {
			continue
		}
		out = append(out, e)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Time > out[j].Time })
	return out
}

// ByID 按快照 ID 查条目。
func (ix *Index) ByID(id string) (wire.IndexEntry, bool) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	for _, e := range ix.Entries {
		if e.ID == id {
			return e, true
		}
	}
	return wire.IndexEntry{}, false
}

// New 加载/初始化服务端。首次启动自动生成 CA 与服务端证书。
func New(cfg Config) (*Server, error) {
	cfg.withDefaults()
	if err := os.MkdirAll(filepath.Join(cfg.Dir, "data"), 0o755); err != nil {
		return nil, err
	}
	store, err := blobstore.Init(cfg.Dir)
	if err != nil {
		return nil, err
	}
	index, err := loadIndex(filepath.Join(cfg.Dir, "index.json"))
	if err != nil {
		return nil, err
	}

	// CA 与服务端证书（首启自动生成）
	caPEM, caKeyPEM, err := loadOrCreateCA(cfg.Dir)
	if err != nil {
		return nil, err
	}
	srvPair, err := loadOrCreateServerCert(cfg.Dir, caPEM, caKeyPEM, cfg.HostName)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("server: CA 证书解析失败")
	}
	cert, err := tls.X509KeyPair(srvPair.CertPEM, srvPair.KeyPEM)
	if err != nil {
		return nil, err
	}
	return &Server{
		cfg:   cfg,
		store: store,
		index: index,
		tlsConf: &tls.Config{
			Certificates:       []tls.Certificate{cert},
			ClientCAs:          pool,
			ClientAuth:         tls.RequireAndVerifyClientCert,
			MinVersion:         tls.VersionTLS12,
			ClientSessionCache: tls.NewLRUClientSessionCache(128),
		},
	}, nil
}

// ListenAndServe 绑定地址并服务（阻塞）。
func (s *Server) ListenAndServe(addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	return s.Serve(ln)
}

// Serve 在给定监听器上服务（阻塞；测试用）。
func (s *Server) Serve(ln net.Listener) error {
	tlsLn := tls.NewListener(ln, s.tlsConf)
	for {
		conn, err := tlsLn.Accept()
		if err != nil {
			return err
		}
		go s.handle(conn)
	}
}

// handle 处理一条连接：hello 鉴权后循环收发帧；连接即会话。
func (s *Server) handle(conn net.Conn) {
	defer conn.Close()
	tc, ok := conn.(*tls.Conn)
	if !ok {
		return
	}
	if err := tc.Handshake(); err != nil {
		return // 握手失败直接断开（含客户端证书验证失败）
	}
	if err := tc.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
		return
	}
	defer tc.SetDeadline(time.Time{})

	host := clientHost(tc)
	if host == "" {
		return
	}
	if len(s.cfg.AllowedHosts) > 0 && !s.allowedHost(host) {
		return
	}

	// hello：确认主机标识与证书 CN 一致
	hello, err := wire.ReadControl(conn)
	if err != nil {
		return
	}
	if hello.Op != "hello" || hello.Host != host {
		return
	}
	if err := wire.WriteControl(conn, &wire.Control{OK: true, Session: host}); err != nil {
		return
	}

	sess := &session{conn: conn, host: host}
	for {
		if err := tc.SetDeadline(time.Now().Add(s.cfg.IdleTimeout)); err != nil {
			return
		}
		tag, payload, err := wire.ReadFrame(conn)
		if err != nil {
			return // 断线：块级幂等，agent 重连重传即可
		}
		var resp *wire.Control
		switch tag {
		case wire.TagChunk:
			digest, blob, perr := wire.ParseChunk(payload)
			if perr != nil {
				resp = &wire.Control{OK: false, Error: perr.Error()}
			} else {
				resp = s.putChunk(digest, blob)
			}
		case wire.TagControl:
			req, perr := wire.ParseControl(payload)
			if perr != nil {
				resp = &wire.Control{OK: false, Error: perr.Error()}
			} else {
				resp = s.dispatch(sess, req)
			}
		default:
			resp = &wire.Control{OK: false, Error: fmt.Sprintf("未知帧类型 %d", tag)}
		}
		if resp == nil {
			continue // dispatch 已自行发帧（如 fetch 的块帧），无需回执
		}
		if err := wire.WriteControl(conn, resp); err != nil {
			return
		}
	}
}

// putChunk 存一个不透明块并生成回执。
func (s *Server) putChunk(digest string, blob []byte) *wire.Control {
	id, written, isNew, err := s.store.Put(blob)
	if err != nil {
		return &wire.Control{OK: false, Error: err.Error()}
	}
	if id != digest {
		return &wire.Control{OK: false, Error: fmt.Sprintf("块指纹不符: 声明 %.16s 实为 %.16s", digest, id)}
	}
	return &wire.Control{OK: true, Digests: []string{id}, New: isNew, Written: written, CompLen: written}
}

// dispatch 分发控制请求。
func (s *Server) dispatch(sess *session, req *wire.Control) *wire.Control {
	switch req.Op {
	case "begin":
		sess.tag, sess.source = req.Tag, req.Source
		return &wire.Control{OK: true, Session: sess.host}

	case "stat":
		missing := make([]string, 0, len(req.Digests))
		for _, d := range req.Digests {
			if !storage.ValidDigest(d) {
				return &wire.Control{OK: false, Error: fmt.Sprintf("非法指纹 %.64q", d)}
			}
			exists, _, err := s.store.Stat(d)
			if err != nil {
				return &wire.Control{OK: false, Error: err.Error()}
			}
			if !exists {
				missing = append(missing, d)
			}
		}
		return &wire.Control{OK: true, Missing: missing}

	case "commit":
		if !storage.ValidSnapshotID(req.SnapshotID) {
			return &wire.Control{OK: false, Error: "非法快照 ID"}
		}
		doc, err := base64.StdEncoding.DecodeString(req.DocB64)
		if err != nil {
			return &wire.Control{OK: false, Error: "快照文档解码失败"}
		}
		digest, _, _, err := s.store.Put(doc)
		if err != nil {
			return &wire.Control{OK: false, Error: err.Error()}
		}
		if err := s.index.Add(wire.IndexEntry{
			ID: req.SnapshotID, Time: time.Now().UnixNano(),
			Host: sess.host, Source: sess.source, Tag: req.Tag,
			Files: req.Files, RawSize: req.RawSize, Blob: digest,
		}); err != nil {
			return &wire.Control{OK: false, Error: err.Error()}
		}
		if err := s.store.Sync(); err != nil {
			return &wire.Control{OK: false, Error: err.Error()}
		}
		return &wire.Control{OK: true, SnapshotID: req.SnapshotID}

	case "fetch":
		// 块拉取：直接回块帧（恢复侧按块流式读取）。
		// 校验放在取块路径里（store.Get 会核对指纹）。
		if len(req.Digests) != 1 {
			return &wire.Control{OK: false, Error: "fetch 需要一个指纹"}
		}
		blob, err := s.store.Get(req.Digests[0])
		if err != nil {
			return &wire.Control{OK: false, Error: err.Error()}
		}
		if err := wire.WriteChunk(sess.conn, req.Digests[0], blob); err != nil {
			return nil
		}
		return nil // 帧已发，无需回执

	case "list":
		return &wire.Control{OK: true, Entries: s.index.List(req.Host, req.Source)}

	case "get":
		entry, ok := s.index.ByID(req.SnapshotID)
		if !ok {
			return &wire.Control{OK: false, Error: fmt.Sprintf("快照不存在 %s", req.SnapshotID)}
		}
		blob, err := s.store.Get(entry.Blob)
		if err != nil {
			return &wire.Control{OK: false, Error: err.Error()}
		}
		return &wire.Control{OK: true, DocB64: base64.StdEncoding.EncodeToString(blob)}

	default:
		return &wire.Control{OK: false, Error: fmt.Sprintf("未知操作 %q", req.Op)}
	}
}

// session 是连接级会话状态。
type session struct {
	conn   net.Conn
	host   string
	source string
	tag    string
}

func (s *Server) allowedHost(host string) bool {
	for _, h := range s.cfg.AllowedHosts {
		if strings.TrimSpace(h) == host {
			return true
		}
	}
	return false
}

// clientHost 从对端证书取主机标识（CN）。
func clientHost(tc *tls.Conn) string {
	state := tc.ConnectionState()
	if len(state.PeerCertificates) == 0 {
		return ""
	}
	return state.PeerCertificates[0].Subject.CommonName
}

// ---- CA / 证书文件 ----

func loadOrCreateCA(dir string) (certPEM, keyPEM []byte, err error) {
	certPEM, certErr := os.ReadFile(filepath.Join(dir, "ca.pem"))
	keyPEM, keyErr := os.ReadFile(filepath.Join(dir, "ca-key.pem"))
	if certErr == nil && keyErr == nil {
		return certPEM, keyPEM, nil
	}
	if certErr != nil && !os.IsNotExist(certErr) {
		return nil, nil, certErr
	}
	if keyErr != nil && !os.IsNotExist(keyErr) {
		return nil, nil, keyErr
	}
	ca, err := pki.NewCA()
	if err != nil {
		return nil, nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "ca.pem"), ca.CertPE, 0o644); err != nil {
		return nil, nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "ca-key.pem"), ca.KeyPEM, 0o600); err != nil {
		return nil, nil, err
	}
	return ca.CertPE, ca.KeyPEM, nil
}

func loadOrCreateServerCert(dir string, caPEM, caKeyPEM []byte, hostName string) (*pki.KeyPair, error) {
	certPEM, certErr := os.ReadFile(filepath.Join(dir, "tls", "server.pem"))
	keyPEM, keyErr := os.ReadFile(filepath.Join(dir, "tls", "server-key.pem"))
	if certErr == nil && keyErr == nil {
		return &pki.KeyPair{CertPEM: certPEM, KeyPEM: keyPEM}, nil
	}
	if err := os.MkdirAll(filepath.Join(dir, "tls"), 0o755); err != nil {
		return nil, err
	}
	ca, err := parseCA(caPEM, caKeyPEM)
	if err != nil {
		return nil, err
	}
	pair, err := ca.IssueServer([]string{hostName, "localhost"}, []net.IP{net.ParseIP("127.0.0.1")})
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "tls", "server.pem"), pair.CertPEM, 0o644); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "tls", "server-key.pem"), pair.KeyPEM, 0o600); err != nil {
		return nil, err
	}
	return pair, nil
}

// IssueHostKey 为主机签发 agent 证书（服务端管理命令使用）。
func (s *Server) IssueHostKey(hostID string) (*pki.KeyPair, error) {
	caPEM, err := os.ReadFile(filepath.Join(s.cfg.Dir, "ca.pem"))
	if err != nil {
		return nil, err
	}
	caKeyPEM, err := os.ReadFile(filepath.Join(s.cfg.Dir, "ca-key.pem"))
	if err != nil {
		return nil, err
	}
	ca, err := parseCA(caPEM, caKeyPEM)
	if err != nil {
		return nil, err
	}
	return ca.IssueHost(hostID)
}

func parseCA(certPEM, keyPEM []byte) (*pki.CA, error) {
	certBlock, _ := pem.Decode(certPEM)
	if certBlock == nil {
		return nil, errors.New("server: CA 证书解析失败")
	}
	cert, err := x509.ParseCertificate(certBlock.Bytes)
	if err != nil {
		return nil, err
	}
	keyBlock, _ := pem.Decode(keyPEM)
	if keyBlock == nil {
		return nil, errors.New("server: CA 私钥解析失败")
	}
	key, err := x509.ParseECPrivateKey(keyBlock.Bytes)
	if err != nil {
		return nil, err
	}
	return &pki.CA{Cert: cert, CertPE: certPEM, KeyPEM: keyPEM, Key: key}, nil
}
