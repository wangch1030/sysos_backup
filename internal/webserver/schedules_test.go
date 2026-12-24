package webserver

import (
	"encoding/json"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// TestWebScheduleTypes 验证策略扩展：文件（含模式）与整机镜像两类策略，
// 以及各自的必填校验；派发主机的策略要求 agent 编排已启用。
func TestWebScheduleTypes(t *testing.T) {
	_, ts := newTestServer(t)
	token := login(t, ts)

	// 文件策略 + 模式
	res := post(t, ts, "/api/schedules",
		`{"name":"每日增量","source":"/data","mode":"differential","interval_sec":3600}`, token)
	res.Body.Close()
	if res.StatusCode != http.StatusAccepted {
		t.Fatalf("文件策略应创建成功: %d", res.StatusCode)
	}
	// 整机镜像策略
	res = post(t, ts, "/api/schedules",
		`{"name":"每周整机","type":"image","device":"/dev/sda","daily_at":"02:00"}`, token)
	res.Body.Close()
	if res.StatusCode != http.StatusAccepted {
		t.Fatalf("镜像策略应创建成功: %d", res.StatusCode)
	}
	_, body := get(t, ts, "/api/schedules", token)
	list, _ := body["schedules"].([]any)
	if len(list) != 2 {
		t.Fatalf("策略列表应为 2 条: %+v", body["schedules"])
	}
	got := list[1].(map[string]any)
	if got["type"] != "image" || got["device"] != "/dev/sda" {
		t.Fatalf("镜像策略字段不对: %+v", got)
	}
	gotFile := list[0].(map[string]any)
	if gotFile["mode"] != "differential" {
		t.Fatalf("文件策略模式不对: %+v", gotFile)
	}

	// 校验：镜像缺 device / 非法模式 / 未启用编排时派发主机
	cases := []string{
		`{"name":"x","type":"image","interval_sec":60}`,
		`{"name":"x","source":"/d","mode":"bogus","interval_sec":60}`,
		`{"name":"x","source":"/d","host":"node-1","interval_sec":60}`,
	}
	for i, c := range cases {
		res = post(t, ts, "/api/schedules", c, token)
		res.Body.Close()
		if res.StatusCode != 400 {
			t.Fatalf("用例 %d 应 400，实际 %d: %s", i, res.StatusCode, c)
		}
	}

	// 启用编排后，带主机的策略可创建
	_, tsAgent, _ := newAgentTestServer(t)
	token = login(t, tsAgent)
	res = post(t, tsAgent, "/api/schedules",
		`{"name":"远程文件","source":"/home","host":"node-9","interval_sec":86400}`, token)
	res.Body.Close()
	if res.StatusCode != http.StatusAccepted {
		t.Fatalf("启用编排后带主机策略应创建成功: %d", res.StatusCode)
	}
}

// TestWebImageVerifyFlow 验证镜像校验接口：
// 备份一个合成磁盘 → 单镜像校验通过 → 全量校验通过。
func TestWebImageVerifyFlow(t *testing.T) {
	_, ts := newTestServer(t)
	token := login(t, ts)

	dev := filepath.Join(t.TempDir(), "disk.img")
	disk := make([]byte, 2<<20)
	r := rand.New(rand.NewSource(11))
	if _, err := r.Read(disk); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dev, disk, 0o644); err != nil {
		t.Fatal(err)
	}

	res := post(t, ts, "/api/image-backups", `{"device":"`+filepath.ToSlash(dev)+`","tag":"verify-test"}`, token)
	var out struct {
		TaskID string `json:"task_id"`
	}
	json.NewDecoder(res.Body).Decode(&out)
	res.Body.Close()
	task := waitTask(t, ts, token, out.TaskID)
	if task["status"] != "done" {
		t.Fatalf("镜像备份失败: %+v", task)
	}
	imageID := task["result"].(map[string]any)["image_id"]

	// 单镜像校验
	res = post(t, ts, "/api/image-verifies", `{"image_id":"`+imageID.(string)+`"}`, token)
	json.NewDecoder(res.Body).Decode(&out)
	res.Body.Close()
	task = waitTask(t, ts, token, out.TaskID)
	if task["status"] != "done" {
		t.Fatalf("镜像校验失败: %+v", task)
	}
	result := task["result"].(map[string]any)
	if result["bad"].(float64) != 0 || result["images"].(float64) != 1 {
		t.Fatalf("校验结果不对: %+v", result)
	}

	// 全量校验（空 body）
	res = post(t, ts, "/api/image-verifies", `{}`, token)
	json.NewDecoder(res.Body).Decode(&out)
	res.Body.Close()
	task = waitTask(t, ts, token, out.TaskID)
	if task["status"] != "done" {
		t.Fatalf("全量校验失败: %+v", task)
	}
}
