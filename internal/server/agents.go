// 服务端 agent 编排：连接注册表 + 任务派发与追踪 + 管理 HTTP API。
//
// 这是"备份一体机"的核心语义：服务端不等待客户端上门，而是**主动派发**
// 任务到任意已接入主机的 agent（文件备份/恢复、整机镜像备份/恢复），
// 因此天然支持异机恢复——源主机备份、目标主机恢复，只需两条派发记录。
package server

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"sysos_backup/internal/wire"
	"sysos_backup/storage"
)

// ---- 连接注册表 ----

// agentConn 是一条已注册的常驻 agent 连接。
type agentConn struct {
	host       string
	sess       *session
	connected  time.Time
	lastSeen   time.Time
	currentTsk string // 正在执行的任务 ID（空 = 空闲）
}

// agentRegistry 维护 host → 活跃 agent 连接。
type agentRegistry struct {
	mu    sync.RWMutex
	conns map[string]*agentConn
	tasks *TaskManager
}

func newAgentRegistry(tm *TaskManager) *agentRegistry {
	return &agentRegistry{conns: map[string]*agentConn{}, tasks: tm}
}

func (r *agentRegistry) register(sess *session, host string) *agentConn {
	ac := &agentConn{host: host, sess: sess, connected: time.Now(), lastSeen: time.Now()}
	r.mu.Lock()
	r.conns[host] = ac
	r.mu.Unlock()
	return ac
}

func (r *agentRegistry) unregister(host string, sess *session) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ac, ok := r.conns[host]; ok && ac.sess == sess {
		delete(r.conns, host)
		// 该主机上未完成的任务随连接断开而失败（agent 重连后可重新派发）。
		r.tasks.failHostTasks(host, "agent 连接断开")
	}
}

func (r *agentRegistry) touch(host string) {
	r.mu.Lock()
	if ac, ok := r.conns[host]; ok {
		ac.lastSeen = time.Now()
	}
	r.mu.Unlock()
}

func (r *agentRegistry) setTask(host, taskID string) {
	r.mu.Lock()
	if ac, ok := r.conns[host]; ok {
		ac.currentTsk = taskID
	}
	r.mu.Unlock()
}

// get 返回指定主机的活跃连接。
func (r *agentRegistry) get(host string) (*agentConn, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ac, ok := r.conns[host]
	return ac, ok
}

// snapshot 返回连接列表（按主机名排序）。
func (r *agentRegistry) snapshot() []AgentInfo {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]AgentInfo, 0, len(r.conns))
	for _, ac := range r.conns {
		out = append(out, AgentInfo{
			Host: ac.host, Connected: ac.connected, LastSeen: ac.lastSeen,
			Busy: ac.currentTsk != "", CurrentTask: ac.currentTsk,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Host < out[j].Host })
	return out
}

// AgentInfo 是控制台/API 看到的 agent 状态。
type AgentInfo struct {
	Host        string    `json:"host"`
	Connected   time.Time `json:"connected"`
	LastSeen    time.Time `json:"last_seen"`
	Busy        bool      `json:"busy"`
	CurrentTask string    `json:"current_task,omitempty"`
}

// ---- 任务编排 ----

// 任务状态。
const (
	TaskQueued  = "queued"
	TaskRunning = "running"
	TaskDone    = "done"
	TaskError   = "error"
)

// Task 是一条派发记录（内存态；进程重启后历史不保留，
// 备份产物本身在仓库/索引中，不受影响）。
type Task struct {
	ID       string          `json:"id"`
	Kind     string          `json:"kind"`
	Host     string          `json:"host"`
	Status   string          `json:"status"`
	Params   wire.TaskMsg    `json:"params"`
	Frac     float64         `json:"frac"`
	Detail   string          `json:"detail,omitempty"`
	Result   json.RawMessage `json:"result,omitempty"`
	Error    string          `json:"error,omitempty"`
	Created  time.Time       `json:"created"`
	Finished time.Time       `json:"finished,omitempty"`
}

// TaskManager 追踪所有派发任务。
type TaskManager struct {
	mu    sync.Mutex
	tasks map[string]*Task
	order []string // 创建顺序（新→旧展示时反转）
	reg   *agentRegistry
}

