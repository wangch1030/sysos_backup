package webserver

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sysos_backup/storage"
)

// newTestServer 起一个带临时仓库与固定口令的控制台。
func newTestServer(t *testing.T) (*Server, *httptest.Server) {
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
	installTestLicense(t, repo.Root()) // 功能接口受许可封锁：测试环境统一注入测试许可
	srv, err := New(Config{RepoDir: repo.Root(), PasswordFile: passFile})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts
}

func post(t *testing.T, ts *httptest.Server, path, body, token string) *http.Response {
	t.Helper()
	req, err := http.NewRequest("POST", ts.URL+path, bytes.NewBufferString(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func get(t *testing.T, ts *httptest.Server, path, token string) (*http.Response, map[string]any) {
	t.Helper()
	req, err := http.NewRequest("GET", ts.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if res.StatusCode == 200 {
		_ = json.NewDecoder(res.Body).Decode(&body)
	}
	res.Body.Close()
	return res, body
}

func login(t *testing.T, ts *httptest.Server) string {
	t.Helper()
	return loginWith(t, ts, "admin", "test-pass-2026")
}

// loginWith 以指定账密登录，返回 token。
func loginWith(t *testing.T, ts *httptest.Server, user, pass string) string {
	t.Helper()
	res := post(t, ts, "/api/login", fmt.Sprintf(`{"username":%q,"password":%q}`, user, pass), "")
	if res.StatusCode != 200 {
		t.Fatalf("登录失败(%s): %d", user, res.StatusCode)
	}
	var out struct {
		Token string `json:"token"`
	}
	json.NewDecoder(res.Body).Decode(&out)
	res.Body.Close()
	return out.Token
}

func TestWebAuth(t *testing.T) {
	_, ts := newTestServer(t)

	// 未登录访问 API → 401
	res, _ := get(t, ts, "/api/overview", "")
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("want 401, got %d", res.StatusCode)
	}
	// 错误口令 → 401
	res = post(t, ts, "/api/login", `{"password":"wrong"}`, "")
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("错误口令应 401, got %d", res.StatusCode)
	}
	// 正确口令 → token；带 token 访问 → 200
	token := login(t, ts)
	res, body := get(t, ts, "/api/overview", token)
	if res.StatusCode != 200 || body["version"] == nil {
		t.Fatalf("登录后 overview 应 200: %d %+v", res.StatusCode, body)
	}
	// 静态页无需登录
	res2, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer res2.Body.Close()
	if res2.StatusCode != 200 {
		t.Fatalf("首页应 200, got %d", res2.StatusCode)
	}
	buf := new(bytes.Buffer)
	buf.ReadFrom(res2.Body)
	if !strings.Contains(buf.String(), "sysos_backup") {
		t.Fatal("首页内容不对")
	}
}

func TestWebBackupTaskFlow(t *testing.T) {
	srv, ts := newTestServer(t)
	token := login(t, ts)

	// 准备备份源
	src := filepath.Join(t.TempDir(), "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("web console test data\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 创建备份任务
	res := post(t, ts, "/api/backups", `{"source":"`+filepath.ToSlash(src)+`","tag":"web"}`, token)
	if res.StatusCode != http.StatusAccepted {
		t.Fatalf("want 202, got %d", res.StatusCode)
	}
	var out struct {
		TaskID string `json:"task_id"`
	}
	json.NewDecoder(res.Body).Decode(&out)
	res.Body.Close()

	// 轮询到完成
	deadline := time.Now().Add(20 * time.Second)
	var task map[string]any
	for time.Now().Before(deadline) {
		_, body := get(t, ts, "/api/tasks/"+out.TaskID, token)
		task = body["task"].(map[string]any)
		if task["status"] == "done" || task["status"] == "error" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if task["status"] != "done" {
		t.Fatalf("备份任务应完成: %+v", task)
	}
	result := task["result"].(map[string]any)
	if result["snapshot_id"] == nil {
		t.Fatalf("结果应含 snapshot_id: %+v", result)
	}

	// 快照出现在列表与概览
	_, body := get(t, ts, "/api/snapshots", token)
	snaps := body["snapshots"].([]any)
	if len(snaps) != 1 {
		t.Fatalf("应有 1 个快照: %+v", snaps)
	}
	_, body = get(t, ts, "/api/overview", token)
	if body["snapshots"].(map[string]any)["count"].(float64) != 1 {
		t.Fatalf("概览快照数不对: %+v", body["snapshots"])
	}

	// 创建恢复任务并轮询
	dest := filepath.Join(t.TempDir(), "restore")
	res = post(t, ts, "/api/restores", `{"snapshot_id":"`+result["snapshot_id"].(string)+`","dest":"`+filepath.ToSlash(dest)+`"}`, token)
	if res.StatusCode != http.StatusAccepted {
		t.Fatalf("恢复任务创建失败: %d", res.StatusCode)
	}
	json.NewDecoder(res.Body).Decode(&out)
	res.Body.Close()
	for time.Now().Before(deadline) {
		_, body := get(t, ts, "/api/tasks/"+out.TaskID, token)
		task = body["task"].(map[string]any)
		if task["status"] == "done" || task["status"] == "error" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if task["status"] != "done" {
		t.Fatalf("恢复任务应完成: %+v", task)
	}
	got, err := os.ReadFile(filepath.Join(dest, "a.txt"))
	if err != nil || string(got) != "web console test data\n" {
		t.Fatalf("恢复内容不一致: %q %v", got, err)
	}

	// 校验任务
	res = post(t, ts, "/api/verifies", `{}`, token)
	json.NewDecoder(res.Body).Decode(&out)
	res.Body.Close()
	for time.Now().Before(deadline) {
		_, body := get(t, ts, "/api/tasks/"+out.TaskID, token)
		task = body["task"].(map[string]any)
		if task["status"] == "done" || task["status"] == "error" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if task["status"] != "done" {
		t.Fatalf("校验任务应完成: %+v", task)
	}
	if task["result"].(map[string]any)["ok"] != true {
		t.Fatalf("校验应通过: %+v", task["result"])
	}

	// 主机列表含该主机
	_, body = get(t, ts, "/api/hosts", token)
	hosts := body["hosts"].([]any)
	if len(hosts) != 1 {
		t.Fatalf("应有 1 个主机: %+v", hosts)
	}
	_ = srv
}

func TestWebSnapshotDetail(t *testing.T) {
	srv, ts := newTestServer(t)
	token := login(t, ts)
	src := filepath.Join(t.TempDir(), "src")
	os.MkdirAll(src, 0o755)
	os.WriteFile(filepath.Join(src, "x.bin"), bytes.Repeat([]byte{9}, 4096), 0o644)

	res := post(t, ts, "/api/backups", `{"source":"`+filepath.ToSlash(src)+`"}`, token)
	var out struct {
		TaskID string `json:"task_id"`
	}
	json.NewDecoder(res.Body).Decode(&out)
	res.Body.Close()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		_, body := get(t, ts, "/api/tasks/"+out.TaskID, token)
		if body["task"].(map[string]any)["status"] != "running" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	_, body := get(t, ts, "/api/snapshots", token)
	id := body["snapshots"].([]any)[0].(map[string]any)["id"].(string)

	res2, body2 := get(t, ts, "/api/snapshots/"+id, token)
	if res2.StatusCode != 200 {
		t.Fatalf("详情应 200: %d", res2.StatusCode)
	}
	files := body2["files"].([]any)
	if len(files) != 1 {
		t.Fatalf("文件清单不对: %+v", files)
	}
	// 不存在的快照 → 404
	res3, _ := get(t, ts, "/api/snapshots/20260101-000000-ffff", token)
	if res3.StatusCode != http.StatusNotFound {
		t.Fatalf("不存在快照应 404, got %d", res3.StatusCode)
	}
	_ = srv
}

func TestWebSchedulesAndAlerts(t *testing.T) {
	srv, ts := newTestServer(t)
	token := login(t, ts)

	src := filepath.Join(t.TempDir(), "src")
	os.MkdirAll(src, 0o755)
	os.WriteFile(filepath.Join(src, "s.txt"), []byte("scheduled backup data\n"), 0o644)

	// 创建一条 1 秒周期的策略
	res := post(t, ts, "/api/schedules", `{"name":"每1秒","source":"`+filepath.ToSlash(src)+`","tag":"sched","interval_sec":1}`, token)
	if res.StatusCode != http.StatusAccepted {
		t.Fatalf("创建策略失败: %d", res.StatusCode)
	}
	res.Body.Close()

	// 启动调度器（tick 调小以便测试）
	srv.tick = 50 * time.Millisecond
	srv.Start()
	defer srv.Stop()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		_, body := get(t, ts, "/api/snapshots", token)
		if len(body["snapshots"].([]any)) >= 1 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	_, body := get(t, ts, "/api/snapshots", token)
	if len(body["snapshots"].([]any)) < 1 {
		t.Fatal("调度应触发备份并产生快照")
	}

	// 列表与开关
	_, body = get(t, ts, "/api/schedules", token)
	schs := body["schedules"].([]any)
	if len(schs) != 1 {
		t.Fatalf("策略列表: %+v", schs)
	}
	id := schs[0].(map[string]any)["id"].(string)
	res = post(t, ts, "/api/schedules/"+id+"/toggle", `{"enabled":false}`, token)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("toggle 失败: %d", res.StatusCode)
	}
	res = post(t, ts, "/api/schedules/"+id+"/toggle", `{"enabled":true}`, token)
	res.Body.Close()
	res = post(t, ts, "/api/schedules/"+id+"/toggle", `{"enabled":false}`, token)
	res.Body.Close()

	// 删除
	req, _ := http.NewRequest("DELETE", ts.URL+"/api/schedules/"+id, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resDel, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resDel.Body.Close()
	if resDel.StatusCode != 200 {
		t.Fatalf("删除失败: %d", resDel.StatusCode)
	}

	// 失败任务应产生告警
	res = post(t, ts, "/api/backups", `{"source":"`+filepath.ToSlash(t.TempDir())+`/no-such-dir"}`, token)
	var out struct {
		TaskID string `json:"task_id"`
	}
	json.NewDecoder(res.Body).Decode(&out)
	res.Body.Close()
	for time.Now().Before(deadline) {
		_, body := get(t, ts, "/api/tasks/"+out.TaskID, token)
		if body["task"].(map[string]any)["status"] != "running" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	_, body = get(t, ts, "/api/alerts", token)
	alerts := body["alerts"].([]any)
	if len(alerts) < 1 {
		t.Fatalf("失败任务应产生告警: %+v", body["alerts"])
	}
}

// TestWebStaticAssets 回归：静态资源必须返回自身内容（曾出现路径双重前缀
// 导致所有 /static/* 都回退到 index.html，页面裸奔、JS 不加载）。
func TestWebStaticAssets(t *testing.T) {
	_, ts := newTestServer(t)
	res, err := http.Get(ts.URL + "/static/style.css")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("style.css 应 200, got %d", res.StatusCode)
	}
	if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/css") {
		t.Fatalf("style.css Content-Type 应为 text/css, got %q", ct)
	}
	body := new(bytes.Buffer)
	body.ReadFrom(res.Body)
	if !strings.Contains(body.String(), "table-wrap") {
		t.Fatal("style.css 内容不对（疑似回退到 index.html）")
	}

	res2, err := http.Get(ts.URL + "/static/app.js")
	if err != nil {
		t.Fatal(err)
	}
	defer res2.Body.Close()
	if ct := res2.Header.Get("Content-Type"); !strings.Contains(ct, "javascript") && !strings.Contains(ct, "ecmascript") {
		t.Fatalf("app.js Content-Type 应为 javascript, got %q", ct)
	}
	body2 := new(bytes.Buffer)
	body2.ReadFrom(res2.Body)
	if !strings.Contains(body2.String(), "renderSchedules") {
		t.Fatal("app.js 内容不对（疑似回退到 index.html）")
	}

	// 首页与 SPA 回退
	res3, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer res3.Body.Close()
	body3 := new(bytes.Buffer)
	body3.ReadFrom(res3.Body)
	if !strings.Contains(body3.String(), "<title>sysos_backup") {
		t.Fatal("首页内容不对")
	}
}
