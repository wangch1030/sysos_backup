package webserver

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"sysos_backup/storage"
)

// TestWebSchedulePreview 验证模拟接口：列出按保留规则将删除的恢复点，
// 但不执行任何删除。
func TestWebSchedulePreview(t *testing.T) {
	srv, ts := newTestServer(t)
	token := login(t, ts)
	src := t.TempDir()
	base := time.Now()
	for i := 0; i < 3; i++ { // 三天各一份快照
		snap := &storage.Snapshot{
			Version: storage.SnapshotVersion,
			ID:      base.AddDate(0, 0, -i).Format("20060102") + "-120000-bbbb",
			Time:    base.AddDate(0, 0, -i).UnixNano(),
			Host:    "h", Source: src,
			Files: []storage.FileEntry{{Path: "a.txt", Size: 0, Mode: 0o644, ModTime: base.UnixNano()}},
		}
		if err := srv.repo.SaveSnapshot(snap); err != nil {
			t.Fatal(err)
		}
	}
	res := post(t, ts, "/api/schedules",
		`{"name":"gfs","source":"`+filepath.ToSlash(src)+`","keep_daily":1,"interval_sec":86400}`, token)
	var out struct {
		Schedule struct {
			ID        string `json:"id"`
			KeepDaily int    `json:"keep_daily"`
		} `json:"schedule"`
	}
	json.NewDecoder(res.Body).Decode(&out)
	res.Body.Close()
	if res.StatusCode != http.StatusAccepted || out.Schedule.KeepDaily != 1 {
		t.Fatalf("策略创建/回显不对: %d %+v", res.StatusCode, out.Schedule)
	}

	res = post(t, ts, "/api/schedules/"+out.Schedule.ID+"/preview", `{}`, token)
	var pv struct {
		Total       int              `json:"total"`
		Kept        int              `json:"kept"`
		WouldDelete []map[string]any `json:"would_delete"`
	}
	json.NewDecoder(res.Body).Decode(&pv)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("preview 应 200，实际 %d", res.StatusCode)
	}
	if pv.Total != 3 || pv.Kept != 1 || len(pv.WouldDelete) != 2 {
		t.Fatalf("preview 结果不对: %+v", pv)
	}
	// 模拟不执行删除
	list, _ := srv.repo.ListSnapshots()
	if len(list) != 3 {
		t.Fatalf("preview 不应删除快照: %d", len(list))
	}
}

// mkSnaps 按给定时间（新→旧由调用方保证顺序）构造快照摘要列表。
func mkSnaps(times ...time.Time) []storage.SnapshotInfo {
	out := make([]storage.SnapshotInfo, 0, len(times))
	for i, tt := range times {
		out = append(out, storage.SnapshotInfo{
			ID: fmtID(i), Time: tt.UnixNano(), Host: "h", Source: "/src",
		})
	}
	return out
}

func fmtID(i int) string {
	return "20260101-000000-" + string(rune('a'+i%26)) + string(rune('a'+(i/26)%26))
}

func ids(list []storage.SnapshotInfo) []string {
	out := make([]string, 0, len(list))
	for _, s := range list {
		out = append(out, s.ID)
	}
	return out
}

