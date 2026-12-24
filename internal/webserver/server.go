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
	"strings"
	"sync"
	"time"

	"sysos_backup/backup"
	"sysos_backup/image"
	"sysos_backup/internal/version"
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
	cfg      Config
	repo     *storage.Repo
	version  string
	password string

	token     string
	tokenTime time.Time

	mu      sync.Mutex
	tasks   []*Task
	taskSeq int
}

// New 创建控制台服务。
func New(cfg Config) (*Server, error) {
	repo, err := storage.Open(cfg.RepoDir)
	if err != nil {
		return nil, err
	}
	pass, err := loadOrCreatePassword(cfg)
	if err != nil {
		return nil, err
	}
	s := &Server{cfg: cfg, repo: repo, version: version.Version, token: newToken(), tokenTime: time.Now()}
	s.password = pass
	return s, nil
}

// password 字段（登录校验用）。
// 声明在 Server 结构里会破坏上面字面量初始化顺序，这里用独立字段赋值。

func loadOrCreatePassword(cfg Config) (string, error) {
	path := cfg.PasswordFile
	if path == "" {
		path = filepath.Join(cfg.RepoDir, "web-password")
	}
	if b, err := os.ReadFile(path); err == nil {
		if p := strings.TrimSpace(string(b)); p != "" {
			return p, nil
		}
	} else if !os.IsNotExist(err) {
		return "", err
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	pass := hex.EncodeToString(b)
	if err := os.WriteFile(path, []byte(pass+"\n"), 0o600); err != nil {
		return "", err
	}
	log.Printf("Web 控制台初始密码已写入 %s：%s", path, pass)
	log.Printf("请登录后立即修改口令文件；该文件权限 0600，请勿提交到代码仓库。")
	return pass, nil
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

	mux.HandleFunc("POST /api/login", s.handleLogin)
	mux.HandleFunc("GET /api/overview", s.authed(s.handleOverview))
	mux.HandleFunc("GET /api/snapshots", s.authed(s.handleSnapshots))
	mux.HandleFunc("GET /api/snapshots/{id}", s.authed(s.handleSnapshotDetail))
	mux.HandleFunc("GET /api/images", s.authed(s.handleImages))
	mux.HandleFunc("GET /api/images/{id}", s.authed(s.handleImageDetail))
	mux.HandleFunc("GET /api/hosts", s.authed(s.handleHosts))
	mux.HandleFunc("GET /api/tasks", s.authed(s.handleTasks))
	mux.HandleFunc("GET /api/tasks/{id}", s.authed(s.handleTaskDetail))
	mux.HandleFunc("POST /api/backups", s.authed(s.handleCreateBackup))
	mux.HandleFunc("POST /api/restores", s.authed(s.handleCreateRestore))
	mux.HandleFunc("POST /api/verifies", s.authed(s.handleCreateVerify))
	mux.HandleFunc("POST /api/image-backups", s.authed(s.handleCreateImageBackup))
	mux.HandleFunc("POST /api/image-restores", s.authed(s.handleCreateImageRestore))
	mux.HandleFunc("GET /api/info", s.authed(s.handleInfo))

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
	if subtle.ConstantTimeCompare([]byte(req.Password), []byte(s.password)) != 1 {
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
	writeJSON(w, http.StatusOK, map[string]any{
		"version":          s.version,
		"repo":             map[string]any{"root": s.repo.Root(), "encrypted": s.repo.Encrypted(), "chunks": st.Chunks, "disk_bytes": st.DiskBytes, "temp_files": st.TempFiles, "temp_bytes": st.TempBytes},
		"snapshots":        map[string]any{"count": len(snaps), "latest": latestSnap},
		"images":           map[string]any{"count": len(imgs), "latest": latestImage},
		"tasks":            map[string]any{"running": running},
		"tasks_recent":     s.recentTasks(8),
		"snapshots_recent": snaps,
		"hosts":            s.hostList(snaps, imgs),
	})
}

func (s *Server) handleSnapshots(w http.ResponseWriter, r *http.Request) {
	list, err := s.repo.ListSnapshots()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	host, source := r.URL.Query().Get("host"), r.URL.Query().Get("source")
	out := make([]storage.SnapshotInfo, 0, len(list))
	for _, si := range list {
		if host != "" && si.Host != host {
			continue
		}
		if source != "" && si.Source != source {
			continue
		}
		out = append(out, si)
	}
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
	writeJSON(w, http.StatusOK, map[string]any{"images": list})
}

func (s *Server) handleImageDetail(w http.ResponseWriter, r *http.Request) {
	m, err := s.repo.LoadImage(r.PathValue("id"))
	if err != nil {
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

func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"version": s.version, "repo": s.repo.Root(), "encrypted": s.repo.Encrypted()})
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
	}
	if err := readJSON(r, &req); err != nil || req.Source == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "需要 source 字段"})
		return
	}
	id := s.startTask("backup", req.Source, req.Tag, func(t *Task) {
		opts := backup.Options{Progress: func(p backup.Progress) {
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
		p = "index.html"
	}
	if strings.Contains(p, "..") {
		http.NotFound(w, r)
		return
	}
	data, err := fs.ReadFile(staticFS, "static/"+p)
	if err != nil {
		// SPA 回退：非文件路径一律回到 index.html
		data, err = fs.ReadFile(staticFS, "static/index.html")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		p = "index.html"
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
