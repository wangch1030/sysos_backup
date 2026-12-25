// 备份异常检测（保留锁阶段二：勒索特征告警）。
//
// 原理：勒索软件加密数据的典型特征是"一次备份里几乎所有文件都变了、
// 读取体量暴涨"。正常增量备份的变化率与体量是相对平稳的，因此用
// 每个备份源最近若干次的统计做基线，本次备份显著偏离即产生告警，
// 经通知渠道（webhook/邮件）外发。只告警、不阻断——判定有噪声，
// 处置权在人。
//
// 判定规则（可在通知页调整）：
//  1. 变化率突增：本次 files_changed/files_scanned ≥ 绝对阈值（默认 0.5），
//     且 ≥ 历史均值 × 2（至少 2 条历史才判定，首次备份不告警）；
//  2. 体量突增：本次 bytes_scanned ≥ 64MiB 且 ≥ 历史均值 × 倍数（默认 5）。
//
// 历史按备份源持久化于 anomaly_history.json（每源最近 10 条），
// 进程重启后基线延续。agent 派发的备份由结果中的 stats 驱动，
// 与控制台本机备份同一套检测。
package webserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"sysos_backup/internal/notify"
)

// anomalyEntry 是一次备份的轻量统计（异常检测的输入/历史单元）。
type anomalyEntry struct {
	Time          int64  `json:"time"`
	Tag           string `json:"tag,omitempty"`
	FilesScanned  int    `json:"files_scanned"`
	FilesChanged  int    `json:"files_changed"`
	BytesScanned  int64  `json:"bytes_scanned"`
	BytesUploaded int64  `json:"bytes_uploaded"`
}

// anomalyHistoryLimit 是每个备份源保留的历史条数。
const anomalyHistoryLimit = 10

// anomalyVolumeFloor 是体量突增的绝对下限（64MiB）：小源波动大，不判。
const anomalyVolumeFloor = int64(64) << 20

// anomalyDefaults 返回缺省的检测参数。
func anomalyDefaults() (ratio, volMult float64) { return 0.5, 5 }

// loadAnomalyHistory 读取异常检测历史。
func (s *Server) loadAnomalyHistory() map[string][]anomalyEntry {
	hist := map[string][]anomalyEntry{}
	b, err := os.ReadFile(filepath.Join(s.cfg.RepoDir, "anomaly_history.json"))
	if err != nil {
		return hist
	}
	if json.Unmarshal(b, &hist) != nil {
		return map[string][]anomalyEntry{}
	}
	return hist
}

// persistAnomalyHistory 原子落盘历史。
func (s *Server) persistAnomalyHistory() {
	s.anomalyMu.Lock()
	b, err := json.MarshalIndent(s.anomalyHist, "", "  ")
	s.anomalyMu.Unlock()
	if err != nil {
		return
	}
	_ = writeJSONFile(filepath.Join(s.cfg.RepoDir, "anomaly_history.json"), b)
}

// recordBackupStats 记录一次备份统计并执行异常检测（启用时）。
// source 为备份源标识（本机路径或派发任务的源）；检测只告警不阻断。
func (s *Server) recordBackupStats(source string, cur anomalyEntry, tag string) {
	if source == "" {
		return
	}
	cur.Time = time.Now().UnixNano()
	cur.Tag = tag

	s.anomalyMu.Lock()
	hist := append(s.anomalyHist[source], cur)
	if len(hist) > anomalyHistoryLimit {
		hist = hist[len(hist)-anomalyHistoryLimit:]
	}
	s.anomalyHist[source] = hist
	prev := make([]anomalyEntry, len(hist)-1)
	copy(prev, hist[:len(hist)-1]) // 基线 = 本次之前的历史
	s.anomalyMu.Unlock()
	s.persistAnomalyHistory()

	cfg := s.notifier.Config()
	if !cfg.AnomalyEnabled {
		return
	}
	if kind, msg := assessAnomaly(cur, prev, anomalyRatio(cfg), anomalyVolMult(cfg)); kind != "" {
		s.addAlert("anomaly", source, errors.New(msg))
	}
}

// anomalyRatio / anomalyVolMult 是通知配置的带缺省参数访问器
// （缺省语义集中在这里）。
func anomalyRatio(c notify.Config) float64 {
	if c.AnomalyChangeRatio > 0 && c.AnomalyChangeRatio <= 1 {
		return c.AnomalyChangeRatio
	}
	r, _ := anomalyDefaults()
	return r
}

func anomalyVolMult(c notify.Config) float64 {
	if c.AnomalyVolumeMult > 0 {
		return c.AnomalyVolumeMult
	}
	_, m := anomalyDefaults()
	return m
}

// statsFromAgentResult 从 agent 备份任务结果中提取统计（异常检测用）。
// agentd 在 backup 结果中回传 stats 字段；解析失败返回 nil（不检测）。
func statsFromAgentResult(raw json.RawMessage) *anomalyEntry {
	if len(raw) == 0 {
		return nil
	}
	var m struct {
		Stats *struct {
			FilesScanned  int64 `json:"files_scanned"`
			FilesChanged  int64 `json:"files_changed"`
			BytesScanned  int64 `json:"bytes_scanned"`
			BytesUploaded int64 `json:"bytes_uploaded"`
		} `json:"stats"`
	}
	if json.Unmarshal(raw, &m) != nil || m.Stats == nil {
		return nil
	}
	return &anomalyEntry{
		FilesScanned:  int(m.Stats.FilesScanned),
		FilesChanged:  int(m.Stats.FilesChanged),
		BytesScanned:  m.Stats.BytesScanned,
		BytesUploaded: m.Stats.BytesUploaded,
	}
}

// assessAnomaly 对比本次统计与历史基线；返回（告警类型, 详情）。
// hist 为本次之前的同源历史（旧→新）。
func assessAnomaly(cur anomalyEntry, hist []anomalyEntry, ratioThresh, volMult float64) (string, string) {
	if cur.FilesScanned <= 0 {
		return "", ""
	}
	// 历史基线：变化率均值与读取体量均值（最多取最近 5 条）。
	base := hist
	if len(base) > 5 {
		base = base[len(base)-5:]
	}
	n := len(base)
	if n < 2 {
		return "", "" // 历史不足：只记录不判定（首次备份全量变化是常态）
	}
	var baseRate, baseBytes float64
	for _, h := range base {
		if h.FilesScanned > 0 {
			baseRate += float64(h.FilesChanged) / float64(h.FilesScanned)
		}
		baseBytes += float64(h.BytesScanned)
	}
	baseRate /= float64(n)
	baseBytes /= float64(n)

	changeRate := float64(cur.FilesChanged) / float64(cur.FilesScanned)
	// ① 变化率突增（勒索加密特征：一次备份几乎全变）
	if changeRate >= ratioThresh && changeRate >= baseRate*2 {
		return "anomaly", fmt.Sprintf(
			"变化率突增：本次 %.0f%% 的文件发生变化（历史均值 %.0f%%），符合勒索加密特征——请立即核实备份源",
			changeRate*100, baseRate*100)
	}
	// ② 体量突增
	if float64(cur.BytesScanned) >= float64(anomalyVolumeFloor) && baseBytes > 0 &&
		float64(cur.BytesScanned) >= baseBytes*volMult {
		return "anomaly", fmt.Sprintf(
			"备份体量突增：本次读取 %s（历史均值 %s，约 %.1f 倍），请核实是否预期",
			human(cur.BytesScanned), human(int64(baseBytes)), float64(cur.BytesScanned)/baseBytes)
	}
	return "", ""
}