func newTaskManager(reg *agentRegistry) *TaskManager {
	return &TaskManager{tasks: map[string]*Task{}, reg: reg}
}

// newTaskID 生成任务 ID。
func newTaskID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("task-%d", time.Now().UnixNano())
	}
	return "task-" + hex.EncodeToString(b)
}

// Submit 派发一条任务到指定主机的 agent。
// 参数经 params 传入（kind/source/device/tag/dest/snapshot_id/image_id/zero_fill）。
func (tm *TaskManager) Submit(kind, host string, params wire.TaskMsg) (*Task, error) {
	if !validTaskKind(kind) {
		return nil, fmt.Errorf("未知任务类型 %q（支持 backup/restore/image-backup/image-restore）", kind)
	}
	ac, ok := tm.reg.get(host)
	if !ok {
		return nil, fmt.Errorf("主机 %q 没有活跃 agent 连接", host)
	}
	t := &Task{
		ID: newTaskID(), Kind: kind, Host: host,
		Status: TaskRunning, Created: time.Now(),
	}
	params.ID = t.ID
	params.Kind = kind
	t.Params = params

	tm.mu.Lock()
	tm.tasks[t.ID] = t
	tm.order = append(tm.order, t.ID)
	tm.mu.Unlock()

	tm.reg.setTask(host, t.ID)
	if err := ac.sess.pushTask(&params); err != nil {
		t.Status, t.Error, t.Finished = TaskError, "派发失败: "+err.Error(), time.Now()
		tm.reg.setTask(host, "")
	}
	return t, nil
}

// progress 记录 agent 回传的进度。
func (tm *TaskManager) progress(msg *wire.TaskMsg) {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	t, ok := tm.tasks[msg.ID]
	if !ok || t.Status != TaskRunning {
		return
	}
	t.Frac, t.Detail = msg.Frac, msg.Detail
}

// complete 记录任务结果。
func (tm *TaskManager) complete(msg *wire.TaskMsg) {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	t, ok := tm.tasks[msg.ID]
	if !ok {
		return
	}
	t.Finished = time.Now()
	if msg.Error != "" {
		t.Status, t.Error = TaskError, msg.Error
	} else {
		t.Status, t.Result = TaskDone, msg.Result
	}
	tm.reg.setTask(t.Host, "")
}

// failHostTasks 把某主机所有未完成任务标记为失败（连接断开时调用）。
func (tm *TaskManager) failHostTasks(host, reason string) {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	for _, t := range tm.tasks {
		if t.Host == host && (t.Status == TaskQueued || t.Status == TaskRunning) {
			t.Status, t.Error, t.Finished = TaskError, reason, time.Now()
		}
	}
}

// Get 查一条任务（返回副本，调用方可安全读取字段）。
func (tm *TaskManager) Get(id string) (*Task, bool) {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	t, ok := tm.tasks[id]
	if !ok {
		return nil, false
	}
	cp := *t
	return &cp, true
}

// List 返回全部任务（新→旧）。
func (tm *TaskManager) List() []Task {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	out := make([]Task, 0, len(tm.order))
	for i := len(tm.order) - 1; i >= 0; i-- {
		if t, ok := tm.tasks[tm.order[i]]; ok {
			out = append(out, *t)
		}
	}
	return out
}

func validTaskKind(k string) bool {
	switch k {
	case "backup", "restore", "image-backup", "image-restore":
		return true
	}
	return false
}

// ---- 供控制台（webserver）复用的编排入口 ----

// Agents 返回当前在线的 agent 列表。
func (s *Server) Agents() []AgentInfo { return s.agents.snapshot() }

// SubmitAgentTask 派发一条任务到指定主机的常驻 agent。
func (s *Server) SubmitAgentTask(kind, host string, params wire.TaskMsg) (*Task, error) {
	return s.tasks.Submit(kind, host, params)
}

// AgentTask 查询一条派发给 agent 的任务（副本）。
func (s *Server) AgentTask(id string) (*Task, bool) { return s.tasks.Get(id) }

// ServiceDir 返回服务目录（ca.pem / team.key / admin-token / hosts 所在处）。
func (s *Server) ServiceDir() string { return s.cfg.Dir }

// SnapshotIndex 返回快照索引条目（明文元数据：id/时间/主机/源/标签/模式/统计）。
// 控制台用它展示"远程 agent 备份的恢复点"——文档本体是密文，控制台不解。
func (s *Server) SnapshotIndex() []wire.IndexEntry { return s.index.List("", "") }

