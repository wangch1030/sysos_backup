// GFS 分级保留策略引擎。
//
// 规则语义（与成熟备份产品的 prune 一致）：每条规则在各自时间桶内
// 保留"最新一份"，最多保留最近 K 个桶；一个恢复点被任意规则选中
// （或被"保留最近 N 份"覆盖）即存活，否则进入删除清单。
//
//	keep-last    N   最近 N 个恢复点
//	keep-daily   K   最近 K 天，每天最新一份
//	keep-weekly  K   最近 K 周（ISO 周），每周最新一份
//	keep-monthly K   最近 K 个自然月，每月最新一份
//	keep-yearly  K   最近 K 个自然年，每年最新一份
//
// 空桶不占名额（没有快照的日/周/月/年自动跳过）。规则只作用于
// 快照元数据的时间戳——E2E 架构下无需解密即可执行保留决策。

package webserver

import (
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"sysos_backup/storage"
)

// retentionPolicy 聚合保留规则；零值字段表示不启用该规则。
type retentionPolicy struct {
	KeepLast    int
	KeepDaily   int
	KeepWeekly  int
	KeepMonthly int
	KeepYearly  int
}

func (p retentionPolicy) empty() bool {
	return p.KeepLast <= 0 && p.KeepDaily <= 0 && p.KeepWeekly <= 0 &&
		p.KeepMonthly <= 0 && p.KeepYearly <= 0
}

// 时间桶键（本地时区）。
func dayBucket(t time.Time) int64 {
	y, m, d := t.Date()
	return int64(y)*10000 + int64(m)*100 + int64(d)
}

func weekBucket(t time.Time) int64 {
	y, w := t.ISOWeek()
	return int64(y)*100 + int64(w)
}

func monthBucket(t time.Time) int64 {
	y, m, _ := t.Date()
	return int64(y)*100 + int64(m)
}

func yearBucket(t time.Time) int64 {
	y, _, _ := t.Date()
	return int64(y)
}

// prunePlan 从快照列表（必须按时间新→旧）计算删除清单。
// 返回将被删除的快照 ID（新→旧）；策略为空时不删任何快照。
func prunePlan(snaps []storage.SnapshotInfo, p retentionPolicy) []string {
	if p.empty() || len(snaps) == 0 {
		return nil
	}
	type granRule struct {
		name  string
		limit int
		key   func(time.Time) int64
	}
	grans := []granRule{
		{"daily", p.KeepDaily, dayBucket},
		{"weekly", p.KeepWeekly, weekBucket},
		{"monthly", p.KeepMonthly, monthBucket},
		{"yearly", p.KeepYearly, yearBucket},
	}
	seen := map[string]bool{} // "粒度/桶键" → 已占名额
	rank := map[string]int{}  // 粒度 → 已见桶数
	keep := make([]bool, len(snaps))
	now := time.Now().UnixNano()
	for i, s := range snaps {
		if s.LockedUntil > now {
			keep[i] = true // 锁定中的恢复点不参与任何裁剪（删除保护）
			continue
		}
		if p.KeepLast > 0 && i < p.KeepLast {
			keep[i] = true
			continue
		}
		t := time.Unix(0, s.Time)
		for _, g := range grans {
			if g.limit <= 0 {
				continue
			}
			ck := g.name + "/" + strconv.FormatInt(g.key(t), 10)
			if seen[ck] {
				continue // 同桶更晚的一份已占名额
			}
			seen[ck] = true
			if rank[g.name] < g.limit {
				keep[i] = true
			}
			rank[g.name]++
		}
	}
	var del []string
	for i, s := range snaps {
		if !keep[i] {
			del = append(del, s.ID)
		}
	}
	return del
}

// policyFromSchedule 把调度策略的保留字段聚合成 retentionPolicy。
func policyFromSchedule(sc *Schedule) retentionPolicy {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	return retentionPolicy{
		KeepLast: sc.RetainKeep, KeepDaily: sc.KeepDaily,
		KeepWeekly: sc.KeepWeekly, KeepMonthly: sc.KeepMonthly,
		KeepYearly: sc.KeepYearly,
	}
}

