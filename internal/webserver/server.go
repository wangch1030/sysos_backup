// Package webserver 实现备份一体机的 Web 控制台后端：
// REST API（任务引擎 + 仓库查询）+ 内嵌静态前端（go:embed）。
//
// 控制台运行在一体机/服务端机器上，管理本地仓库；
// agent 机器不需要控制台。认证：口令登录换 token（Bearer / Cookie）。
package webserver

import (
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"sysos_backup/backup"
	"sysos_backup/image"
	"sysos_backup/internal/notify"
	"sysos_backup/internal/server"
	"sysos_backup/internal/version"
	"sysos_backup/internal/wire"
	"sysos_backup/storage"
)

//go:embed static
var staticFS embed.FS

// Config 控制台配置。
type Config struct {
	// RepoDir 是本地备份仓库目录。
	RepoDir string

	// Addr 是监听地址（默认 :8080）。
	Addr string

	// PasswordFile 是口令文件；为空时使用 <RepoDir>/web-password，
	// 不存在则生成随机口令写入（0600）并打印一次。
	PasswordFile string

	// RepoPassFile / RepoKeyFile 是加密仓库的凭据（二选一）：
	// 仓库启用静态加密时必须提供其一，否则控制台无法启动。
	RepoPassFile string
	RepoKeyFile  string

	// AgentServer 非空时启用 agent 编排集成：主机接入（证书签发 +
	// 下载包）、任务派发、远程恢复点展示。由 cmd 在启动内置 mTLS
	// 服务（--mtls-addr/--server-dir）后注入。
	AgentServer *server.Server

	// MTLSAddr 是内置 mTLS 服务的监听地址（仅用于界面提示，可空）。
	MTLSAddr string
}

// Task 是一次异步任务（备份/恢复/校验/镜像）。
type Task struct {
	mu      sync.Mutex
	ID      string         `json:"id"`
	Kind    string         `json:"kind"` // backup/restore/verify/image-backup/image-restore
	Status  string         `json:"status"`
	Target  string         `json:"target"`
	Tag     string         `json:"tag,omitempty"`
	Frac    float64        `json:"frac"` // -1 表示总量未知
	Detail  string         `json:"detail,omitempty"`
	Log     []string       `json:"log,omitempty"`
	Error   string         `json:"error,omitempty"`
	Result  map[string]any `json:"result,omitempty"`
	Created time.Time      `json:"created"`
	Done    time.Time      `json:"done,omitempty"`
}

func (t *Task) setProgress(frac float64, detail string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.Frac = frac
	t.Detail = detail
}

func (t *Task) addLog(line string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.Log) >= 200 {
		t.Log = t.Log[1:]
	}
	t.Log = append(t.Log, line)
}

// Server 控制台服务。
type Server struct {
	cfg         Config
	repo        *storage.Repo
	version     string
	password    string
	passFile    string // 控制台登录口令文件路径（修改口令时写回）
	pwMu        sync.RWMutex
	agentServer *server.Server
	notifier    *notify.Notifier

	token     string
	tokenTime time.Time

	mu      sync.Mutex
	tasks   []*Task
	taskSeq int

	schedMu sync.Mutex
	scheds  []*Schedule
	alerts  []*Alert
	stop    chan struct{}
	tick    time.Duration // 调度循环间隔（测试可调小）

	capAlerted bool // 容量告警迟滞状态（仅调度循环 goroutine 访问）

	anomalyMu   sync.Mutex                // 保护 anomalyHist
	anomalyHist map[string][]anomalyEntry // 备份源 → 最近统计历史（异常检测基线）
}

// Schedule 是一条定时备份策略。
type Schedule struct {
	mu     sync.Mutex
	ID     string `json:"id"`
	Name   string `json:"name"`
	Source string `json:"source"`
	Tag    string `json:"tag,omitempty"`
	// Type 是策略类型：""/"file" = 文件备份，"image" = 整机镜像备份。
	Type string `json:"type,omitempty"`
	// Device 是整机镜像备份的磁盘/镜像文件（Type=image 时必填）。
	Device string `json:"device,omitempty"`
	// Mode 是文件备份模式：full / incremental（缺省）/ differential。
	Mode string `json:"mode,omitempty"`
	// Host 是执行主机：空 = 本机；非空 = 派发到该在线 agent（整机/文件均支持）。
	Host string `json:"host,omitempty"`
	// RetainKeep 是保留份数（仅本机文件备份生效）：每次执行后只保留该备份源
	// 最近 N 个恢复点，更旧的快照文档自动删除；0 = 不限制。
	// 删除的块在保留回收或下次 GC 时物理释放。
	RetainKeep int `json:"retain_keep,omitempty"`
	// GFS 分级保留（仅本机文件备份生效）：每个时间桶只保留最新一份，
	// 各保留最近 K 个桶；与 RetainKeep 组合，被任一规则选中即存活。
	KeepDaily   int `json:"keep_daily,omitempty"`
	KeepWeekly  int `json:"keep_weekly,omitempty"`
	KeepMonthly int `json:"keep_monthly,omitempty"`
	KeepYearly  int `json:"keep_yearly,omitempty"`
	// 二选一：IntervalSec（周期）或 DailyAt（每日 HH:MM，本地时区）
	IntervalSec int    `json:"interval_sec,omitempty"`
	DailyAt     string `json:"daily_at,omitempty"`
	Enabled     bool   `json:"enabled"`
	LastRun     int64  `json:"last_run,omitempty"`
	LastResult  string `json:"last_result,omitempty"`
}

// Alert 是一条告警（任务失败等）。
type Alert struct {
	ID     string `json:"id"`
	Time   int64  `json:"time"`
	Kind   string `json:"kind"`
	Target string `json:"target"`
	Err    string `json:"err"`
}

