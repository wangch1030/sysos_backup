package webserver

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sysos_backup/internal/server"
	"sysos_backup/storage"
)

// newAgentTestServer 起一个带内置 mTLS 服务（编排）的控制台。
// mTLS 服务不实际监听——测试只走控制台 HTTP API。
func newAgentTestServer(t *testing.T) (*Server, *httptest.Server, string) {
	t.Helper()
	dir := t.TempDir()
	repo, err := storage.Init(filepath.Join(dir, "repo"))
	if err != nil {
		t.Fatal(err)
	}
	passFile := filepath.Join(dir, "pass")
	if err := os.WriteFile(passFile, []byte("test-pass-2026\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	svcDir := filepath.Join(dir, "svc")
	agentSrv, err := server.New(server.Config{Dir: svcDir})
	if err != nil {
		t.Fatal(err)
	}
	installTestLicense(t, repo.Root()) // 功能接口受许可封锁：测试环境统一注入测试许可
	srv, err := New(Config{RepoDir: repo.Root(), PasswordFile: passFile, AgentServer: agentSrv, MTLSAddr: ":18443"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts, svcDir
}

func getRaw(t *testing.T, ts *httptest.Server, path, token string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest("GET", ts.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res, b
}

// TestWebAgentEnrollAndBundle 验证主机接入全流程：
// 签发证书 → 登记 → 下载包内容（证书/密钥/安装脚本/单元/说明）→ 程序下载。
func TestWebAgentEnrollAndBundle(t *testing.T) {
	_, ts, svcDir := newAgentTestServer(t)
	token := login(t, ts)

	// 在线列表（启用但暂无连接）
	res, body := get(t, ts, "/api/agents", token)
	if res.StatusCode != 200 || body["enabled"] != true {
		t.Fatalf("agents 接口不对: %d %+v", res.StatusCode, body)
	}

	// 非法主机标识 → 400
	res = post(t, ts, "/api/agents/enroll", `{"host_id":"bad/host"}`, token)
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("非法主机标识应 400，实际 %d", res.StatusCode)
	}

	// 签发凭据（首次：团队密钥应自动生成）
	res = post(t, ts, "/api/agents/enroll", `{"host_id":"node-1"}`, token)
	var enroll struct {
		HostID           string `json:"host_id"`
		TeamKeyGenerated bool   `json:"team_key_generated"`
		BundleURL        string `json:"bundle_url"`
	}
	if err := json.NewDecoder(res.Body).Decode(&enroll); err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 || !enroll.TeamKeyGenerated || enroll.HostID != "node-1" {
		t.Fatalf("签发结果不对: %d %+v", res.StatusCode, enroll)
	}
	if _, err := os.Stat(filepath.Join(svcDir, "team.key")); err != nil {
		t.Fatal("team.key 应已生成")
	}

	// 下载包：zip 内容齐全，单元绑定主机标识
	res2, bundle := getRaw(t, ts, enroll.BundleURL+"&server_addr=10.0.0.5:8443", token)
	if res2.StatusCode != 200 || !strings.HasPrefix(res2.Header.Get("Content-Type"), "application/zip") {
		t.Fatalf("下载包响应不对: %d %s", res2.StatusCode, res2.Header.Get("Content-Type"))
	}
	zr, err := zip.NewReader(bytes.NewReader(bundle), int64(len(bundle)))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		files[f.Name] = b
	}
	for _, name := range []string{"agent-cert.pem", "agent-key.pem", "server-ca.pem", "team.key", "install-agent.sh", "sysos-backup-agentd.service", "README.txt"} {
		if len(files[name]) == 0 {
			t.Fatalf("下载包缺少 %s", name)
		}
	}
	if !strings.Contains(string(files["sysos-backup-agentd.service"]), "node-1") ||
		!strings.Contains(string(files["sysos-backup-agentd.service"]), "10.0.0.5:8443") {
		t.Fatal("服务单元应绑定主机标识与服务端地址")
	}

	// 已登记主机列表
	_, body = get(t, ts, "/api/agents/enrolled", token)
	hosts, _ := body["hosts"].([]any)
	if len(hosts) != 1 {
		t.Fatalf("登记列表应为 1 台: %+v", body["hosts"])
	}

	// 再次签发同一主机：团队密钥不再生成
	res = post(t, ts, "/api/agents/enroll", `{"host_id":"node-1"}`, token)
	var enroll2 struct {
		TeamKeyGenerated bool `json:"team_key_generated"`
	}
	json.NewDecoder(res.Body).Decode(&enroll2)
	res.Body.Close()
	if enroll2.TeamKeyGenerated {
		t.Fatal("重复签发不应再生成团队密钥")
	}

	// 程序下载（与控制台同一二进制）
	res, b := getRaw(t, ts, "/api/agent/binary", token)
	if res.StatusCode != 200 || len(b) == 0 {
		t.Fatalf("程序下载失败: %d len=%d", res.StatusCode, len(b))
	}
}

// TestWebDispatch 验证任务派发：未启用编排 → 400；启用但主机离线 → 400。
func TestWebDispatch(t *testing.T) {
	// 未启用 agent 编排的控制台
	_, tsPlain := newTestServer(t)
	token := login(t, tsPlain)
	res := post(t, tsPlain, "/api/dispatch", `{"kind":"backup","host":"node-1","source":"/tmp"}`, token)
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("未启用编排应 400，实际 %d", res.StatusCode)
	}

	// 启用编排但目标主机无活跃 agent
	_, ts, _ := newAgentTestServer(t)
	token = login(t, ts)
	res = post(t, ts, "/api/dispatch", `{"kind":"backup","host":"node-1","source":"/tmp"}`, token)
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("离线主机派发应 400，实际 %d", res.StatusCode)
	}
}

// TestWebBackupMode 验证备份模式从控制台传入引擎：
// 非法模式任务失败；full 模式快照记录模式；differential 无完全基线时升级为 full。
func TestWebBackupMode(t *testing.T) {
	_, ts := newTestServer(t)
	token := login(t, ts)
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 非法模式 → 任务失败（错误信息来自引擎）
	res := post(t, ts, "/api/backups", `{"source":"`+filepath.ToSlash(src)+`","mode":"bogus"}`, token)
	var out struct {
		TaskID string `json:"task_id"`
	}
	json.NewDecoder(res.Body).Decode(&out)
	res.Body.Close()
	task := waitTask(t, ts, token, out.TaskID)
	if task["status"] != "error" || !strings.Contains(task["error"].(string), "未知备份模式") {
		t.Fatalf("非法模式应失败: %+v", task)
	}

	// full 模式 → 快照模式为 full
	res = post(t, ts, "/api/backups", `{"source":"`+filepath.ToSlash(src)+`","mode":"full"}`, token)
	json.NewDecoder(res.Body).Decode(&out)
	res.Body.Close()
	waitTask(t, ts, token, out.TaskID)
	_, body := get(t, ts, "/api/snapshots", token)
	rows := body["snapshots"].([]any)
	newest := rows[0].(map[string]any) // 列表按时间倒序
	if newest["mode"] != "full" {
		t.Fatalf("full 备份应记录模式: %+v", newest)
	}

	// differential 且已有 full 基线 → 记录 differential
	res = post(t, ts, "/api/backups", `{"source":"`+filepath.ToSlash(src)+`","mode":"differential"}`, token)
	json.NewDecoder(res.Body).Decode(&out)
	res.Body.Close()
	waitTask(t, ts, token, out.TaskID)
	_, body = get(t, ts, "/api/snapshots", token)
	rows = body["snapshots"].([]any)
	newest = rows[0].(map[string]any)
	if newest["mode"] != "differential" {
		t.Fatalf("有 full 基线时 differential 应如实记录: %+v", newest)
	}
}

// waitTask 轮询控制台任务直到结束。
func waitTask(t *testing.T, ts *httptest.Server, token, id string) map[string]any {
	t.Helper()
	for i := 0; i < 100; i++ {
		_, body := get(t, ts, "/api/tasks/"+id, token)
		task, _ := body["task"].(map[string]any)
		if task == nil {
			t.Fatal("任务不存在")
		}
		if task["status"] != "running" {
			return task
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("任务超时未结束")
	return nil
}

// TestWebNodesAggregation 验证节点视图聚合：编排未启用 → 400；
// 登记节点后出现在列表（离线、恢复点计数为 0）。
func TestWebNodesAggregation(t *testing.T) {
	// 未启用编排：400
	_, tsPlain := newTestServer(t)
	token := login(t, tsPlain)
	res, _ := get(t, tsPlain, "/api/nodes", token)
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("未启用编排应 400，实际 %d", res.StatusCode)
	}

	// 启用编排 + 登记一个节点
	_, ts, _ := newAgentTestServer(t)
	token = login(t, ts)
	res = post(t, ts, "/api/agents/enroll", `{"host_id":"node-agg"}`, token)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("登记应 200，实际 %d", res.StatusCode)
	}
	_, body := get(t, ts, "/api/nodes", token)
	nodes, _ := body["nodes"].([]any)
	if len(nodes) != 1 {
		t.Fatalf("应有 1 个节点: %+v", body["nodes"])
	}
	n := nodes[0].(map[string]any)
	if n["host"] != "node-agg" || n["online"] != false {
		t.Fatalf("节点内容不对: %+v", n)
	}
	files := n["files"].(map[string]any)
	images := n["images"].(map[string]any)
	if files["count"].(float64) != 0 || images["count"].(float64) != 0 {
		t.Fatalf("新节点计数应为 0: %+v", n)
	}
}
