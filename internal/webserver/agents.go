// 控制台的 agent 编排集成：
//
//   - 主机接入：签发证书、生成下载包（凭据 + 安装脚本 + 服务单元 + 说明）、
//     agent 二进制下载——"安装后服务端可以对任意的主机安装代理"的入口；
//   - 任务派发：把 文件备份/恢复、镜像备份/恢复 派发到在线 agent，
//     并桥接为控制台任务（进度/结果沿用任务页）；
//   - 远程恢复点：agent 备份产生的快照/镜像（服务端索引与元数据）并入列表展示。
//
// 前提：web serve 以 --mtls-addr/--server-dir 启用了内置 mTLS 服务
// （Config.AgentServer 非空）。E2E 语义不变：恢复点文档是密文，
// 控制台只展示索引级元数据，不解密。
package webserver

import (
	"archive/zip"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"sysos_backup/internal/wire"
	"sysos_backup/storage"
)

// hostIDRe 是主机标识（证书 CN）的合法字符集。
var hostIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// agentReady 检查 agent 编排功能是否启用。
func (s *Server) agentReady() bool { return s.agentServer != nil }

func (s *Server) requireAgent(w http.ResponseWriter) bool {
	if !s.agentReady() {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "agent 编排未启用：请用 --mtls-addr 与 --server-dir 启动控制台",
		})
		return false
	}
	return true
}

// ---- 在线 agent ----

func (s *Server) handleAgents(w http.ResponseWriter, r *http.Request) {
	if !s.agentReady() {
		writeJSON(w, http.StatusOK, map[string]any{"enabled": false, "agents": []any{}})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"enabled": true, "agents": s.agentServer.Agents()})
}

// ---- 主机登记与凭据签发 ----

// hostRecord 是已签发凭据的主机登记。
type hostRecord struct {
	Host     string    `json:"host"`
	IssuedAt time.Time `json:"issued_at"`
}

func (s *Server) hostsJSONPath() string {
	return filepath.Join(s.agentServer.ServiceDir(), "hosts.json")
}

func (s *Server) loadHostRecords() []hostRecord {
	b, err := os.ReadFile(s.hostsJSONPath())
	if err != nil {
		return nil
	}
	var recs []hostRecord
	if json.Unmarshal(b, &recs) != nil {
		return nil
	}
	return recs
}

func (s *Server) saveHostRecords(recs []hostRecord) error {
	b, err := json.MarshalIndent(recs, "", "  ")
	if err != nil {
		return err
	}
	return writeJSONFile(s.hostsJSONPath(), b)
}

// handleEnrolled 列出已签发凭据的主机（合并在线状态）。
func (s *Server) handleEnrolled(w http.ResponseWriter, r *http.Request) {
	if !s.requireAgent(w) {
		return
	}
	online := map[string]bool{}
	for _, a := range s.agentServer.Agents() {
		online[a.Host] = true
	}
	out := make([]map[string]any, 0)
	for _, rec := range s.loadHostRecords() {
		out = append(out, map[string]any{
			"host": rec.Host, "issued_at": rec.IssuedAt, "online": online[rec.Host],
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"hosts": out})
}

// ---- 节点视图聚合 ----

// nodeAgg 是节点某一类备份的恢复点汇总。
type nodeAgg struct {
	Count      int   `json:"count"`
	LatestTime int64 `json:"latest_time,omitempty"` // UnixNano
	LatestSize int64 `json:"latest_size,omitempty"` // 最新恢复点规模
}

// nodeInfo 是节点视图的一行：文件备份与操作系统整机备份分开呈现。
type nodeInfo struct {
	Host       string  `json:"host"`
	Online     bool    `json:"online"`
	Busy       bool    `json:"busy,omitempty"`
	LastSeen   int64   `json:"last_seen,omitempty"`
	EnrolledAt int64   `json:"enrolled_at,omitempty"`
	Files      nodeAgg `json:"files"`  // 文件备份（快照恢复点）
	Images     nodeAgg `json:"images"` // 整机备份（镜像恢复点）
}

// handleNodes 聚合节点视图：已登记/在线节点，及每个节点的
// 文件备份与操作系统整机备份统计（恢复点数/最近时间/最近规模）。
// 两类备份分开聚合——产品语义上它们是两种不同的保护对象。
func (s *Server) handleNodes(w http.ResponseWriter, r *http.Request) {
	if !s.requireAgent(w) {
		return
	}
	seen := map[string]*nodeInfo{}
	get := func(host string) *nodeInfo {
		if n, ok := seen[host]; ok {
			return n
		}
		n := &nodeInfo{Host: host}
		seen[host] = n
		return n
	}
	for _, rec := range s.loadHostRecords() {
		get(rec.Host).EnrolledAt = rec.IssuedAt.UnixNano()
	}
	for _, a := range s.agentServer.Agents() {
		n := get(a.Host)
		n.Online, n.Busy = true, a.Busy
		n.LastSeen = a.LastSeen.UnixNano()
		if n.EnrolledAt == 0 {
			n.EnrolledAt = a.Connected.UnixNano()
		}
	}
	// 文件备份（快照索引）按节点分组。
	for _, e := range s.agentServer.SnapshotIndex() {
		n := get(e.Host)
		n.Files.Count++
		if e.Time > n.Files.LatestTime {
			n.Files.LatestTime, n.Files.LatestSize = e.Time, e.RawSize
		}
	}
	// 整机备份（镜像元数据）按节点分组。
	for _, m := range s.agentServer.ImageMetas() {
		n := get(m.Host)
		n.Images.Count++
		if m.Time > n.Images.LatestTime {
			n.Images.LatestTime, n.Images.LatestSize = m.Time, m.DiskSize
		}
	}
	out := make([]nodeInfo, 0, len(seen))
	for _, n := range seen {
		out = append(out, *n)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Host < out[j].Host })
	writeJSON(w, http.StatusOK, map[string]any{"nodes": out})
}