// New 创建控制台服务。
func New(cfg Config) (*Server, error) {
	repo, err := openRepoWithCreds(cfg)
	if err != nil {
		return nil, err
	}
	pass, passPath, err := loadOrCreatePassword(cfg)
	if err != nil {
		return nil, err
	}
	s := &Server{cfg: cfg, repo: repo, version: version.Version, token: newToken(), tokenTime: time.Now(), agentServer: cfg.AgentServer}
	s.password = pass
	s.passFile = passPath
	s.notifier = notify.New(loadNotifyConfig(cfg.RepoDir))
	s.anomalyHist = s.loadAnomalyHistory()
	s.loadPersisted()
	return s, nil
}

// openRepoWithCreds 打开本地仓库：加密仓库需要凭据（RepoPassFile/RepoKeyFile）。
func openRepoWithCreds(cfg Config) (*storage.Repo, error) {
	repo, err := storage.Open(cfg.RepoDir)
	if errors.Is(err, storage.ErrRepoEncrypted) {
		cred, cerr := repoCredential(cfg)
		if cerr != nil {
			return nil, fmt.Errorf("仓库已启用静态加密，需要凭据（--repo-pass-file 或 --repo-key-file）: %w", cerr)
		}
		return storage.OpenWithCredential(cfg.RepoDir, cred)
	}
	return repo, err
}

// repoCredential 从配置构造仓库凭据（密钥文件优先）。
func repoCredential(cfg Config) (*storage.Credential, error) {
	if cfg.RepoKeyFile != "" {
		b, err := os.ReadFile(cfg.RepoKeyFile)
		if err != nil {
			return nil, err
		}
		return storage.NewCredentialKey(strings.TrimSpace(string(b)))
	}
	if cfg.RepoPassFile != "" {
		b, err := os.ReadFile(cfg.RepoPassFile)
		if err != nil {
			return nil, err
		}
		return storage.NewCredentialPassphrase(strings.TrimSpace(string(b)))
	}
	return nil, errors.New("需要 --repo-pass-file（口令文件）或 --repo-key-file（密钥文件）")
}

// loadNotifyConfig 读取通知配置（notify.json，0600，含邮件口令）。
// 不存在或损坏时返回零值（通知关闭）。
func loadNotifyConfig(repoDir string) notify.Config {
	var cfg notify.Config
	b, err := os.ReadFile(filepath.Join(repoDir, "notify.json"))
	if err != nil {
		return cfg
	}
	if json.Unmarshal(b, &cfg) != nil {
		log.Printf("notify.json 解析失败，通知按未启用处理")
	}
	return cfg
}

// password 字段（登录校验用）。
// 声明在 Server 结构里会破坏上面字面量初始化顺序，这里用独立字段赋值。

// loadOrCreatePassword 读取或生成控制台登录口令，返回（口令, 文件路径）。
func loadOrCreatePassword(cfg Config) (string, string, error) {
	path := cfg.PasswordFile
	if path == "" {
		path = filepath.Join(cfg.RepoDir, "web-password")
	}
	if b, err := os.ReadFile(path); err == nil {
		if p := strings.TrimSpace(string(b)); p != "" {
			return p, path, nil
		}
	} else if !os.IsNotExist(err) {
		return "", path, err
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", path, err
	}
	pass := hex.EncodeToString(b)
	if err := os.WriteFile(path, []byte(pass+"\n"), 0o600); err != nil {
		return "", path, err
	}
	log.Printf("Web 控制台初始密码已写入 %s：%s", path, pass)
	log.Printf("登录后可在控制台「设置」页修改口令；该文件权限 0600，请勿提交到代码仓库。")
	return pass, path, nil
}

func newToken() string {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "fallback-token"
	}
	return hex.EncodeToString(b)
}

// Handler 返回 HTTP 处理器（含认证与静态资源）。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /api/health", s.handleHealth) // 探活端点：不鉴权、只报存活
	mux.HandleFunc("POST /api/login", s.handleLogin)
	mux.HandleFunc("GET /api/overview", s.authed(s.handleOverview))
	mux.HandleFunc("GET /api/snapshots", s.authed(s.handleSnapshots))
	mux.HandleFunc("GET /api/snapshots/{id}", s.authed(s.handleSnapshotDetail))
	mux.HandleFunc("DELETE /api/snapshots/{id}", s.authed(s.handleDeleteSnapshot))
	mux.HandleFunc("POST /api/snapshots/{id}/lock", s.authed(s.handleLockSnapshot))
	mux.HandleFunc("GET /api/images", s.authed(s.handleImages))
	mux.HandleFunc("GET /api/images/{id}", s.authed(s.handleImageDetail))
	mux.HandleFunc("DELETE /api/images/{id}", s.authed(s.handleDeleteImage))
	mux.HandleFunc("POST /api/gc", s.authed(s.handleCreateGC))
	mux.HandleFunc("GET /api/hosts", s.authed(s.handleHosts))
	mux.HandleFunc("GET /api/tasks", s.authed(s.handleTasks))
	mux.HandleFunc("GET /api/tasks/{id}", s.authed(s.handleTaskDetail))
	mux.HandleFunc("POST /api/backups", s.authed(s.handleCreateBackup))
	mux.HandleFunc("POST /api/restores", s.authed(s.handleCreateRestore))
	mux.HandleFunc("POST /api/verifies", s.authed(s.handleCreateVerify))
	mux.HandleFunc("POST /api/image-backups", s.authed(s.handleCreateImageBackup))
	mux.HandleFunc("POST /api/image-restores", s.authed(s.handleCreateImageRestore))
	mux.HandleFunc("POST /api/image-verifies", s.authed(s.handleCreateImageVerify))
	mux.HandleFunc("GET /api/info", s.authed(s.handleInfo))
	mux.HandleFunc("GET /api/schedules", s.authed(s.handleSchedules))
	mux.HandleFunc("POST /api/schedules", s.authed(s.handleCreateSchedule))
	mux.HandleFunc("DELETE /api/schedules/{id}", s.authed(s.handleDeleteSchedule))
	mux.HandleFunc("POST /api/schedules/{id}/toggle", s.authed(s.handleToggleSchedule))
	mux.HandleFunc("POST /api/schedules/{id}/preview", s.authed(s.handleSchedulePreview))
	mux.HandleFunc("GET /api/alerts", s.authed(s.handleAlerts))
	mux.HandleFunc("GET /api/notify", s.authed(s.handleGetNotify))
	mux.HandleFunc("POST /api/notify", s.authed(s.handleSetNotify))
	mux.HandleFunc("POST /api/notify/test", s.authed(s.handleTestNotify))
	mux.HandleFunc("GET /api/settings", s.authed(s.handleGetSettings))
	mux.HandleFunc("POST /api/login/passwd", s.authed(s.handleChangeLoginPassword))
	mux.HandleFunc("POST /api/repo/passwd", s.authed(s.handleChangeRepoPassword))

	// agent 编排（主机接入 / 任务派发 / 程序下载）
	mux.HandleFunc("GET /api/agents", s.authed(s.handleAgents))
	mux.HandleFunc("GET /api/agents/enrolled", s.authed(s.handleEnrolled))
	mux.HandleFunc("POST /api/agents/enroll", s.authed(s.handleEnroll))
	mux.HandleFunc("GET /api/agents/bundle", s.authed(s.handleAgentBundle))
	mux.HandleFunc("GET /api/agent/binary", s.authed(s.handleAgentBinary))
	mux.HandleFunc("POST /api/dispatch", s.authed(s.handleDispatch))

	mux.HandleFunc("/", s.handleStatic)
	return mux
}