// ImageMetas 返回服务端登记的全部镜像元数据（agent 镜像备份时经 image-save 登记）。
func (s *Server) ImageMetas() []storage.ImageMeta {
	s.images.mu.Lock()
	defer s.images.mu.Unlock()
	out := make([]storage.ImageMeta, 0, len(s.images.Metas))
	for _, raw := range s.images.Metas {
		var m storage.ImageMeta
		if json.Unmarshal(raw, &m) == nil {
			out = append(out, m)
		}
	}
	return out
}

// ImageMeta 按 ID 查一个镜像元数据。
func (s *Server) ImageMeta(id string) (storage.ImageMeta, bool) {
	raw, ok := s.images.Get(id)
	if !ok {
		return storage.ImageMeta{}, false
	}
	var m storage.ImageMeta
	if err := json.Unmarshal(raw, &m); err != nil {
		return storage.ImageMeta{}, false
	}
	return m, true
}

// ---- 管理 HTTP API ----

// adminTokenPath 是管理令牌文件（首启自动生成，0600）。
func adminTokenPath(dir string) string { return filepath.Join(dir, "admin-token") }

// loadOrCreateAdminToken 读取或生成管理令牌。
func loadOrCreateAdminToken(dir string) (string, error) {
	p := adminTokenPath(dir)
	if b, err := os.ReadFile(p); err == nil {
		return strings.TrimSpace(string(b)), nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	tok := hex.EncodeToString(b)
	if err := os.WriteFile(p, []byte(tok+"\n"), 0o600); err != nil {
		return "", err
	}
	return tok, nil
}

// AdminHandler 返回管理 API 的 http.Handler（令牌经 Bearer 头或 X-Admin-Token 校验）。
//
//	GET  /agents          在线 agent 列表
//	GET  /tasks           任务列表（新→旧）
//	POST /tasks           派发任务 {"kind","host","source","device","tag","dest","snapshot_id","image_id","zero_fill"}
//	GET  /tasks/{id}      任务详情
func (s *Server) AdminHandler(token string) http.Handler {
	mux := http.NewServeMux()
	auth := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			tok := r.Header.Get("Authorization")
			tok = strings.TrimPrefix(tok, "Bearer ")
			if tok == r.Header.Get("Authorization") { // 没有 Bearer 前缀
				tok = r.Header.Get("X-Admin-Token")
			}
			if subtle.ConstantTimeCompare([]byte(tok), []byte(token)) != 1 {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "令牌无效"})
				return
			}
			next(w, r)
		}
	}
	mux.HandleFunc("/agents", auth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 GET"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"agents": s.agents.snapshot()})
	}))
	mux.HandleFunc("/tasks", auth(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			writeJSON(w, http.StatusOK, map[string]any{"tasks": s.tasks.List()})
		case http.MethodPost:
			var req struct {
				Kind        string `json:"kind"`
				Host        string `json:"host"`
				Source      string `json:"source"`
				Device      string `json:"device"`
				Tag         string `json:"tag"`
				Mode        string `json:"mode"`
				Dest        string `json:"dest"`
				Snapshot    string `json:"snapshot_id"`
				Image       string `json:"image_id"`
				ZeroFill    bool   `json:"zero_fill"`
				RateLimitKB int    `json:"rate_limit_kb"` // 传输限速（KB/s，0=用 agent 默认）
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体解析失败"})
				return
			}
			params := wire.TaskMsg{
				Kind: req.Kind, Source: req.Source, Device: req.Device, Tag: req.Tag,
				Mode: req.Mode, Dest: req.Dest, SnapshotID: req.Snapshot,
				ImageID: req.Image, ZeroFill: req.ZeroFill, RateLimitKB: req.RateLimitKB,
			}
			t, err := s.tasks.Submit(req.Kind, req.Host, params)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusAccepted, t)
		default:
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 GET/POST"})
		}
	}))
	mux.HandleFunc("/tasks/", auth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 GET"})
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/tasks/")
		t, ok := s.tasks.Get(id)
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "任务不存在"})
			return
		}
		writeJSON(w, http.StatusOK, t)
	}))
	return mux
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
