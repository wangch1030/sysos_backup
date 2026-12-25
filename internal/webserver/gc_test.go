package webserver

import (
	"encoding/json"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"sysos_backup/backup"
	"sysos_backup/storage"
)

func del(t *testing.T, ts *httptest.Server, path, token string) *http.Response {
	t.Helper()
	req, err := http.NewRequest("DELETE", ts.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// TestWebSnapshotDeleteAndGC 验证控制台闭环：备份 → 删除恢复点 →
// GC 回收孤儿块 → 重复删除报错。
func TestWebSnapshotDeleteAndGC(t *testing.T) {
	_, ts := newTestServer(t)
	token := login(t, ts)
	src := filepath.Join(t.TempDir(), "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 200<<10)
	if _, err := rand.New(rand.NewSource(3)).Read(data); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "f.bin"), data, 0o644); err != nil {
		t.Fatal(err)
	}

	res := post(t, ts, "/api/backups", `{"source":"`+filepath.ToSlash(src)+`"}`, token)
	var out struct {
		TaskID string `json:"task_id"`
	}
	json.NewDecoder(res.Body).Decode(&out)
	res.Body.Close()
	task := waitTask(t, ts, token, out.TaskID)
	if task["status"] != "done" {
		t.Fatalf("备份失败: %+v", task)
	}
	snapID := task["result"].(map[string]any)["snapshot_id"].(string)

	// 删除恢复点
	res = del(t, ts, "/api/snapshots/"+snapID, token)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("删除快照应 200，实际 %d", res.StatusCode)
	}

	// GC 回收其孤儿块
	res = post(t, ts, "/api/gc", `{}`, token)
	json.NewDecoder(res.Body).Decode(&out)
	res.Body.Close()
	task = waitTask(t, ts, token, out.TaskID)
	if task["status"] != "done" {
		t.Fatalf("GC 失败: %+v", task)
	}
	result := task["result"].(map[string]any)
	if result["orphans"].(float64) == 0 || result["deleted"].(float64) == 0 {
		t.Fatalf("GC 应回收孤儿块: %+v", result)
	}

	// 重复删除 → 400
	res = del(t, ts, "/api/snapshots/"+snapID, token)
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("重复删除应 400，实际 %d", res.StatusCode)
	}
}

// TestWebApplyRetention 验证保留策略：只留最近 N 份，多余文档删除，
// 其独有块随后可被 GC 回收。
func TestWebApplyRetention(t *testing.T) {
	srv, _ := newTestServer(t)
	src := filepath.Join(t.TempDir(), "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	a := filepath.Join(src, "a.txt")
	// 三次备份，每次内容不同 → 各自产生新块
	for i, content := range []string{"v1-data", "v2-longer-data", "v3-even-longer-data!"} {
		if err := os.WriteFile(a, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := backup.BackupWith(srv.repo, src, "", backup.Options{}); err != nil {
			t.Fatalf("第 %d 次备份失败: %v", i+1, err)
		}
	}
	list, err := srv.repo.ListSnapshots()
	if err != nil || len(list) != 3 {
		t.Fatalf("应有 3 个快照: %d %v", len(list), err)
	}

	keepLast := retentionPolicy{KeepLast: 2}
	if n, _ := srv.applyRetentionPolicy(src, keepLast); n != 1 {
		t.Fatalf("keep=2 应删 1 份，实际 %d", n)
	}
	list, _ = srv.repo.ListSnapshots()
	if len(list) != 2 {
		t.Fatalf("应剩 2 个快照: %d", len(list))
	}
	// 边界：空策略不限；keep 大于现有数不删
	if n, _ := srv.applyRetentionPolicy(src, retentionPolicy{}); n != 0 {
		t.Fatal("空策略不应删除")
	}
	if n, _ := srv.applyRetentionPolicy(src, retentionPolicy{KeepLast: 9}); n != 0 {
		t.Fatal("keep=9 不应删除")
	}

	// 被删快照的独有块成为孤儿，可被 GC 回收
	if srv.gcBusyExcept("") {
		t.Fatal("测试环境不应有运行中的任务")
	}
	gres, err := srv.repo.GC(storage.GCOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if gres.Deleted == 0 {
		t.Fatalf("应回收被删快照的块: %+v", gres)
	}
}

// TestWebScheduleRetainValidation 验证保留份数的接口校验与回显。
func TestWebScheduleRetainValidation(t *testing.T) {
	_, ts := newTestServer(t)
	token := login(t, ts)

	res := post(t, ts, "/api/schedules",
		`{"name":"x","source":"/d","retain_keep":-1,"interval_sec":60}`, token)
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("负数保留份数应 400，实际 %d", res.StatusCode)
	}

	res = post(t, ts, "/api/schedules",
		`{"name":"每日留3份","source":"/d","retain_keep":3,"interval_sec":86400}`, token)
	var out struct {
		Schedule struct {
			RetainKeep int `json:"retain_keep"`
		} `json:"schedule"`
	}
	json.NewDecoder(res.Body).Decode(&out)
	res.Body.Close()
	if res.StatusCode != http.StatusAccepted || out.Schedule.RetainKeep != 3 {
		t.Fatalf("策略应创建并回显 retain_keep: %d %+v", res.StatusCode, out)
	}

	// 派发策略不允许保留份数（恢复点在服务端，不由本机保留策略管理）
	_, tsAgent, _ := newAgentTestServer(t)
	token = login(t, tsAgent)
	res = post(t, tsAgent, "/api/schedules",
		`{"name":"远程","source":"/home","host":"node-1","retain_keep":2,"interval_sec":86400}`, token)
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("派发策略带保留份数应 400，实际 %d", res.StatusCode)
	}
}
