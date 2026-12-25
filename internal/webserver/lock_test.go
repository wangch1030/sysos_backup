package webserver

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"sysos_backup/storage"
)

// mkSnapDoc 在仓库里落一份合法快照文档（空文件树，时间由参数定）。
func mkSnapDoc(t *testing.T, srv *Server, id string, at time.Time, source string) {
	t.Helper()
	snap := &storage.Snapshot{
		Version: storage.SnapshotVersion, ID: id, Time: at.UnixNano(),
		Host: "h", Source: source,
		Files: []storage.FileEntry{{Path: "a.txt", Size: 0, Mode: 0o644, ModTime: at.UnixNano()}},
	}
	if err := srv.repo.SaveSnapshot(snap); err != nil {
		t.Fatal(err)
	}
}

// TestWebSnapshotLockAPI 验证锁定接口闭环：非法时间 400、锁定后删除 400、
// 解锁后删除 200。
func TestWebSnapshotLockAPI(t *testing.T) {
	srv, ts := newTestServer(t)
	token := login(t, ts)
	src := t.TempDir()
	id := time.Now().Format("20060102") + "-120000-lk01"
	mkSnapDoc(t, srv, id, time.Now(), src)

	// 过去的到期时间 → 400
	res := post(t, ts, "/api/snapshots/"+id+"/lock", `{"until":"2020-01-01"}`, token)
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("过期时间应 400，实际 %d", res.StatusCode)
	}
	// 非法格式 → 400
	res = post(t, ts, "/api/snapshots/"+id+"/lock", `{"until":"下周一"}`, token)
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("非法格式应 400，实际 %d", res.StatusCode)
	}
	// 锁定至未来 → 200；锁定期间删除 → 400
	res = post(t, ts, "/api/snapshots/"+id+"/lock", `{"until":"2027-01-01"}`, token)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("锁定应 200，实际 %d", res.StatusCode)
	}
	res = del(t, ts, "/api/snapshots/"+id, token)
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("锁定期删除应 400，实际 %d", res.StatusCode)
	}
	// 解锁 → 200；删除 → 200
	res = post(t, ts, "/api/snapshots/"+id+"/lock", `{"unlock":true}`, token)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("解锁应 200，实际 %d", res.StatusCode)
	}
	res = del(t, ts, "/api/snapshots/"+id, token)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("解锁后删除应 200，实际 %d", res.StatusCode)
	}
}

// TestWebPreviewLockProtected 验证模拟预览把锁定恢复点计为保护、不计入删除。
func TestWebPreviewLockProtected(t *testing.T) {
	srv, ts := newTestServer(t)
	token := login(t, ts)
	src := t.TempDir()
	now := time.Now()
	// 同一备份源两份快照（同一天）：keep-daily=1 本应删掉旧的那份
	oldID := now.Add(-48*time.Hour).Format("20060102") + "-120000-ld01"
	newID := now.Format("20060102") + "-120000-ld02"
	mkSnapDoc(t, srv, oldID, now.Add(-2*time.Hour), src) // 同一天早些时候
	mkSnapDoc(t, srv, newID, now, src)
	// 锁定旧快照
	if err := srv.repo.LockSnapshot(oldID, now.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}

	res := post(t, ts, "/api/schedules",
		`{"name":"lk","source":"`+filepath.ToSlash(src)+`","keep_daily":1,"interval_sec":86400}`, token)
	var out struct {
		Schedule struct {
			ID string `json:"id"`
		} `json:"schedule"`
	}
	json.NewDecoder(res.Body).Decode(&out)
	res.Body.Close()

	res = post(t, ts, "/api/schedules/"+out.Schedule.ID+"/preview", `{}`, token)
	var pv struct {
		Total       int              `json:"total"`
		Kept        int              `json:"kept"`
		Protected   int              `json:"protected"`
		WouldDelete []map[string]any `json:"would_delete"`
	}
	json.NewDecoder(res.Body).Decode(&pv)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("preview 应 200，实际 %d", res.StatusCode)
	}
	if pv.Total != 2 || pv.Protected != 1 || len(pv.WouldDelete) != 0 || pv.Kept != 2 {
		t.Fatalf("锁定保护语义不对: %+v", pv)
	}
	// 文档确实都还在（preview 不执行删除）
	list, _ := srv.repo.ListSnapshots()
	if len(list) != 2 {
		t.Fatalf("preview 不应删除快照: %d", len(list))
	}
}

// TestPrunePlanLockProtected prunePlan 对锁定快照的保护（单元级）。
func TestPrunePlanLockProtected(t *testing.T) {
	base := time.Now()
	snaps := []storage.SnapshotInfo{
		{ID: "newest", Time: base.UnixNano()},
		{ID: "old-locked", Time: base.AddDate(0, 0, -10).UnixNano(), LockedUntil: base.AddDate(0, 0, 1).UnixNano()},
	}
	// keep-daily=1：无锁时旧快照应被删；有锁时必须存活
	if del := prunePlan(snaps, retentionPolicy{KeepDaily: 1}); len(del) != 0 {
		t.Fatalf("锁定快照不应被裁剪: %v", del)
	}
	snaps[1].LockedUntil = 0
	if del := prunePlan(snaps, retentionPolicy{KeepDaily: 1}); len(del) != 1 || del[0] != "old-locked" {
		t.Fatalf("无锁时应删除旧快照: %v", del)
	}
	// keep-last 也不应删锁定快照（即使它不在最近 N 内）
	snaps[1].LockedUntil = base.AddDate(0, 0, 1).UnixNano()
	if del := prunePlan(snaps, retentionPolicy{KeepLast: 1}); len(del) != 0 {
		t.Fatalf("keep-last 也不应删锁定快照: %v", del)
	}
}