// authed 包装需要登录的 API。
func (s *Server) authed(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.checkAuth(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "未登录或会话过期"})
			return
		}
		next(w, r)
	}
}

func (s *Server) checkAuth(r *http.Request) bool {
	if time.Since(s.tokenTime) > 12*time.Hour {
		return false
	}
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		return subtle.ConstantTimeCompare([]byte(strings.TrimPrefix(h, "Bearer ")), []byte(s.token)) == 1
	}
	if c, err := r.Cookie("session"); err == nil {
		return subtle.ConstantTimeCompare([]byte(c.Value), []byte(s.token)) == 1
	}
	return false
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Password string `json:"password"`
	}
	if err := readJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	s.pwMu.RLock()
	current := s.password
	s.pwMu.RUnlock()
	if subtle.ConstantTimeCompare([]byte(req.Password), []byte(current)) != 1 {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "口令错误"})
		return
	}
	s.mu.Lock()
	s.token = newToken()
	s.tokenTime = time.Now()
	s.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: "session", Value: s.token, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: 12 * 3600})
	writeJSON(w, http.StatusOK, map[string]any{"token": s.token})
}

// ---- 查询接口 ----

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	st, err := s.repo.Stats()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	snaps, _ := s.repo.ListSnapshots()
	imgs, _ := s.repo.ListImages()
	running := 0
	for _, t := range s.recentTasks(100) {
		if t.Status == "running" {
			running++
		}
	}
	var latestSnap, latestImage int64
	if len(snaps) > 0 {
		latestSnap = snaps[0].Time
	}
	if len(imgs) > 0 {
		latestImage = imgs[0].Time
	}
	// 仓库所在文件系统的容量水位（阈值告警见通知设置）。
	disk := map[string]any{}
	if total, free, derr := fsUsage(s.repo.Root()); derr == nil && total > 0 {
		disk["total"] = total
		disk["free"] = free
		disk["used_percent"] = (total - free) * 100 / total
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version":          s.version,
		"repo":             map[string]any{"root": s.repo.Root(), "encrypted": s.repo.Encrypted(), "chunks": st.Chunks, "disk_bytes": st.DiskBytes, "temp_files": st.TempFiles, "temp_bytes": st.TempBytes},
		"disk":             disk,
		"snapshots":        map[string]any{"count": len(snaps), "latest": latestSnap},
		"images":           map[string]any{"count": len(imgs), "latest": latestImage},
		"tasks":            map[string]any{"running": running},
		"tasks_recent":     s.recentTasks(8),
		"snapshots_recent": snaps,
		"hosts":            s.hostList(snaps, imgs),
		"alerts":           s.recentAlerts(8),
	})
}

// recentAlerts 返回最近 n 条告警（新→旧）。
func (s *Server) recentAlerts(n int) []*Alert {
	s.schedMu.Lock()
	defer s.schedMu.Unlock()
	out := append([]*Alert(nil), s.alerts...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Time > out[j].Time })
	if len(out) > n {
		out = out[:n]
	}
	return out
}

// snapshotRow 是控制台快照表的行：本地快照与远程（agent 备份、服务端索引）
// 恢复点合并展示，remote 标记来源。
type snapshotRow struct {
	ID         string `json:"id"`
	Time       int64  `json:"time"`
	Host       string `json:"host"`
	Source     string `json:"source"`
	Tag        string `json:"tag,omitempty"`
	Mode       string `json:"mode,omitempty"`
	Files      int    `json:"files"`
	FileErrors int    `json:"file_errors"`
	RawSize    int64  `json:"raw_size"`
	Remote     bool   `json:"remote,omitempty"`
}

func (s *Server) handleSnapshots(w http.ResponseWriter, r *http.Request) {
	list, err := s.repo.ListSnapshots()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	host, source := r.URL.Query().Get("host"), r.URL.Query().Get("source")
	match := func(h, src string) bool {
		return (host == "" || h == host) && (source == "" || src == source)
	}
	out := make([]snapshotRow, 0, len(list))
	for _, si := range list {
		if !match(si.Host, si.Source) {
			continue
		}
		out = append(out, snapshotRow{
			ID: si.ID, Time: si.Time, Host: si.Host, Source: si.Source,
			Tag: si.Tag, Mode: si.Mode, Files: si.Files,
			FileErrors: si.FileErrors, RawSize: si.RawSize,
		})
	}
	// 远程恢复点（agent 备份产生的）：只有索引级元数据，文档是密文。
	for _, row := range s.remoteSnapshotRows() {
		if !match(row.Host, row.Source) {
			continue
		}
		out = append(out, row)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Time > out[j].Time })
	writeJSON(w, http.StatusOK, map[string]any{"snapshots": out})
}