func eq(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestPrunePlanKeepLast 验证"保留最近 N 份"。
func TestPrunePlanKeepLast(t *testing.T) {
	base := time.Date(2026, 6, 15, 12, 0, 0, 0, time.Local)
	snaps := mkSnaps(base, base.Add(-24*time.Hour), base.Add(-48*time.Hour), base.Add(-72*time.Hour))
	del := prunePlan(snaps, retentionPolicy{KeepLast: 2})
	if !eq(del, []string{snaps[2].ID, snaps[3].ID}) {
		t.Fatalf("keep-last=2 删除清单不对: %v", del)
	}
	if del := prunePlan(snaps, retentionPolicy{}); del != nil {
		t.Fatal("空策略不应删除")
	}
}

// TestPrunePlanDaily 验证每日规则：最近 K 天各留最新一份，
// 同一天多份只留最新；空桶不占名额。
func TestPrunePlanDaily(t *testing.T) {
	base := time.Date(2026, 6, 15, 12, 0, 0, 0, time.Local)
	// 10 天，每天一份（新→旧）
	var snaps []storage.SnapshotInfo
	for i := 0; i < 10; i++ {
		snaps = append(snaps, storage.SnapshotInfo{
			ID: fmtID(i), Time: base.AddDate(0, 0, -i).UnixNano(), Host: "h", Source: "/src",
		})
	}
	del := prunePlan(snaps, retentionPolicy{KeepDaily: 3})
	// 保留 day0（最新）、day1、day2；删 day3..day9
	want := ids(snaps[3:])
	if !eq(del, want) {
		t.Fatalf("keep-daily=3 删除清单不对:\n got %v\nwant %v", del, want)
	}

	// 同一天多份：只留当天最新一份
	same := []storage.SnapshotInfo{
		{ID: "s0", Time: base.UnixNano()},
		{ID: "s1", Time: base.Add(-1 * time.Hour).UnixNano()},
		{ID: "s2", Time: base.Add(-25 * time.Hour).UnixNano()},
	}
	del = prunePlan(same, retentionPolicy{KeepDaily: 2})
	if !eq(del, []string{"s1"}) {
		t.Fatalf("同日多份应只留最新: %v", del)
	}

	// 空桶不占名额：day0、day-4、day-8 三份，keep-daily=2 → 留 day0/day-4，删 day-8
	gap := []storage.SnapshotInfo{
		{ID: "g0", Time: base.UnixNano()},
		{ID: "g1", Time: base.AddDate(0, 0, -4).UnixNano()},
		{ID: "g2", Time: base.AddDate(0, 0, -8).UnixNano()},
	}
	del = prunePlan(gap, retentionPolicy{KeepDaily: 2})
	if !eq(del, []string{"g2"}) {
		t.Fatalf("空桶不应占名额: %v", del)
	}
}

// TestPrunePlanGFS 验证多规则组合：任一规则选中即存活。
func TestPrunePlanGFS(t *testing.T) {
	// 构造跨月/年的快照序列：每月 1 份共 6 个月 + 最近几天每日 1 份
	base := time.Date(2026, 6, 15, 12, 0, 0, 0, time.Local)
	var snaps []storage.SnapshotInfo
	for i := 0; i < 6; i++ { // 6 个月前..本月，每月 1 份（新→旧）
		snaps = append(snaps, storage.SnapshotInfo{
			ID: fmtID(100 + i), Time: base.AddDate(0, -i, 0).UnixNano(), Host: "h", Source: "/src",
		})
	}
	for i := 1; i <= 3; i++ { // 最近三天各一份（比月快照更新）
		snaps = append(snaps, storage.SnapshotInfo{
			ID: fmtID(i), Time: base.AddDate(0, 0, -i).UnixNano(), Host: "h", Source: "/src",
		})
	}
	// 月快照序列里 AddDate(0,-i,0) 可能落在同月多份？6 个月必跨 6 个自然月，OK。
	p := retentionPolicy{KeepDaily: 2, KeepMonthly: 3}
	del := prunePlan(snaps, p)
	// 存活：最近 2 天（日规则）+ 最近 3 个月桶（月规则：6月、5月、4月）
	// 删除：day-1、day-2 中不与月桶重叠的…精确断言：
	kept := map[string]bool{}
	for _, s := range snaps {
		kept[s.ID] = true
	}
	for _, d := range del {
		kept[d] = false
	}
	// day-1（6-14）与 day-2（6-13）都在 6 月桶内：日规则留 6-14（最新），6-13 被日规则排名 1 也留
	// 月规则桶：6月（留最新=6-15）、5月、4月；3月及更早删除
	if len(del) == 0 {
		t.Fatal("应有删除")
	}
	for _, s := range snaps[:3] { // 6-15、5-15、4-15 必须存活
		if !kept[s.ID] {
			t.Fatalf("月规则应保留 %s: 删除清单 %v", s.ID, del)
		}
	}
	for _, s := range snaps[4:] { // 2月、1月、前年12月 应被删（无规则覆盖）
		if kept[s.ID] {
			t.Fatalf("无规则覆盖的 %s 应被删", s.ID)
		}
	}
}

// TestRetentionPolicyApply 验证策略落地：执行删除且只删应删的。
func TestRetentionPolicyApply(t *testing.T) {
	srv, _ := newTestServer(t)
	src := t.TempDir()
	base := time.Now()
	// 直接构造 4 份快照文档（不同天），避免真实备份的时间不可控。
	// 空文件（Size=0、无块引用）即可通过 Validate——保留策略只看时间戳。
	for i := 0; i < 4; i++ {
		snap := &storage.Snapshot{
			Version: storage.SnapshotVersion,
			ID:      base.AddDate(0, 0, -i).Format("20060102") + "-120000-aaaa",
			Time:    base.AddDate(0, 0, -i).UnixNano(),
			Host:    "h", Source: src,
			Files: []storage.FileEntry{{Path: "a.txt", Size: 0, Mode: 0o644, ModTime: base.UnixNano()}},
		}
		if err := srv.repo.SaveSnapshot(snap); err != nil {
			t.Fatal(err)
		}
	}
	// 快照 ID 合法性：ValidSnapshotID 允许字母数字-_
	n, delIDs := srv.applyRetentionPolicy(src, retentionPolicy{KeepDaily: 2})
	if n != 2 || len(delIDs) != 2 {
		t.Fatalf("应删 2 份: n=%d del=%v", n, delIDs)
	}
	list, _ := srv.repo.ListSnapshots()
	if len(list) != 2 {
		t.Fatalf("应剩 2 份: %d", len(list))
	}
}

// TestCapacityStep 验证水位判定：越阈告警、迟滞复位、告警不重复。
func TestCapacityStep(t *testing.T) {
	srv, _ := newTestServer(t)
	srv.capacityStep(95, 90, "1 GiB")
	if !srv.capAlerted {
		t.Fatal("越阈应告警")
	}
	srv.schedMu.Lock()
	kinds := []string{}
	for _, a := range srv.alerts {
		kinds = append(kinds, a.Kind)
	}
	srv.schedMu.Unlock()
	if len(kinds) != 1 || kinds[0] != "capacity" {
		t.Fatalf("应产生 capacity 告警: %v", kinds)
	}
	// 迟滞带内（91 ≥ 90-2）：不复位也不重复告警
	srv.capacityStep(91, 90, "1 GiB")
	if !srv.capAlerted {
		t.Fatal("迟滞带内不应复位")
	}
	srv.schedMu.Lock()
	n := len(srv.alerts)
	srv.schedMu.Unlock()
	if n != 1 {
		t.Fatal("告警不应重复")
	}
	// 回落到阈值下 2 点以下：复位
	srv.capacityStep(87, 90, "5 GiB")
	if srv.capAlerted {
		t.Fatal("应复位")
	}
	// 再次越阈：重新告警
	srv.capacityStep(92, 90, "1 GiB")
	if !srv.capAlerted {
		t.Fatal("复位后越阈应再告警")
	}
}

// TestFsUsage 验证跨平台磁盘统计在临时目录上可用。
func TestFsUsage(t *testing.T) {
	total, free, err := fsUsage(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if total == 0 || free == 0 || free > total {
		t.Fatalf("统计不对: total=%d free=%d", total, free)
	}
}
