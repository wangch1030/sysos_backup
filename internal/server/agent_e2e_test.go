// 服务端编排的端到端测试：两台常驻 agent（host-a / host-b）经 mTLS 接入，
// 服务端派发任务——验证核心产品语义：
//
//	host-a 文件备份 → host-b 异机恢复（逐字节一致）
//	host-a 整机镜像 → host-b 异机恢复（逐字节一致）
//	管理 API：agent 列表 / 任务派发 / 令牌鉴权
package server

import (
	"bytes"
	cryptorand "crypto/rand"
	"encoding/json"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"sysos_backup/internal/agentclient"
	"sysos_backup/internal/agentd"
	"sysos_backup/internal/wire"
)

// ---- 脚手架 ----

type agentEnv struct {
	srv     *Server
	addr    string
	caPEM   []byte
	repoKey []byte
}

func newAgentEnv(t *testing.T) *agentEnv {
	t.Helper()
	dir := t.TempDir()
	srv, err := New(Config{Dir: dir, HostName: "localhost"})
	if err != nil {
		t.Fatal(err)
	}
	caPEM, err := os.ReadFile(filepath.Join(dir, "ca.pem"))
	if err != nil {
		t.Fatal(err)
	}
	repoKey := make([]byte, 32)
	if _, err := cryptorand.Read(repoKey); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ln)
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
	return &agentEnv{srv: srv, addr: ln.Addr().String(), caPEM: caPEM, repoKey: repoKey}
}

// startAgent 为主机签发证书并启动常驻 agent 守护进程，等待其注册。
func (e *agentEnv) startAgent(t *testing.T, hostID string) {
	t.Helper()
	pair, err := e.srv.IssueHostKey(hostID)
	if err != nil {
		t.Fatal(err)
	}
	c, err := agentclient.DialAgent(e.addr, hostID, pair.CertPEM, pair.KeyPEM, e.caPEM)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	go agentd.Run(c, hostID, e.repoKey, 0) // 0 = 不限速
	waitFor(t, "agent "+hostID+" 注册", func() bool {
		_, ok := e.srv.agents.get(hostID)
		return ok
	})
}