func (s *Server) handleSnapshotDetail(w http.ResponseWriter, r *http.Request) {
	snap, err := s.repo.LoadSnapshot(r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	files := snap.Files
	const maxFiles = 500
	truncated := len(files) > maxFiles
	if truncated {
		files = files[:maxFiles]
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"snapshot":        snap,
		"files":           files,
		"files_truncated": truncated,
	})
}

func (s *Server) handleImages(w http.ResponseWriter, r *http.Request) {
	list, err := s.repo.ListImages()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	// 远程镜像（agent 派发的镜像备份）：元数据登记在服务端，内容块是密文。
	writeJSON(w, http.StatusOK, map[string]any{"images": list, "remote_images": s.remoteImageMetas()})
}

func (s *Server) handleImageDetail(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	m, err := s.repo.LoadImage(id)
	if err != nil {
		if rm, ok := s.imageDetailRemote(id); ok {
			writeJSON(w, http.StatusOK, map[string]any{"image": rm, "remote": true})
			return
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"image": m})
}

func (s *Server) handleHosts(w http.ResponseWriter, r *http.Request) {
	snaps, _ := s.repo.ListSnapshots()
	imgs, _ := s.repo.ListImages()
	writeJSON(w, http.StatusOK, map[string]any{"hosts": s.hostList(snaps, imgs)})
}

type hostInfo struct {
	Host       string   `json:"host"`
	Snapshots  int      `json:"snapshots"`
	Images     int      `json:"images"`
	LastBackup int64    `json:"last_backup"`
	Sources    []string `json:"sources,omitempty"`
}

func (s *Server) hostList(snaps []storage.SnapshotInfo, imgs []storage.ImageMeta) []hostInfo {
	byHost := map[string]*hostInfo{}
	order := []string{}
	add := func(h string) *hostInfo {
		if hi, ok := byHost[h]; ok {
			return hi
		}
		hi := &hostInfo{Host: h}
		byHost[h] = hi
		order = append(order, h)
		return hi
	}
	for _, si := range snaps {
		hi := add(si.Host)
		hi.Snapshots++
		if si.Time > hi.LastBackup {
			hi.LastBackup = si.Time
		}
		hi.sourcesAdd(si.Source)
	}
	for _, m := range imgs {
		hi := add(m.Host)
		hi.Images++
		if m.Time > hi.LastBackup {
			hi.LastBackup = m.Time
		}
		hi.sourcesAdd(m.Source)
	}
	out := make([]hostInfo, 0, len(order))
	for _, h := range order {
		out = append(out, *byHost[h])
	}
	return out
}

func (hi *hostInfo) sourcesAdd(src string) {
	for _, s := range hi.Sources {
		if s == src {
			return
		}
	}
	hi.Sources = append(hi.Sources, src)
}

// handleHealth 探活端点：不鉴权、不泄露仓库信息，仅报存活与版本。
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": s.version})
}

func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"version":         s.version,
		"repo":            s.repo.Root(),
		"encrypted":       s.repo.Encrypted(),
		"cipher":          s.repo.CryptoScheme(),
		"agents_enabled":  s.agentReady(),
		"agent_mtls_addr": s.cfg.MTLSAddr,
	})
}

// ---- 任务接口 ----

func (s *Server) handleTasks(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"tasks": s.recentTasks(50)})
}

func (s *Server) handleTaskDetail(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.tasks {
		if t.ID == r.PathValue("id") {
			writeJSON(w, http.StatusOK, map[string]any{"task": t})
			return
		}
	}
	writeJSON(w, http.StatusNotFound, map[string]any{"error": "任务不存在"})
}

func (s *Server) recentTasks(n int) []*Task {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*Task, 0, len(s.tasks))
	for i := len(s.tasks) - 1; i >= 0 && len(out) < n; i-- {
		out = append(out, s.tasks[i])
	}
	return out
}

func (s *Server) startTask(kind, target, tag string, run func(t *Task)) string {
	s.mu.Lock()
	s.taskSeq++
	id := fmt.Sprintf("task-%d", s.taskSeq)
	t := &Task{ID: id, Kind: kind, Target: target, Tag: tag, Status: "running", Frac: -1, Created: time.Now()}
	s.tasks = append(s.tasks, t)
	if len(s.tasks) > 500 {
		s.tasks = s.tasks[len(s.tasks)-500:]
	}
	s.mu.Unlock()
	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				t.mu.Lock()
				t.Status = "error"
				t.Error = fmt.Sprintf("内部错误: %v", rec)
				t.Done = time.Now()
				t.mu.Unlock()
			}
		}()
		run(t)
		t.mu.Lock()
		st, errStr := t.Status, t.Error
		t.mu.Unlock()
		if st == "error" {
			s.addAlert(t.Kind, t.Target, errors.New(errStr))
		} else if st == "done" {
			// 成功通知受 NotifyOnSuccess 开关控制（缺省关闭）。
			s.notifyAsync(notify.Event{Time: time.Now(), Level: "info", Kind: t.Kind, Target: t.Target, Message: "任务完成"})
		}
	}()
	return id
}

func (t *Task) finish(result map[string]any) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.Status = "done"
	t.Result = result
	t.Done = time.Now()
	if t.Frac < 0 {
		t.Frac = 1
	}
}

func (t *Task) fail(err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.Status = "error"
	t.Error = err.Error()
	t.Done = time.Now()
}

func (s *Server) handleCreateBackup(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Source string `json:"source"`
		Tag    string `json:"tag"`
		Mode   string `json:"mode"` // full / incremental / differential（缺省 incremental）
	}
	if err := readJSON(r, &req); err != nil || req.Source == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "需要 source 字段"})
		return
	}
	id := s.startTask("backup", req.Source, req.Tag, func(t *Task) {
		opts := backup.Options{Mode: req.Mode, Progress: func(p backup.Progress) {
			t.setProgress(-1, fmt.Sprintf("已扫描 %d 个文件，读取 %s，新写入 %s", p.FilesScanned, human(p.BytesScanned), human(p.BytesUploaded)))
			if p.Current != "" {
				t.addLog(p.Current)
			}
		}}
		snap, err := backup.BackupWith(s.repo, req.Source, req.Tag, opts)
		if err != nil {
			t.fail(err)
			return
		}
		s.recordBackupStats(req.Source, anomalyEntry{
			FilesScanned: snap.Stats.FilesScanned, FilesChanged: snap.Stats.FilesChanged,
			BytesScanned: snap.Stats.BytesScanned, BytesUploaded: snap.Stats.BytesUploaded,
		}, req.Tag)
		t.finish(map[string]any{"snapshot_id": snap.ID, "stats": snap.Stats, "errors": snap.Errors})
	})
	writeJSON(w, http.StatusAccepted, map[string]any{"task_id": id})
}

