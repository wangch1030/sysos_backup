package webserver

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sysos_backup/internal/notify"
)

// TestAssessAnomaly 验证判定规则：历史不足不判、变化率突增、
// 倍数不足不判、体量突增、空源跳过。
func TestAssessAnomaly(t *testing.T) {
	normal := anomalyEntry{FilesScanned: 100, FilesChanged: 2, BytesScanned: 1000, BytesUploaded: 500}
	hist := []anomalyEntry{normal, normal}

	// 常规波动：不告警
	kind, _ := assessAnomaly(anomalyEntry{FilesScanned: 100, FilesChanged: 3, BytesScanned: 1200}, hist, 0.5, 5)
	if kind != "" {
		t.Fatalf("常规波动不应告警: %s", kind)
	}

	// 变化率突增：基线 2%，本次 60% → 告警
	kind, msg := assessAnomaly(anomalyEntry{FilesScanned: 100, FilesChanged: 60, BytesScanned: 5000}, hist, 0.5, 5)
	if kind != "anomaly" || !strings.Contains(msg, "变化率突增") {
		t.Fatalf("变化率突增应告警: %s %s", kind, msg)
	}

	// 变化率高但不足基线 2 倍：不告警（基线 40%，本次 50%）
	highBase := []anomalyEntry{
		{FilesScanned: 100, FilesChanged: 40, BytesScanned: 1000},
		{FilesScanned: 100, FilesChanged: 40, BytesScanned: 1000},
	}
	kind, _ = assessAnomaly(anomalyEntry{FilesScanned: 100, FilesChanged: 50, BytesScanned: 1200}, highBase, 0.5, 5)
	if kind != "" {
		t.Fatalf("未达基线 2 倍不应告警: %s", kind)
	}

	// 历史不足（1 条）：只记录不判定
	kind, _ = assessAnomaly(anomalyEntry{FilesScanned: 100, FilesChanged: 90, BytesScanned: 5000}, hist[:1], 0.5, 5)
	if kind != "" {
		t.Fatalf("历史不足不应告警: %s", kind)
	}

	// 体量突增：读取 100MiB ≥ 64MiB 下限且 ≥ 基线均值(1KB)×5
	kind, msg = assessAnomaly(anomalyEntry{FilesScanned: 100, FilesChanged: 5, BytesScanned: 100 << 20}, hist, 0.5, 5)
	if kind != "anomaly" || !strings.Contains(msg, "体量突增") {
		t.Fatalf("体量突增应告警: %s %s", kind, msg)
	}

	// 体量低于绝对下限：不告警
	kind, _ = assessAnomaly(anomalyEntry{FilesScanned: 100, FilesChanged: 5, BytesScanned: 1000}, hist, 0.5, 2)
	if kind != "" {
		t.Fatalf("低于体量下限不应告警: %s", kind)
	}

	// 空源跳过
	kind, _ = assessAnomaly(anomalyEntry{}, hist, 0.5, 5)
	if kind != "" {
		t.Fatal("空源不应告警")
	}
}

// TestWebAnomalyRecordAndAlert 验证接线：启用后常规备份不告警，
// 突增备份产生 anomaly 告警，历史持久化落盘。
func TestWebAnomalyRecordAndAlert(t *testing.T) {
	srv, _ := newTestServer(t)
	cfg := srv.notifier.Config()
	cfg.AnomalyEnabled = true
	srv.notifier.SetConfig(cfg)

	src := "/srv/anomaly-test"
	// 两次常规：建立基线，不告警
	for i := 0; i < 2; i++ {
		srv.recordBackupStats(src, anomalyEntry{
			FilesScanned: 100, FilesChanged: 2, BytesScanned: 1000, BytesUploaded: 100,
		}, "t")
	}
	srv.schedMu.Lock()
	n := len(srv.alerts)
	srv.schedMu.Unlock()
	if n != 0 {
		t.Fatalf("基线期不应告警: %d", n)
	}

	// 第三次：变化率突增 → anomaly 告警
	srv.recordBackupStats(src, anomalyEntry{
		FilesScanned: 100, FilesChanged: 90, BytesScanned: 2000, BytesUploaded: 900,
	}, "t")
	srv.schedMu.Lock()
	var kinds []string
	for _, a := range srv.alerts {
		kinds = append(kinds, a.Kind+"|"+a.Target)
	}
	srv.schedMu.Unlock()
	if len(kinds) != 1 || kinds[0] != "anomaly|"+src {
		t.Fatalf("应产生 anomaly 告警: %v", kinds)
	}

	// 历史持久化
	if _, err := os.Stat(filepath.Join(srv.cfg.RepoDir, "anomaly_history.json")); err != nil {
		t.Fatalf("历史应落盘: %v", err)
	}
	// 重载：历史延续（重启后基线还在）
	reloaded := srv.loadAnomalyHistory()
	if len(reloaded[src]) != 3 {
		t.Fatalf("历史应含 3 条: %d", len(reloaded[src]))
	}
}

// TestStatsFromAgentResult 验证 agent 结果统计解析。
func TestStatsFromAgentResult(t *testing.T) {
	e := statsFromAgentResult(json.RawMessage(
		`{"snapshot_id":"x","files":2,"stats":{"files_scanned":10,"files_changed":2,"bytes_scanned":100,"bytes_uploaded":50}}`))
	if e == nil || e.FilesScanned != 10 || e.FilesChanged != 2 ||
		e.BytesScanned != 100 || e.BytesUploaded != 50 {
		t.Fatalf("解析不对: %+v", e)
	}
	if statsFromAgentResult(nil) != nil {
		t.Fatal("nil 应返回 nil")
	}
	if statsFromAgentResult(json.RawMessage(`{"snapshot_id":"x"}`)) != nil {
		t.Fatal("无 stats 应返回 nil")
	}
}

// TestAnomalyDefaults 验证缺省参数语义。
func TestAnomalyDefaults(t *testing.T) {
	if r := anomalyRatio(notify.Config{}); r != 0.5 {
		t.Fatalf("缺省变化率阈值应为 0.5: %v", r)
	}
	if m := anomalyVolMult(notify.Config{}); m != 5 {
		t.Fatalf("缺省体量倍数应为 5: %v", m)
	}
	if r := anomalyRatio(notify.Config{AnomalyChangeRatio: 0.8}); r != 0.8 {
		t.Fatalf("显式值应生效: %v", r)
	}
	if r := anomalyRatio(notify.Config{AnomalyChangeRatio: 3}); r != 0.5 {
		t.Fatalf("越界值应回落缺省: %v", r)
	}
}