// handleEnroll 为主机签发 agent 凭据并登记。
// 重复签发同一主机 = 重新生成证书（旧证书作废需待其过期，v1 无 CRL）。
func (s *Server) handleEnroll(w http.ResponseWriter, r *http.Request) {
	if !s.requireAgent(w) {
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 POST"})
		return
	}
	var req struct {
		HostID string `json:"host_id"`
	}
	if err := readJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请求体解析失败"})
		return
	}
	host := strings.TrimSpace(req.HostID)
	if !hostIDRe.MatchString(host) {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": "主机标识非法：限字母数字与 . _ -，长度 1-64（将与证书 CN 一致）",
		})
		return
	}
	pair, err := s.agentServer.IssueHostKey(host)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	dir := filepath.Join(s.agentServer.ServiceDir(), "hosts", host)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	caPEM, err := os.ReadFile(filepath.Join(s.agentServer.ServiceDir(), "ca.pem"))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	files := map[string][]byte{
		"agent-cert.pem": pair.CertPEM,
		"agent-key.pem":  pair.KeyPEM,
		"server-ca.pem":  caPEM,
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
	}
	// 团队仓库密钥：首次接入时自动生成（离线保管纪律同 web-password）。
	teamPath := filepath.Join(s.agentServer.ServiceDir(), "team.key")
	teamGenerated := false
	if _, err := os.Stat(teamPath); err != nil {
		key := make([]byte, storage.KeyLen)
		if _, err := rand.Read(key); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		if err := os.WriteFile(teamPath, []byte(hex.EncodeToString(key)+"\n"), 0o600); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		teamGenerated = true
	}
	// 登记（同一主机重复签发只更新时间）。
	recs := s.loadHostRecords()
	found := false
	for i := range recs {
		if recs[i].Host == host {
			recs[i].IssuedAt = time.Now()
			found = true
		}
	}
	if !found {
		recs = append(recs, hostRecord{Host: host, IssuedAt: time.Now()})
	}
	if err := s.saveHostRecords(recs); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"host_id":            host,
		"team_key_generated": teamGenerated,
		"bundle_url":         "/api/agents/bundle?host=" + url.QueryEscape(host),
		"binary_url":         "/api/agent/binary",
	})
}

// ---- 下载包 ----

