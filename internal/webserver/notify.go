// 通知设置 API：
//
//	GET  /api/notify       读取配置（邮件口令打码）
//	POST /api/notify       保存配置（notify.json，0600；口令占位符=保留原值）
//	POST /api/notify/test  按当前配置发送测试通知
package webserver

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"sysos_backup/internal/notify"
)

// notifyMask 是邮件口令的打码占位符：提交该值表示"保留原口令"。
const notifyMask = "******"

func (s *Server) handleGetNotify(w http.ResponseWriter, r *http.Request) {
	cfg := s.notifier.Config()
	out := cfg
	if out.Email != nil && out.Email.Password != "" {
		out.Email.Password = notifyMask
	}
	writeJSON(w, http.StatusOK, map[string]any{"config": out})
}

func (s *Server) handleSetNotify(w http.ResponseWriter, r *http.Request) {
	var cfg notify.Config
	if err := readJSON(r, &cfg); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请求体解析失败"})
		return
	}
	// 口令占位符 = 保留已存口令；清空输入 = 清除口令。
	if cfg.Email != nil && cfg.Email.Password == notifyMask {
		if old := s.notifier.Config(); old.Email != nil {
			cfg.Email.Password = old.Email.Password
		}
	}
	// 空渠道对象视为未配置（避免空 URL/空主机的校验死结）。
	if cfg.Webhook != nil && strings.TrimSpace(cfg.Webhook.URL) == "" {
		cfg.Webhook = nil
	}
	if cfg.Email != nil && strings.TrimSpace(cfg.Email.SMTPHost) == "" &&
		strings.TrimSpace(cfg.Email.From) == "" && len(cfg.Email.To) == 0 {
		cfg.Email = nil
	}
	if err := cfg.Validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	// notify.json 含邮件口令：writeJSONFile 走临时文件（0600）+ rename。
	if err := writeJSONFile(filepath.Join(s.cfg.RepoDir, "notify.json"), b); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	s.notifier.SetConfig(cfg)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleTestNotify 按当前配置逐渠道发送测试事件：
// 任一渠道成功即 200（响应附各渠道结果），全部失败才 502。
func (s *Server) handleTestNotify(w http.ResponseWriter, r *http.Request) {
	cfg := s.notifier.Config()
	if err := cfg.Validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	ev := notify.Event{
		Time: time.Now(), Level: "info", Kind: "test", Target: "控制台测试",
		Message: "这是 sysos_backup 控制台发出的测试消息。收到它说明通知渠道工作正常。",
	}
	results := map[string]string{}
	anyOK := false
	if cfg.Webhook != nil {
		if err := notify.New(notify.Config{Enabled: true, Webhook: cfg.Webhook}).Send(ev); err != nil {
			results["webhook"] = err.Error()
		} else {
			results["webhook"] = "ok"
			anyOK = true
		}
	}
	if cfg.Email != nil {
		if err := notify.New(notify.Config{Enabled: true, Email: cfg.Email}).Send(ev); err != nil {
			results["email"] = err.Error()
		} else {
			results["email"] = "ok"
			anyOK = true
		}
	}
	if !anyOK {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "所有渠道都失败", "results": results})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "results": results})
}
