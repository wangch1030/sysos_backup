package webserver

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"sysos_backup/storage"
)

// eventCapture 收集 webhook 收到的事件。
type eventCapture struct {
	mu     sync.Mutex
	events []map[string]any
}

func (c *eventCapture) handler(w http.ResponseWriter, r *http.Request) {
	var ev map[string]any
	_ = json.NewDecoder(r.Body).Decode(&ev)
	c.mu.Lock()
	c.events = append(c.events, ev)
	c.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

func (c *eventCapture) waitKind(t *testing.T, kind, level string, timeout time.Duration) map[string]any {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		for _, ev := range c.events {
			if ev["kind"] == kind && ev["level"] == level {
				c.mu.Unlock()
				return ev
			}
		}
		c.mu.Unlock()
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("等待 %s/%s 事件超时（已收 %d 条）", kind, level, len(c.events))
	return nil
}

func (c *eventCapture) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.events)
}

// newNotifyTestServer 起一个带临时仓库与固定口令的控制台，返回仓库目录。
func newNotifyTestServer(t *testing.T) (*Server, *httptest.Server, string) {
	t.Helper()
	dir := t.TempDir()
	repoDir := filepath.Join(dir, "repo")
	if _, err := storage.Init(repoDir); err != nil {
		t.Fatal(err)
	}
	passFile := filepath.Join(dir, "pass")
	if err := os.WriteFile(passFile, []byte("test-pass-2026\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	installTestLicense(t, repoDir) // 功能接口受许可封锁：测试环境统一注入测试许可
	srv, err := New(Config{RepoDir: repoDir, PasswordFile: passFile})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts, repoDir
}

// TestWebNotifyAPI 验证通知设置闭环：默认关闭 → 保存配置（口令打码/保留）→
// 测试发送 → 失败任务接线告警 → 成功通知开关。
func TestWebNotifyAPI(t *testing.T) {
	cap := &eventCapture{}
	hook := httptest.NewServer(http.HandlerFunc(cap.handler))
	defer hook.Close()

	_, ts, repoDir := newNotifyTestServer(t)
	token := login(t, ts)

	// 默认：未启用
	_, body := get(t, ts, "/api/notify", token)
	if body == nil {
		t.Fatal("GET /api/notify 失败")
	}

	// 启用但无渠道 → 400
	res := post(t, ts, "/api/notify", `{"enabled":true}`, token)
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("无渠道应 400，实际 %d", res.StatusCode)
	}

	// 保存 webhook + 邮件配置
	cfgBody := `{"enabled":true,"notify_on_success":false,` +
		`"webhook":{"url":"` + hook.URL + `"},` +
		`"email":{"smtp_host":"smtp.example.com","smtp_port":587,"from":"backup@example.com","to":["ops@example.com"],"username":"u","password":"secret-pass"}}`
	res = post(t, ts, "/api/notify", cfgBody, token)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("保存配置应 200，实际 %d", res.StatusCode)
	}

	// 读回：邮件口令打码
	_, body = get(t, ts, "/api/notify", token)
	email := body["config"].(map[string]any)["email"].(map[string]any)
	if email["password"] != "******" {
		t.Fatalf("口令应打码: %v", email["password"])
	}

	// 打码占位提交 = 保留原口令：磁盘上仍是 secret-pass
	masked := `{"enabled":true,"webhook":{"url":"` + hook.URL + `"},"email":{"smtp_host":"smtp.example.com","smtp_port":587,"from":"backup@example.com","to":["ops@example.com"],"username":"u","password":"******"}}`
	res = post(t, ts, "/api/notify", masked, token)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("打码保留应 200，实际 %d", res.StatusCode)
	}
	persisted, err := os.ReadFile(filepath.Join(repoDir, "notify.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(persisted, []byte("secret-pass")) {
		t.Fatal("提交打码占位后应保留原口令")
	}

	// 测试发送：webhook 应成功；邮件指向不可达主机应报失败但不拖垮整体
	res = post(t, ts, "/api/notify/test", `{}`, token)
	var testOut struct {
		OK      bool              `json:"ok"`
		Results map[string]string `json:"results"`
	}
	json.NewDecoder(res.Body).Decode(&testOut)
	res.Body.Close()
	if res.StatusCode != http.StatusOK || !testOut.OK {
		t.Fatalf("任一渠道成功即应 200，实际 %d", res.StatusCode)
	}
	if testOut.Results["webhook"] != "ok" {
		t.Fatalf("webhook 渠道应成功: %v", testOut.Results)
	}
	if testOut.Results["email"] == "ok" {
		t.Fatal("不可达的 SMTP 主机应报失败")
	}
	cap.waitKind(t, "test", "info", 3*time.Second)

	// 接线：失败任务（非法备份模式）→ 告警 → webhook 收到 error 事件
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	res = post(t, ts, "/api/backups", `{"source":"`+filepath.ToSlash(src)+`","mode":"bogus"}`, token)
	var out struct {
		TaskID string `json:"task_id"`
	}
	json.NewDecoder(res.Body).Decode(&out)
	res.Body.Close()
	waitTask(t, ts, token, out.TaskID) // 等任务失败落定
	cap.waitKind(t, "backup", "error", 5*time.Second)

	// 成功通知默认关闭：跑一个成功备份，不应产生 info 事件
	before := cap.count()
	res = post(t, ts, "/api/backups", `{"source":"`+filepath.ToSlash(src)+`"}`, token)
	json.NewDecoder(res.Body).Decode(&out)
	res.Body.Close()
	waitTask(t, ts, token, out.TaskID)
	time.Sleep(600 * time.Millisecond) // 给异步通知一点时间
	if cap.count() != before {
		t.Fatal("成功通知默认关闭，不应外发")
	}

	// 打开成功通知 → 再来一次成功备份 → 收到 info 事件
	res = post(t, ts, "/api/notify", `{"enabled":true,"notify_on_success":true,"webhook":{"url":"`+hook.URL+`"}}`, token)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("保存应 200，实际 %d", res.StatusCode)
	}
	before = cap.count()
	res = post(t, ts, "/api/backups", `{"source":"`+filepath.ToSlash(src)+`"}`, token)
	json.NewDecoder(res.Body).Decode(&out)
	res.Body.Close()
	waitTask(t, ts, token, out.TaskID)
	cap.waitKind(t, "backup", "info", 5*time.Second)
	if cap.count() <= before {
		t.Fatal("开启成功通知后应外发 info 事件")
	}
}