// handleAgentBundle 生成主机接入下载包（zip）：
// 证书 + 团队密钥 + 安装脚本 + 服务单元 + 说明。
func (s *Server) handleAgentBundle(w http.ResponseWriter, r *http.Request) {
	if !s.requireAgent(w) {
		return
	}
	host := strings.TrimSpace(r.URL.Query().Get("host"))
	if !hostIDRe.MatchString(host) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "主机标识非法"})
		return
	}
	dir := filepath.Join(s.agentServer.ServiceDir(), "hosts", host)
	read := func(name string) ([]byte, error) { return os.ReadFile(filepath.Join(dir, name)) }
	certPEM, err := read("agent-cert.pem")
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "该主机尚未签发凭据"})
		return
	}
	keyPEM, err := read("agent-key.pem")
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "该主机尚未签发凭据"})
		return
	}
	caPEM, err := read("server-ca.pem")
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "CA 证书缺失"})
		return
	}
	teamKey, err := os.ReadFile(filepath.Join(s.agentServer.ServiceDir(), "team.key"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "团队密钥缺失（team.key）"})
		return
	}
	serverAddr := strings.TrimSpace(r.URL.Query().Get("server_addr"))
	if serverAddr == "" {
		serverAddr = "SERVER_IP:8443"
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	add := func(name string, data []byte, mode os.FileMode) {
		hdr := &zip.FileHeader{Name: name, Method: zip.Deflate}
		hdr.SetMode(mode)
		fw, err := zw.CreateHeader(hdr)
		if err == nil {
			_, _ = fw.Write(data)
		}
	}
	add("agent-cert.pem", certPEM, 0o600)
	add("agent-key.pem", keyPEM, 0o600)
	add("server-ca.pem", caPEM, 0o644)
	add("team.key", teamKey, 0o600)
	add("install-agent.sh", []byte(installScript), 0o755)
	add("sysos-backup-agentd.service", []byte(agentUnit(host, serverAddr)), 0o644)
	add("README.txt", []byte(bundleReadme(host, serverAddr)), 0o644)
	if err := zw.Close(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="sysos-agent-`+host+`.zip"`)
	_, _ = w.Write(buf.Bytes())
}

// handleAgentBinary 下载 agent 程序（与控制端同一二进制）。
func (s *Server) handleAgentBinary(w http.ResponseWriter, r *http.Request) {
	exe, err := os.Executable()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	f, err := os.Open(exe)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Disposition", `attachment; filename="sysos_backup"`)
	http.ServeContent(w, r, "sysos_backup", st.ModTime(), f)
}

const installScript = `#!/usr/bin/env bash
# sysos_backup agent 安装脚本（在被备份主机上以 root 运行）
# 用法：把下载包解压，并将 sysos_backup 二进制（控制台"下载程序"）放到本目录，
#       然后执行：sudo ./install-agent.sh [主机标识]
# 主机标识缺省取 hostname；若与控制台签发时的标识不同，用第一个参数指定。
set -euo pipefail
HERE="$(cd "$(dirname "$0")" && pwd)"
[ "$(id -u)" -eq 0 ] || { echo "请以 root 运行：sudo ./install-agent.sh"; exit 1; }

BIN="$HERE/sysos_backup"
[ -x "$BIN" ] || BIN="$(command -v sysos_backup || true)"
[ -n "$BIN" ] || { echo "未找到 sysos_backup 二进制：请从控制台下载并放到本目录"; exit 1; }

install -d -m 0700 /etc/sysos-backup
install -m 0600 "$HERE/agent-cert.pem" "$HERE/agent-key.pem" \
    "$HERE/server-ca.pem" "$HERE/team.key" /etc/sysos-backup/
install -m 0755 "$BIN" /usr/local/bin/sysos_backup
install -m 0644 "$HERE/sysos-backup-agentd.service" /etc/systemd/system/sysos-backup-agentd.service

systemctl daemon-reload
systemctl enable --now sysos-backup-agentd
echo "已安装并启动 agent。查看状态：systemctl status sysos-backup-agentd"
echo "提醒：team.key 是全部远程备份的解密钥匙，请确认已离线保存。"
`

// agentUnit 生成绑定了主机标识与服务端地址的 systemd 单元。
func agentUnit(host, serverAddr string) string {
	return fmt.Sprintf(`# sysos_backup 常驻 agent（主机 %s，由控制台生成）
[Unit]
Description=sysos_backup resident agent (%s)
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
# 文件备份需要读备份源；整机镜像备份需要读裸设备（/dev/sd*、/dev/nvme*），
# 确需时自行授予设备访问或以 root 运行并评估权限。
User=root
ExecStart=/usr/local/bin/sysos_backup agent run %s \
    --host-id %s \
    --ca /etc/sysos-backup/server-ca.pem \
    --cert /etc/sysos-backup/agent-cert.pem \
    --agent-key /etc/sysos-backup/agent-key.pem \
    --repo-key /etc/sysos-backup/team.key \
    --retry 5s
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target
`, host, host, serverAddr, host)
}

func bundleReadme(host, serverAddr string) string {
	return fmt.Sprintf(`sysos_backup agent 接入包（主机 %s）

1. 把控制台下载的 sysos_backup 二进制放到本目录；
2. 执行：sudo ./install-agent.sh
   （主机标识缺省取 hostname；如与控制台签发的 "%s" 不同：
     sudo ./install-agent.sh %s）
3. 回到控制台"主机"页，该主机应显示为在线，即可派发任务。

服务端地址：%s（如需修改，编辑 /etc/systemd/system/sysos-backup-agentd.service）

安全提醒：
- 本包含私钥与团队密钥（team.key），只放在被备份主机的 /etc/sysos-backup（0600）；
- team.key 一旦丢失，全部远程备份不可恢复——请确认已离线保存；
- 控制台口令（web-password）与 team.key 请分别离线保存两份。
`, host, host, host, serverAddr)
}

// ---- 任务派发 ----

// handleDispatch 把任务派发到在线 agent 的常驻守护进程，
// 并桥接为控制台任务（任务页统一展示进度/结果）。
func (s *Server) handleDispatch(w http.ResponseWriter, r *http.Request) {
	if !s.requireAgent(w) {
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 POST"})
		return
	}
	var req struct {
		Kind        string `json:"kind"`
		Host        string `json:"host"`
		Source      string `json:"source"`
		Device      string `json:"device"`
		Tag         string `json:"tag"`
		Mode        string `json:"mode"`
		Dest        string `json:"dest"`
		SnapshotID  string `json:"snapshot_id"`
		ImageID     string `json:"image_id"`
		ZeroFill    bool   `json:"zero_fill"`
		RateLimitKB int    `json:"rate_limit_kb"` // 传输限速（KB/s，0=用 agent 默认）
	}
	if err := readJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请求体解析失败"})
		return
	}
	if req.Kind == "" || req.Host == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "需要 kind 与 host 字段"})
		return
	}
	params := wire.TaskMsg{
		Kind: req.Kind, Source: req.Source, Device: req.Device, Tag: req.Tag,
		Mode: req.Mode, Dest: req.Dest, SnapshotID: req.SnapshotID,
		ImageID: req.ImageID, ZeroFill: req.ZeroFill, RateLimitKB: req.RateLimitKB,
	}
	target := req.Host
	switch req.Kind {
	case "backup":
		target += ": " + req.Source
	case "restore":
		target += fmt.Sprintf(": 快照 %s → %s", req.SnapshotID, req.Dest)
	case "image-backup":
		target += ": " + req.Device
	case "image-restore":
		target += fmt.Sprintf(": 镜像 %s → %s", req.ImageID, req.Dest)
	}

	id, agentID, err := s.dispatchToAgent(req.Kind, req.Host, params, target, req.Tag)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"task_id": id, "agent_task_id": agentID})
}

// dispatchToAgent 派发任务到在线 agent，并桥接为控制台任务
// （轮询 agent 任务记录，进度/结果沿用任务页）。
// 返回（控制台任务 ID, agent 任务 ID）。调度循环与 HTTP 派发共用。
func (s *Server) dispatchToAgent(kind, host string, params wire.TaskMsg, target, tag string) (string, string, error) {
	at, err := s.agentServer.SubmitAgentTask(kind, host, params)
	if err != nil {
		return "", "", err
	}
	id := s.startTask(kind, target, tag, func(t *Task) {
		for {
			got, ok := s.agentServer.AgentTask(at.ID)
			if !ok {
				t.fail(errors.New("派发记录不存在"))
				return
			}
			t.setProgress(got.Frac, got.Detail)
			switch got.Status {
			case "done":
				// agent 备份结果里的统计进入异常检测（勒索特征告警）。
				if kind == "backup" {
					if e := statsFromAgentResult(got.Result); e != nil {
						s.recordBackupStats(params.Source, *e, params.Tag)
					}
				}
				t.finish(map[string]any{"agent_task_id": at.ID, "result": json.RawMessage(got.Result)})
				return
			case "error":
				t.fail(errors.New(got.Error))
				return
			}
			select {
			case <-s.stop:
				return
			case <-time.After(500 * time.Millisecond):
			}
		}
	})
	return id, at.ID, nil
}

// ---- 远程恢复点并入列表 ----

// remoteSnapshotRows 把服务端索引（明文元数据）转成控制台快照行。
func (s *Server) remoteSnapshotRows() []snapshotRow {
	if !s.agentReady() {
		return nil
	}
	out := make([]snapshotRow, 0)
	for _, e := range s.agentServer.SnapshotIndex() {
		out = append(out, snapshotRow{
			ID: e.ID, Time: e.Time, Host: e.Host, Source: e.Source,
			Tag: e.Tag, Mode: e.Mode, Files: e.Files, RawSize: e.RawSize,
			Remote: true,
		})
	}
	return out
}

// remoteImageMetas 返回服务端登记的镜像元数据（新→旧）。
func (s *Server) remoteImageMetas() []storage.ImageMeta {
	if !s.agentReady() {
		return nil
	}
	metas := s.agentServer.ImageMetas()
	sort.SliceStable(metas, func(i, j int) bool { return metas[i].Time > metas[j].Time })
	return metas
}

// imageDetailRemote 按 ID 查远程镜像元数据。
func (s *Server) imageDetailRemote(id string) (storage.ImageMeta, bool) {
	if !s.agentReady() {
		return storage.ImageMeta{}, false
	}
	return s.agentServer.ImageMeta(id)
}