func (s *Server) handleCreateRestore(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SnapshotID string `json:"snapshot_id"`
		Dest       string `json:"dest"`
	}
	if err := readJSON(r, &req); err != nil || req.SnapshotID == "" || req.Dest == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "需要 snapshot_id 与 dest 字段"})
		return
	}
	id := s.startTask("restore", req.SnapshotID+" -> "+req.Dest, "", func(t *Task) {
		if _, err := s.repo.LoadSnapshot(req.SnapshotID); err != nil {
			t.fail(err)
			return
		}
		files, bytes, err := backup.RestoreWith(s.repo, req.SnapshotID, req.Dest, func(done, tot int64) {
			t.setProgress(float64(done)/float64(tot), fmt.Sprintf("已恢复 %d/%d 个文件", done, tot))
		})
		if err != nil {
			t.fail(err)
			return
		}
		t.finish(map[string]any{"files": files, "bytes": bytes})
	})
	writeJSON(w, http.StatusAccepted, map[string]any{"task_id": id})
}

func (s *Server) handleCreateVerify(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SnapshotID string `json:"snapshot_id"`
	}
	_ = readJSON(r, &req) // 允许空 body（全仓库校验）
	id := s.startTask("verify", req.SnapshotID, "", func(t *Task) {
		t.setProgress(-1, "校验中（逐块解压 + 重算指纹）…")
		var res *storage.VerifyResult
		var err error
		if req.SnapshotID != "" {
			res, err = s.repo.VerifySnapshot(req.SnapshotID)
		} else {
			res, err = s.repo.VerifyAll()
		}
		if err != nil {
			t.fail(err)
			return
		}
		t.finish(map[string]any{"checked": res.Checked, "missing": res.Missing, "corrupt": res.Corrupt, "ok": res.OK(), "details": res.Details})
	})
	writeJSON(w, http.StatusAccepted, map[string]any{"task_id": id})
}

func (s *Server) handleCreateImageBackup(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Device string `json:"device"`
		Tag    string `json:"tag"`
	}
	if err := readJSON(r, &req); err != nil || req.Device == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "需要 device 字段"})
		return
	}
	id := s.startTask("image-backup", req.Device, req.Tag, func(t *Task) {
		opts := image.Options{Progress: func(p image.Progress) {
			t.setProgress(-1, fmt.Sprintf("已读取 %s，新写入 %s，跳过空隙 %s", human(p.BytesRead), human(p.BytesUploaded), human(p.SkippedGapBytes)))
		}}
		meta, err := image.Backup(s.repo, req.Device, req.Tag, opts)
		if err != nil {
			t.fail(err)
			return
		}
		t.finish(map[string]any{"image_id": meta.ID, "stats": meta.Stats, "notes": meta.Notes})
	})
	writeJSON(w, http.StatusAccepted, map[string]any{"task_id": id})
}

// handleCreateImageVerify 校验镜像完整性（本地仓库）：
// image_id 为空时校验全部镜像。逐块读取 + 重算 SHA-256。
func (s *Server) handleCreateImageVerify(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ImageID string `json:"image_id"`
	}
	_ = readJSON(r, &req) // 允许空 body（校验全部镜像）
	target := req.ImageID
	if target == "" {
		target = "全部镜像"
	}
	id := s.startTask("image-verify", target, "", func(t *Task) {
		t.setProgress(-1, "校验中（逐块读取 + 重算指纹）…")
		var results []*image.VerifyResult
		var err error
		if req.ImageID != "" {
			var res *image.VerifyResult
			res, err = image.Verify(s.repo, req.ImageID, nil)
			results = []*image.VerifyResult{res}
		} else {
			results, err = image.VerifyAll(s.repo, nil)
		}
		if err != nil {
			t.fail(err)
			return
		}
		bad := 0
		for _, res := range results {
			if !res.OK() {
				bad++
			}
		}
		t.finish(map[string]any{"images": len(results), "bad": bad, "results": results})
	})
	writeJSON(w, http.StatusAccepted, map[string]any{"task_id": id})
}

// handleDeleteSnapshot 删除本地快照恢复点。其块成为孤儿——运行 GC 前
// 数据仍在盘上（误删可止损）。远程恢复点（agent 备份产生）由服务端
// 管理，本入口不提供删除。
func (s *Server) handleDeleteSnapshot(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.repo.DeleteSnapshot(id); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "note": "块已成孤儿，运行 GC 后才释放空间"})
}

// handleDeleteImage 删除本地镜像恢复点（语义同 handleDeleteSnapshot）。
func (s *Server) handleDeleteImage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.repo.DeleteImage(id); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "note": "块已成孤儿，运行 GC 后才释放空间"})
}

// handleLockSnapshot 锁定/解锁快照（删除保护，防勒索阶段一）。
// POST /api/snapshots/{id}/lock
// body：{"until":"2027-01-01"} / {"until":"2027-01-01 12:00"} / {"unlock":true}
func (s *Server) handleLockSnapshot(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Until  string `json:"until"`
		Unlock bool   `json:"unlock"`
	}
	if err := readJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请求体解析失败"})
		return
	}
	if req.Unlock {
		if err := s.repo.UnlockSnapshot(id); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	until, err := parseLockUntil(req.Until)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if err := s.repo.LockSnapshot(id, until); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "locked_until": until.UnixNano()})
}