// retentionSummary 生成保留策略的短描述（列表展示用）。
func retentionSummary(p retentionPolicy) string {
	var parts []string
	if p.KeepLast > 0 {
		parts = append(parts, strconv.Itoa(p.KeepLast)+" 份")
	}
	if p.KeepDaily > 0 {
		parts = append(parts, "日 "+strconv.Itoa(p.KeepDaily))
	}
	if p.KeepWeekly > 0 {
		parts = append(parts, "周 "+strconv.Itoa(p.KeepWeekly))
	}
	if p.KeepMonthly > 0 {
		parts = append(parts, "月 "+strconv.Itoa(p.KeepMonthly))
	}
	if p.KeepYearly > 0 {
		parts = append(parts, "年 "+strconv.Itoa(p.KeepYearly))
	}
	if len(parts) == 0 {
		return "不限"
	}
	return strings.Join(parts, " + ")
}

// snapshotsForSource 返回指定备份源的快照列表（新→旧）。
// 源路径按"原样或绝对路径"匹配（备份引擎记录的是绝对化路径）。
func (s *Server) snapshotsForSource(source string) ([]storage.SnapshotInfo, error) {
	if source == "" {
		return nil, nil
	}
	abs, err := filepath.Abs(source)
	if err != nil {
		abs = source
	}
	list, err := s.repo.ListSnapshots() // 已按时间新→旧
	if err != nil {
		return nil, err
	}
	var match []storage.SnapshotInfo
	for _, si := range list {
		if si.Source == source || si.Source == abs {
			match = append(match, si)
		}
	}
	return match, nil
}

// applyRetentionPolicy 对一个备份源执行保留策略：返回删除数与被删 ID。
func (s *Server) applyRetentionPolicy(source string, p retentionPolicy) (int, []string) {
	if p.empty() {
		return 0, nil
	}
	match, err := s.snapshotsForSource(source)
	if err != nil {
		return 0, nil
	}
	delIDs := prunePlan(match, p)
	deleted := 0
	for _, id := range delIDs {
		if s.repo.DeleteSnapshot(id) == nil {
			deleted++
		}
	}
	return deleted, delIDs
}

// findSchedule 按 ID 找策略。
func (s *Server) findSchedule(id string) *Schedule {
	s.schedMu.Lock()
	defer s.schedMu.Unlock()
	for _, sc := range s.scheds {
		if sc.ID == id {
			return sc
		}
	}
	return nil
}

// handleSchedulePreview 模拟一条本机文件备份策略的保留规则：
// 列出按规则将被删除的恢复点（不执行任何删除）。
func (s *Server) handleSchedulePreview(w http.ResponseWriter, r *http.Request) {
	sc := s.findSchedule(r.PathValue("id"))
	if sc == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "策略不存在"})
		return
	}
	if sc.Type == "image" || sc.Host != "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "保留策略模拟仅支持本机文件备份策略"})
		return
	}
	p := policyFromSchedule(sc)
	if p.empty() {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "该策略未配置保留规则"})
		return
	}
	match, err := s.snapshotsForSource(sc.Source)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	delSet := map[string]bool{}
	for _, id := range prunePlan(match, p) {
		delSet[id] = true
	}
	rows := make([]map[string]any, 0, len(delSet))
	protected := 0
	for _, si := range match {
		if si.LockedUntil > time.Now().UnixNano() {
			protected++ // 锁定中的恢复点被规则保护，不参与删除
		}
		if delSet[si.ID] {
			rows = append(rows, map[string]any{
				"id": si.ID, "time": si.Time, "tag": si.Tag, "mode": si.Mode,
				"files": si.Files, "raw_size": si.RawSize,
			})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"source": sc.Source, "summary": retentionSummary(p),
		"total": len(match), "kept": len(match) - len(rows),
		"protected": protected, "would_delete": rows,
	})
}
