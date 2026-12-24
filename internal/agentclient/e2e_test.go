package agentclient

import (
	"bytes"
	"crypto/rand"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sysos_backup/backup"
	"sysos_backup/internal/server"
)

// ---- 测试脚手架 ----

// testEnv 搭建一套完整的"服务端 + agent 证书 + 仓库密钥"环境。
type testEnv struct {
	addr      string
	caPEM     []byte
	agentCert []byte
	agentKey  []byte
	repoKey   []byte
	dir       string
	srv       *server.Server
}

func newTestEnv(t *testing.T, allowedHosts ...string) *testEnv {
	t.Helper()
	dir := t.TempDir()

	// 服务端（首启自动生成 CA 与服务端证书）
	srv, err := server.New(server.Config{Dir: dir, HostName: "localhost", AllowedHosts: allowedHosts})
	if err != nil {
		t.Fatal(err)
	}
	caPEM, err := os.ReadFile(filepath.Join(dir, "ca.pem"))
	if err != nil {
		t.Fatal(err)
	}

	// agent 证书（CN = test-host）
	hostPair, err := srv.IssueHostKey("test-host")
	if err != nil {
		t.Fatal(err)
	}

	// 仓库密钥（32 字节随机，等价于 key-export 的输出）
	repoKey := make([]byte, 32)
	if _, err := rand.Read(repoKey); err != nil {
		t.Fatal(err)
	}

	// 监听随机端口
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ln)

	// 等待服务就绪
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, err := net.DialTimeout("tcp", ln.Addr().String(), 200*time.Millisecond)
		if err == nil {
			c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("服务端未就绪")
		}
		time.Sleep(50 * time.Millisecond)
	}

	return &testEnv{
		addr:      ln.Addr().String(),
		caPEM:     caPEM,
		agentCert: hostPair.CertPEM,
		agentKey:  hostPair.KeyPEM,
		repoKey:   repoKey,
		dir:       dir,
		srv:       srv,
	}
}

func (e *testEnv) dial(t *testing.T, hostID string) *Client {
	t.Helper()
	c, err := Dial(e.addr, hostID, e.agentCert, e.agentKey, e.caPEM)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// remoteRepo 用测试密钥构造远程仓库。
func (e *testEnv) remoteRepo(t *testing.T, c *Client, source string) *RemoteRepository {
	t.Helper()
	repo, err := NewRemoteRepository(c, e.repoKey, "test-host", source)
	if err != nil {
		t.Fatal(err)
	}
	return repo
}

func writeTree(t *testing.T, root string, files map[string][]byte) {
	t.Helper()
	for name, data := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// ---- 端到端测试 ----

// TestRemoteBackupRestoreE2E 是全链路回归：
// agent（本地压缩加密）→ mTLS 服务端（只见密文）→ 恢复 → 逐字节比对，
// 并验证增量基线（二次备份零读取零写入）跨进程可用。
func TestRemoteBackupRestoreE2E(t *testing.T) {
	env := newTestEnv(t)
	src := filepath.Join(t.TempDir(), "src")
	writeTree(t, src, map[string][]byte{
		"a.txt":     []byte("hello remote backup\n"),
		"sub/b.bin": bytes.Repeat([]byte{0x01, 0x02}, 1000),
		"zeros.bin": make([]byte, 1<<20), // 零块：不落盘不上传
	})

	c := env.dial(t, "test-host")
	repo := env.remoteRepo(t, c, src)

	snap, err := backup.BackupWith(repo, src, "first", backup.Options{Host: "test-host"})
	if err != nil {
		t.Fatal(err)
	}
	if snap.Stats.ChunksNew == 0 {
		t.Fatal("应有新块")
	}
	if snap.Stats.ZeroBytes < 1<<20 {
		t.Fatalf("零块应被识别: %+v", snap.Stats)
	}

	// 服务端索引应列出该恢复点（含 tag 与统计），但不含任何路径/内容
	entries, err := c.List("test-host", src)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].ID != snap.ID || entries[0].Files != 3 || entries[0].Tag != "first" {
		t.Fatalf("索引不对: %+v", entries)
	}

	// 服务端存储里不应出现明文
	assertNoPlaintext(t, env.dir, []byte("hello remote backup"), []byte("sub/b.bin"))

	// 恢复（同一密钥）→ 逐字节比对
	dst := filepath.Join(t.TempDir(), "restore")
	files, _, err := backup.Restore(repo, snap.ID, dst)
	if err != nil {
		t.Fatal(err)
	}
	if files != 3 {
		t.Fatalf("恢复文件数 %d", files)
	}
	for name, want := range map[string][]byte{
		"a.txt":     []byte("hello remote backup\n"),
		"sub/b.bin": bytes.Repeat([]byte{0x01, 0x02}, 1000),
		"zeros.bin": make([]byte, 1<<20),
	} {
		got, err := os.ReadFile(filepath.Join(dst, name))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("%s 恢复内容不一致", name)
		}
	}

	// 第二次备份：零读取、零写入（增量基线来自解密后的上一个快照）
	snap2, err := backup.BackupWith(repo, src, "second", backup.Options{Host: "test-host"})
	if err != nil {
		t.Fatal(err)
	}
	if snap2.Stats.FilesUnchanged != 3 || snap2.Stats.BytesScanned != 0 || snap2.Stats.BytesUploaded != 0 {
		t.Fatalf("二次备份应全部复用: %+v", snap2.Stats)
	}

	// remote-images 语义：按主机+源过滤
	all, err := c.List("", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("全量列表应为 2 个恢复点: %+v", all)
	}
}