// parseLockUntil 解析锁定到期时间："2006-01-02 15:04" 或 "2006-01-02"
// （日期视为当天 23:59:59）；必须是未来时刻。
func parseLockUntil(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	for _, layout := range []string{"2006-01-02 15:04", "2006-01-02"} {
		t, err := time.ParseInLocation(layout, s, time.Local)
		if err != nil {
			continue
		}
		if layout == "2006-01-02" {
			t = t.Add(24*time.Hour - time.Second) // 当天末尾
		}
		if !t.After(time.Now()) {
			return time.Time{}, errors.New("锁定到期时间必须晚于当前时间")
		}
		return t, nil
	}
	return time.Time{}, errors.New("时间格式应为 2006-01-02 或 2006-01-02 15:04")
}

// handleCreateGC 创建孤儿块回收任务（mark-and-sweep）。
// 有备份任务在运行时拒绝：未提交文档的新块会被误判为孤儿。
func (s *Server) handleCreateGC(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DryRun bool `json:"dry_run"`
	}
	_ = readJSON(r, &req) // 允许空 body
	if !req.DryRun && s.gcBusyExcept("") {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "有备份任务正在运行，请等其完成后再回收（GC 不得与备份并发）",
		})
		return
	}
	target := "仓库（孤儿块回收）"
	if req.DryRun {
		target += " · 仅统计"
	}
	id := s.startTask("gc", target, "", func(t *Task) {
		t.setProgress(-1, "GC 运行中：收集可达指纹 → 扫描 data/ …")
		res, err := s.repo.GC(storage.GCOptions{DryRun: req.DryRun})
		if err != nil {
			t.fail(err)
			return
		}
		t.finish(map[string]any{
			"dry_run": res.DryRun, "scanned": res.Scanned, "orphans": res.Orphans,
			"freed_bytes": res.FreedBytes, "deleted": res.Deleted, "details": res.Details,
		})
	})
	writeJSON(w, http.StatusAccepted, map[string]any{"task_id": id})
}

func (s *Server) handleCreateImageRestore(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ImageID  string `json:"image_id"`
		Device   string `json:"device"`
		ZeroFill bool   `json:"zero_fill"`
	}
	if err := readJSON(r, &req); err != nil || req.ImageID == "" || req.Device == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "需要 image_id 与 device 字段"})
		return
	}
	id := s.startTask("image-restore", req.ImageID+" -> "+req.Device, "", func(t *Task) {
		t.setProgress(-1, "镜像恢复中（逐块读取 + 回写）…")
		written, err := image.Restore(s.repo, req.ImageID, req.Device, image.RestoreOptions{ZeroFill: req.ZeroFill})
		if err != nil {
			t.fail(err)
			return
		}
		t.finish(map[string]any{"written": written})
	})
	writeJSON(w, http.StatusAccepted, map[string]any{"task_id": id})
}

// ---- 静态资源 ----

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	p := strings.TrimPrefix(r.URL.Path, "/")
	if p == "" {
		p = "static/index.html"
	}
	if strings.Contains(p, "..") {
		http.NotFound(w, r)
		return
	}
	// 嵌入根下就是 static/ 目录：/static/x.css 与 /x.css 都映射到 static/x.css
	if !strings.HasPrefix(p, "static/") {
		p = "static/" + p
	}
	data, err := fs.ReadFile(staticFS, p)
	if err != nil {
		// SPA 回退：非文件路径一律回到 index.html
		data, err = fs.ReadFile(staticFS, "static/index.html")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		p = "static/index.html"
	}
	ctype := mime.TypeByExtension(filepath.Ext(p))
	if ctype == "" {
		ctype = "text/plain; charset=utf-8"
	}
	w.Header().Set("Content-Type", ctype)
	w.Write(data)
}

// ---- 工具 ----

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func readJSON(r *http.Request, v any) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return err
	}
	if len(body) == 0 {
		return errors.New("空请求体")
	}
	return json.Unmarshal(body, v)
}

func human(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// ---- 调度与告警 ----

// Start 启动调度循环（幂等）。ListenAndServe/Serve 会自动调用。
func (s *Server) Start() {
	s.schedMu.Lock()
	if s.stop != nil {
		s.schedMu.Unlock()
		return
	}
	s.stop = make(chan struct{})
	stop := s.stop
	s.schedMu.Unlock()
	go s.schedLoop(stop)
}

// Stop 停止调度循环。
func (s *Server) Stop() {
	s.schedMu.Lock()
	stop := s.stop
	s.stop = nil
	s.schedMu.Unlock()
	if stop != nil {
		close(stop)
	}
}

func (s *Server) schedLoop(stop chan struct{}) {
	interval := s.tick
	if interval <= 0 {
		interval = 15 * time.Second
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-stop:
			return
		case <-tick.C:
			s.runDueSchedules(time.Now())
			s.checkCapacity()
		}
	}
}

// checkCapacity 检查仓库磁盘水位：越过通知页配置的阈值时告警（外发通知）。
// 仅调度循环单 goroutine 调用，无需加锁。
func (s *Server) checkCapacity() {
	pct := s.notifier.Config().DiskAlertPercent
	if pct <= 0 {
		s.capAlerted = false
		return
	}
	total, free, err := fsUsage(s.cfg.RepoDir)
	if err != nil || total == 0 {
		return
	}
	s.capacityStep((total-free)*100/total, uint64(pct), human(int64(free)))
}

// capacityStep 是水位判定的可测核心：越过阈值告警一次；
// 回落到阈值下方 2 个百分点才复位（迟滞防抖，避免临界抖动刷屏）。
func (s *Server) capacityStep(usedPct, threshold uint64, freeStr string) {
	if !s.capAlerted && usedPct >= threshold {
		s.capAlerted = true
		s.addAlert("capacity", s.cfg.RepoDir, fmt.Errorf(
			"磁盘水位 %d%% 已达阈值 %d%%（剩余 %s）", usedPct, threshold, freeStr))
		return
	}
	if s.capAlerted && usedPct+2 < threshold {
		s.capAlerted = false
	}
}

