// 设置接口：控制台登录口令修改、仓库加密口令修改。
//
//	GET  /api/settings      安全状态（仓库是否加密、算法）
//	POST /api/login/passwd  修改控制台登录口令 {old, new}
//	POST /api/repo/passwd   修改仓库加密口令 {old, new}（仅加密仓库）
package webserver

import (
	"crypto/subtle"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"sysos_backup/storage"
)

// minUserPassphrase 是用户自定义口令的最短长度（与 storage.MinPassphraseLen 对齐）。
const minUserPassphrase = storage.MinPassphraseLen

// handleGetSettings 返回安全状态（供「设置」页渲染）。
func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"repo_encrypted": s.repo.Encrypted(),
		"repo_cipher":    s.repo.CryptoScheme(),
		"repo_root":      s.repo.Root(),
	})
}

// handleChangeLoginPassword 修改控制台登录口令：校验旧口令，
// 新口令写回口令文件（0600）并即时生效（已登录会话不受影响）。
func (s *Server) handleChangeLoginPassword(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Old string `json:"old"`
		New string `json:"new"`
	}
	if err := readJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请求体解析失败"})
		return
	}
	s.pwMu.Lock()
	current := s.password
	s.pwMu.Unlock()
	if subtle.ConstantTimeCompare([]byte(req.Old), []byte(current)) != 1 {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "旧口令错误"})
		return
	}
	if utf8.RuneCountInString(strings.TrimSpace(req.New)) < minUserPassphrase {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "新口令至少 8 个字符"})
		return
	}
	newPass := strings.TrimSpace(req.New)
	if err := writeSecretFile(s.passFile, newPass); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	s.pwMu.Lock()
	s.password = newPass
	s.pwMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleChangeRepoPassword 修改仓库加密口令：旧口令校验 + 重新包裹
// 仓库密钥（数据不动）。仓库密钥不变，运行中的会话与任务不受影响。
func (s *Server) handleChangeRepoPassword(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Old string `json:"old"`
		New string `json:"new"`
	}
	if err := readJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请求体解析失败"})
		return
	}
	if !s.repo.Encrypted() {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "仓库未启用静态加密，没有可修改的口令"})
		return
	}
	oldPass := strings.TrimSpace(req.Old)
	ok, err := s.repo.VerifyPassphrase(oldPass)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "旧口令错误"})
		return
	}
	newPass := strings.TrimSpace(req.New)
	if utf8.RuneCountInString(newPass) < minUserPassphrase {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "新口令至少 8 个字符"})
		return
	}
	if err := s.repo.ChangePassphrase(newPass); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// writeSecretFile 以 0600 原子写入口令文件（临时文件 + rename）。
func writeSecretFile(path, content string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.WriteString(content + "\n"); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}