// TestRemoteAgentSideEncryption 验证 E2E：服务端块与索引里都找不到明文，
// 索引只有标识与统计。
func TestRemoteAgentSideEncryption(t *testing.T) {
	env := newTestEnv(t)
	src := filepath.Join(t.TempDir(), "src")
	secret := "TOP-SECRET-PAYROLL-DATA-2026"
	writeTree(t, src, map[string][]byte{"payroll.txt": []byte(secret)})

	c := env.dial(t, "test-host")
	repo := env.remoteRepo(t, c, src)
	if _, err := backup.BackupWith(repo, src, "", backup.Options{Host: "test-host"}); err != nil {
		t.Fatal(err)
	}

	// 遍历服务端全部落盘文件（.bin 块与文档）：必须是密文
	err := filepath.WalkDir(env.dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".bin") {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if bytes.Contains(b, []byte(secret)) {
			t.Errorf("%s 中出现明文", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// index.json 不应有明文路径/内容
	indexBytes, err := os.ReadFile(filepath.Join(env.dir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(indexBytes, []byte("payroll")) || bytes.Contains(indexBytes, []byte(secret)) {
		t.Fatal("索引中出现明文路径/内容")
	}
	// 但索引应包含可运维的元数据（主机、时间、规模）
	if !strings.Contains(string(indexBytes), `"host": "test-host"`) {
		t.Fatal("索引应保留主机标识以便审计")
	}
}

// TestRemoteRestoreWithWrongKey 验证密钥不匹配的 agent 解不开别人的快照。
func TestRemoteRestoreWithWrongKey(t *testing.T) {
	env := newTestEnv(t)
	src := filepath.Join(t.TempDir(), "src")
	writeTree(t, src, map[string][]byte{"a.txt": []byte("data-a")})

	c := env.dial(t, "test-host")
	repo := env.remoteRepo(t, c, src)
	snap, err := backup.BackupWith(repo, src, "", backup.Options{Host: "test-host"})
	if err != nil {
		t.Fatal(err)
	}

	// 换一把密钥的 agent：拉文档能成功（服务端不校验密钥），但解密必须失败
	otherKey := make([]byte, 32)
	if _, err := rand.Read(otherKey); err != nil {
		t.Fatal(err)
	}
	repo2, err := NewRemoteRepository(c, otherKey, "test-host", src)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo2.LoadSnapshot(snap.ID); err == nil {
		t.Fatal("错误密钥应解密失败")
	}
}

// TestRemoteHostNotAuthorized 验证 --allow 白名单外的主机被拒绝。
func TestRemoteHostNotAuthorized(t *testing.T) {
	env := newTestEnv(t, "known-host")
	pair, err := env.srv.IssueHostKey("unknown-host")
	if err != nil {
		t.Fatal(err)
	}
	c, err := Dial(env.addr, "unknown-host", pair.CertPEM, pair.KeyPEM, env.caPEM)
	if err == nil {
		c.Close()
		t.Fatal("白名单外的主机应被拒绝")
	}
	// 白名单内的主机正常
	pair2, err := env.srv.IssueHostKey("known-host")
	if err != nil {
		t.Fatal(err)
	}
	c2, err := Dial(env.addr, "known-host", pair2.CertPEM, pair2.KeyPEM, env.caPEM)
	if err != nil {
		t.Fatalf("白名单内主机应可接入: %v", err)
	}
	c2.Close()
}

// TestRemoteHelloHostMismatch 验证 hello 的主机标识与证书 CN 不一致时被拒。
func TestRemoteHelloHostMismatch(t *testing.T) {
	env := newTestEnv(t)
	c, err := Dial(env.addr, "someone-else", env.agentCert, env.agentKey, env.caPEM)
	if err == nil {
		c.Close()
		t.Fatal("主机标识与证书 CN 不一致应被拒绝")
	}
}

// assertNoPlaintext 扫描服务端目录下所有文件，确认不含给定明文片段。
func assertNoPlaintext(t *testing.T, dir string, probes ...[]byte) {
	t.Helper()
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		for _, probe := range probes {
			if bytes.Contains(b, probe) {
				t.Errorf("%s 中出现明文 %q", p, probe)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