// runDueSchedules 检查每条启用的策略是否到期，到期则发起备份任务。
func (s *Server) runDueSchedules(now time.Time) {
	s.schedMu.Lock()
	list := append([]*Schedule(nil), s.scheds...)
	s.schedMu.Unlock()
	for _, sc := range list {
		sc.mu.Lock()
		if !sc.Enabled {
			sc.mu.Unlock()
			continue
		}
		due := false
		switch {
		case sc.IntervalSec > 0:
			due = sc.LastRun == 0 || now.UnixNano()-sc.LastRun >= int64(sc.IntervalSec)*int64(time.Second)
		case sc.DailyAt != "":
			hh, mm, ok := parseHHMM(sc.DailyAt)
			if ok && now.Hour() == hh && now.Minute() == mm {
				due = sc.LastRun == 0 || time.Unix(0, sc.LastRun).Format("2006-01-02") != now.Format("2006-01-02")
			}
		}
		if !due {
			sc.mu.Unlock()
			continue
		}
		sc.LastRun = now.UnixNano()
		kind, source, tag := "backup", sc.Source, sc.Tag
		device, mode, host := sc.Device, sc.Mode, sc.Host
		policy := retentionPolicy{
			KeepLast: sc.RetainKeep, KeepDaily: sc.KeepDaily,
			KeepWeekly: sc.KeepWeekly, KeepMonthly: sc.KeepMonthly,
			KeepYearly: sc.KeepYearly,
		}
		if sc.Type == "image" {
			kind = "image-backup"
		}
		sc.mu.Unlock()
		s.runSchedule(kind, source, device, tag, mode, host, policy)
	}
}

// runSchedule 执行一条到期策略：本机文件备份 / 本机镜像备份 / 派发到 agent。
func (s *Server) runSchedule(kind, source, device, tag, mode, host string, policy retentionPolicy) {
	if host != "" {
		params := wire.TaskMsg{Kind: kind, Source: source, Device: device, Tag: tag, Mode: mode}
		target := host + ": " + source + device
		if _, _, err := s.dispatchToAgent(kind, host, params, target, tag); err != nil {
			// 派发失败（agent 离线等）：记告警，下个周期自动重试。
			s.addAlert(kind, target, err)
		}
		return
	}
	if kind == "image-backup" {
		s.startTask(kind, device, tag, func(t *Task) {
			opts := image.Options{Progress: func(p image.Progress) {
				t.setProgress(-1, fmt.Sprintf("已读取 %s，新写入 %s，跳过空隙 %s", human(p.BytesRead), human(p.BytesUploaded), human(p.SkippedGapBytes)))
			}}
			meta, err := image.Backup(s.repo, device, tag, opts)
			if err != nil {
				t.fail(err)
				return
			}
			t.finish(map[string]any{"image_id": meta.ID, "stats": meta.Stats})
		})
		return
	}
	s.startTask(kind, source, tag, func(t *Task) {
		opts := backup.Options{Mode: mode, Progress: func(p backup.Progress) {
			t.setProgress(-1, fmt.Sprintf("已扫描 %d 个文件，读取 %s", p.FilesScanned, human(p.BytesScanned)))
		}}
		snap, err := backup.BackupWith(s.repo, source, tag, opts)
		if err != nil {
			t.fail(err)
			return
		}
		s.recordBackupStats(source, anomalyEntry{
			FilesScanned: snap.Stats.FilesScanned, FilesChanged: snap.Stats.FilesChanged,
			BytesScanned: snap.Stats.BytesScanned, BytesUploaded: snap.Stats.BytesUploaded,
		}, tag)
		result := map[string]any{"snapshot_id": snap.ID, "stats": snap.Stats}
		// 保留策略（keep-last / GFS）：多余的恢复点删除文档；空闲时顺带回收孤儿块。
		if deleted, delIDs := s.applyRetentionPolicy(source, policy); deleted > 0 {
			result["retention_deleted"] = deleted
			result["retention_deleted_ids"] = delIDs
			if !s.gcBusyExcept(t.ID) {
				if gcRes, err := s.repo.GC(storage.GCOptions{}); err == nil {
					result["gc_freed_bytes"] = gcRes.FreedBytes
				}
			}
		}
		t.finish(result)
	})
}

// gcBusyExcept 报告除 excludeID 外是否有"会写新块"的任务在运行
// （文件/镜像备份）。有则 GC 必须回避：未提交文档的新块会被误判为孤儿。
func (s *Server) gcBusyExcept(excludeID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.tasks {
		if t.ID == excludeID || t.Status != "running" {
			continue
		}
		if t.Kind == "backup" || t.Kind == "image-backup" {
			return true
		}
	}
	return false
}

func parseHHMM(s string) (int, int, bool) {
	if len(s) != 5 || s[2] != ':' {
		return 0, 0, false
	}
	hh, err1 := strconv.Atoi(s[:2])
	mm, err2 := strconv.Atoi(s[3:])
	if err1 != nil || err2 != nil || hh > 23 || mm > 59 {
		return 0, 0, false
	}
	return hh, mm, true
}

func (s *Server) handleSchedules(w http.ResponseWriter, r *http.Request) {
	s.schedMu.Lock()
	out := append([]*Schedule(nil), s.scheds...)
	s.schedMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"schedules": out})
}