func waitFor(t *testing.T, what string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for !fn() {
		if time.Now().After(deadline) {
			t.Fatalf("等待 %s 超时", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// submitAndRun 派发任务并等待其结束；失败时 Fatal。
func (e *agentEnv) submitAndRun(t *testing.T, kind, host string, params wire.TaskMsg) *Task {
	t.Helper()
	task, err := e.srv.tasks.Submit(kind, host, params)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "任务 "+task.ID+" 结束", func() bool {
		got, ok := e.srv.tasks.Get(task.ID)
		return ok && (got.Status == TaskDone || got.Status == TaskError)
	})
	final, _ := e.srv.tasks.Get(task.ID)
	if final.Status != TaskDone {
		t.Fatalf("任务 %s（%s→%s）失败: %s", task.ID, kind, host, final.Error)
	}
	return final
}

func resultField(t *testing.T, task *Task, field string) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(task.Result, &m); err != nil {
		t.Fatalf("任务结果解析失败: %v (%s)", err, task.Result)
	}
	v, ok := m[field]
	if !ok {
		t.Fatalf("任务结果缺少 %s: %s", field, task.Result)
	}
	s, ok := v.(string)
	if !ok {
		t.Fatalf("任务结果 %s 不是字符串: %v", field, v)
	}
	return s
}

// ---- 测试 ----

// TestAgentFileBackupCrossHostRestore 验证：服务端派发到 host-a 的文件备份，
// 可以派发到 host-b 恢复（异机恢复），内容逐字节一致。
func TestAgentFileBackupCrossHostRestore(t *testing.T) {
	env := newAgentEnv(t)
	env.startAgent(t, "host-a")
	env.startAgent(t, "host-b")

	srcA := filepath.Join(t.TempDir(), "src")
	want := map[string][]byte{
		"a.txt":     []byte("hello from host-a\n"),
		"sub/b.bin": bytes.Repeat([]byte{0xAB, 0xCD}, 4096),
		"zeros.bin": make([]byte, 1<<20), // 零块：不存储
	}
	for name, data := range want {
		p := filepath.Join(srcA, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// ① 服务端派发文件备份到 host-a
	backupTask := env.submitAndRun(t, "backup", "host-a", wire.TaskMsg{Source: srcA, Tag: "e2e"})
	snapID := resultField(t, backupTask, "snapshot_id")
	// 结果应携带 stats（控制台异常检测依赖它做基线对比）
	var bres map[string]json.RawMessage
	if err := json.Unmarshal(backupTask.Result, &bres); err != nil {
		t.Fatal(err)
	}
	if _, ok := bres["stats"]; !ok {
		t.Fatal("备份结果应携带 stats 字段")
	}

	// ② 服务端把同一快照派发到 host-b 恢复（异机恢复）
	dstB := filepath.Join(t.TempDir(), "restore")
	env.submitAndRun(t, "restore", "host-b", wire.TaskMsg{SnapshotID: snapID, Dest: dstB})
	for name, data := range want {
		got, err := os.ReadFile(filepath.Join(dstB, name))
		if err != nil {
			t.Fatalf("恢复文件 %s 读取失败: %v", name, err)
		}
		if !bytes.Equal(got, data) {
			t.Fatalf("%s 异机恢复内容不一致", name)
		}
	}

	// ③ 服务端索引记录在 host-a 名下（审计面：主机/时间/规模，无内容）
	entries := env.srv.index.List("host-a", "")
	if len(entries) != 1 || entries[0].ID != snapID || entries[0].Tag != "e2e" {
		t.Fatalf("索引不对: %+v", entries)
	}
}

// TestAgentImageCrossHostRestore 验证：host-a 的整机镜像备份可以派发到
// host-b 恢复成另一块"盘"，逐字节一致。
func TestAgentImageCrossHostRestore(t *testing.T) {
	env := newAgentEnv(t)
	env.startAgent(t, "host-a")
	env.startAgent(t, "host-b")

	// 合成"磁盘"：4MiB 文件，中段随机数据（无分区表 → 全盘扫描路径）
	diskPath := filepath.Join(t.TempDir(), "disk.img")
	disk := make([]byte, 4<<20)
	r := rand.New(rand.NewSource(42))
	if _, err := r.Read(disk[512<<10 : 1<<20]); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(diskPath, disk, 0o644); err != nil {
		t.Fatal(err)
	}

	imgTask := env.submitAndRun(t, "image-backup", "host-a", wire.TaskMsg{Device: diskPath, Tag: "img-e2e"})
	imageID := resultField(t, imgTask, "image_id")

	// 镜像元数据已登记到服务端（异机恢复的入口）
	if _, ok := env.srv.images.Get(imageID); !ok {
		t.Fatalf("服务端镜像索引缺少 %s", imageID)
	}

	// 派发到 host-b 恢复成另一块盘
	dstDisk := filepath.Join(t.TempDir(), "restored.img")
	env.submitAndRun(t, "image-restore", "host-b", wire.TaskMsg{ImageID: imageID, Dest: dstDisk})
	got, err := os.ReadFile(dstDisk)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, disk) {
		t.Fatal("整机镜像异机恢复不一致")
	}
}

// TestAdminAPI 验证管理 API：令牌鉴权、agent 列表、HTTP 派发任务。
func TestAdminAPI(t *testing.T) {
	env := newAgentEnv(t)
	env.startAgent(t, "host-a")
	token, err := loadOrCreateAdminToken(env.srv.cfg.Dir)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(env.srv.AdminHandler(token))
	defer ts.Close()

	// 无令牌 → 401
	resp, err := http.Get(ts.URL + "/agents")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("无令牌应 401，实际 %d", resp.StatusCode)
	}

	get := func(path string) (*http.Response, error) {
		req, err := http.NewRequest(http.MethodGet, ts.URL+path, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		return http.DefaultClient.Do(req)
	}

	// agent 列表
	resp, err = get("/agents")
	if err != nil {
		t.Fatal(err)
	}
	var agentsResp struct {
		Agents []AgentInfo `json:"agents"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&agentsResp); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(agentsResp.Agents) != 1 || agentsResp.Agents[0].Host != "host-a" {
		t.Fatalf("agent 列表不对: %+v", agentsResp.Agents)
	}

	// HTTP 派发任务到未接入的主机 → 400
	body, err := json.Marshal(map[string]string{"kind": "backup", "host": "no-such-host", "source": "/tmp"})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/tasks", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("未接入主机应 400，实际 %d", resp.StatusCode)
	}

	// 任务列表（派发失败记录也应可查——此处仅验证接口可用）
	resp, err = get("/tasks")
	if err != nil {
		t.Fatal(err)
	}
	var tasksResp struct {
		Tasks []Task `json:"tasks"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tasksResp); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(tasksResp.Tasks) != 0 {
		t.Fatalf("任务列表应为空: %+v", tasksResp.Tasks)
	}
}

// TestAgentDispatchRateLimit 验证任务级限速字段贯通派发链路且不影响完成
// （限速精度由 internal/ratelimit 单元测试覆盖，这里验证链路可用）。
func TestAgentDispatchRateLimit(t *testing.T) {
	env := newAgentEnv(t)
	env.startAgent(t, "host-a")
	src := filepath.Join(t.TempDir(), "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 1<<20)
	if _, err := cryptorand.Read(data); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "r.bin"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	task := env.submitAndRun(t, "backup", "host-a", wire.TaskMsg{Source: src, RateLimitKB: 256})
	if task.Status != TaskDone {
		t.Fatalf("限速派发任务应完成: %+v", task)
	}
}