func (s *Server) handleCreateSchedule(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name        string `json:"name"`
		Source      string `json:"source"`
		Tag         string `json:"tag"`
		Type        string `json:"type"`        // ""/"file" 文件备份；"image" 整机镜像
		Device      string `json:"device"`      // Type=image 时必填
		Mode        string `json:"mode"`        // 文件备份模式
		Host        string `json:"host"`        // 执行主机（空=本机）
		RetainKeep  int    `json:"retain_keep"` // 保留份数（仅本机文件备份）
		KeepDaily   int    `json:"keep_daily"`
		KeepWeekly  int    `json:"keep_weekly"`
		KeepMonthly int    `json:"keep_monthly"`
		KeepYearly  int    `json:"keep_yearly"`
		IntervalSec int    `json:"interval_sec"`
		DailyAt     string `json:"daily_at"`
	}
	if err := readJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if req.Name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "需要 name"})
		return
	}
	kind := req.Type
	if kind == "" {
		kind = "file"
	}
	switch kind {
	case "file":
		if req.Source == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "文件备份需要 source"})
			return
		}
	case "image":
		if req.Device == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "整机镜像备份需要 device"})
			return
		}
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "type 仅支持 file/image"})
		return
	}
	switch req.Mode {
	case "", "full", "incremental", "differential":
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "mode 仅支持 full/incremental/differential"})
		return
	}
	if req.Host != "" && !s.agentReady() {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "agent 编排未启用，不能派发到主机"})
		return
	}
	if req.RetainKeep < 0 || req.KeepDaily < 0 || req.KeepWeekly < 0 || req.KeepMonthly < 0 || req.KeepYearly < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "保留规则不能为负"})
		return
	}
	if req.Host != "" && (req.RetainKeep > 0 || req.KeepDaily > 0 || req.KeepWeekly > 0 || req.KeepMonthly > 0 || req.KeepYearly > 0) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "保留策略仅对本机文件备份生效，派发策略请勿设置"})
		return
	}
	if req.IntervalSec <= 0 && req.DailyAt == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "需要 interval_sec 或 daily_at 之一"})
		return
	}
	if req.DailyAt != "" {
		if _, _, ok := parseHHMM(req.DailyAt); !ok {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "daily_at 格式应为 HH:MM"})
			return
		}
	}
	s.schedMu.Lock()
	sc := &Schedule{ID: fmt.Sprintf("sch-%d", len(s.scheds)+1), Name: req.Name, Source: req.Source,
		Tag: req.Tag, Type: kind, Device: req.Device, Mode: req.Mode, Host: req.Host,
		RetainKeep: req.RetainKeep, KeepDaily: req.KeepDaily, KeepWeekly: req.KeepWeekly,
		KeepMonthly: req.KeepMonthly, KeepYearly: req.KeepYearly,
		IntervalSec: req.IntervalSec, DailyAt: req.DailyAt, Enabled: true}
	s.scheds = append(s.scheds, sc)
	s.persistSchedulesLocked()
	s.schedMu.Unlock()
	writeJSON(w, http.StatusAccepted, map[string]any{"schedule": sc})
}

func (s *Server) handleDeleteSchedule(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.schedMu.Lock()
	kept := s.scheds[:0]
	found := false
	for _, sc := range s.scheds {
		if sc.ID == id {
			found = true
			continue
		}
		kept = append(kept, sc)
	}
	s.scheds = kept
	if found {
		s.persistSchedulesLocked()
	}
	s.schedMu.Unlock()
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "策略不存在"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleToggleSchedule(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := readJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	id := r.PathValue("id")
	s.schedMu.Lock()
	defer s.schedMu.Unlock()
	for _, sc := range s.scheds {
		if sc.ID == id {
			sc.mu.Lock()
			sc.Enabled = req.Enabled
			sc.mu.Unlock()
			s.persistSchedulesLocked()
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
			return
		}
	}
	writeJSON(w, http.StatusNotFound, map[string]any{"error": "策略不存在"})
}

func (s *Server) handleAlerts(w http.ResponseWriter, r *http.Request) {
	s.schedMu.Lock()
	out := append([]*Alert(nil), s.alerts...)
	s.schedMu.Unlock()
	// 新→旧
	sort.SliceStable(out, func(i, j int) bool { return out[i].Time > out[j].Time })
	writeJSON(w, http.StatusOK, map[string]any{"alerts": out})
}

// addAlert 记录一条告警并落盘（上限 200 条）。
func (s *Server) addAlert(kind, target string, err error) {
	s.schedMu.Lock()
	a := &Alert{ID: fmt.Sprintf("alert-%d", time.Now().UnixNano()), Time: time.Now().UnixNano(), Kind: kind, Target: target, Err: err.Error()}
	s.alerts = append(s.alerts, a)
	if len(s.alerts) > 200 {
		s.alerts = s.alerts[len(s.alerts)-200:]
	}
	s.persistAlertsLocked()
	s.schedMu.Unlock()
	// 外部通知（webhook/邮件）异步分发；未启用时为零开销。
	s.notifyAsync(notify.Event{
		Time: time.Now(), Level: "error", Kind: kind, Target: target, Message: err.Error(),
	})
}

// notifyAsync 按配置异步分发通知：失败告警总是发送（启用时），
// 成功通知受 NotifyOnSuccess 开关控制。渠道错误只记日志，不影响主流程。
func (s *Server) notifyAsync(ev notify.Event) {
	cfg := s.notifier.Config()
	if !cfg.Enabled {
		return
	}
	if ev.Level != "error" && !cfg.NotifyOnSuccess {
		return
	}
	go func() {
		if err := s.notifier.Send(ev); err != nil {
			log.Printf("通知分发失败（%s %s）: %v", ev.Level, ev.Kind, err)
		}
	}()
}

func (s *Server) persistSchedulesLocked() {
	b, err := json.MarshalIndent(s.scheds, "", "  ")
	if err != nil {
		return
	}
	writeJSONFile(filepath.Join(s.cfg.RepoDir, "schedules.json"), b)
}

func (s *Server) persistAlertsLocked() {
	b, err := json.MarshalIndent(s.alerts, "", "  ")
	if err != nil {
		return
	}
	writeJSONFile(filepath.Join(s.cfg.RepoDir, "alerts.json"), b)
}

func writeJSONFile(path string, b []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

// loadPersisted 启动时读回调度策略与告警。
func (s *Server) loadPersisted() {
	if b, err := os.ReadFile(filepath.Join(s.cfg.RepoDir, "schedules.json")); err == nil {
		var list []*Schedule
		if json.Unmarshal(b, &list) == nil {
			s.scheds = list
		}
	}
	if b, err := os.ReadFile(filepath.Join(s.cfg.RepoDir, "alerts.json")); err == nil {
		var list []*Alert
		if json.Unmarshal(b, &list) == nil {
			s.alerts = list
		}
	}
}
