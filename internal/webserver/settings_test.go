package webserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sysos_backup/storage"
)

// TestWebLoginPasswordChange 验证控制台登录口令修改闭环：
// 旧口令校验、新口令生效、口令文件写回。
func TestWebLoginPasswordChange(t *testing.T) {
	srv, ts, _ := newNotifyTestServer(t)
	token := login(t, ts)

	// 旧口令错误 → 401
	res := post(t, ts, "/api/login/passwd", `{"old":"wrong","new":"brand-new-pass-1"}`, token)
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("旧口令错误应 401，实际 %d", res.StatusCode)
	}
	// 新口令过短 → 400
	res = post(t, ts, "/api/login/passwd", `{"old":"test-pass-2026","new":"short"}`, token)
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("过短新口令应 400，实际 %d", res.StatusCode)
	}
	// 正常修改 → 200；文件写回
	res = post(t, ts, "/api/login/passwd", `{"old":"test-pass-2026","new":"brand-new-pass-1"}`, token)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("修改应 200，实际 %d", res.StatusCode)
	}
	b, err := os.ReadFile(srv.passFile)
	if err != nil || strings.TrimSpace(string(b)) != "brand-new-pass-1" {
		t.Fatalf("口令文件未写回: %q %v", b, err)
	}
	// 新口令可登录、旧口令不行
	res = post(t, ts, "/api/login", `{"password":"brand-new-pass-1"}`, "")
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("新口令登录应 200，实际 %d", res.StatusCode)
	}
	res = post(t, ts, "/api/login", `{"password":"test-pass-2026"}`, "")
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("旧口令登录应 401，实际 %d", res.StatusCode)
	}
}

// TestWebEncryptedRepoServer 验证加密仓库的控制台闭环：
// 无凭据启动失败（带指引）、口令凭据启动、设置接口、改仓库口令 API。
func TestWebEncryptedRepoServer(t *testing.T) {
	dir := t.TempDir()
	repoDir := filepath.Join(dir, "repo")
	if _, err := storage.InitEncrypted(repoDir, "initial-repo-pass"); err != nil {
		t.Fatal(err)
	}
	passFile := filepath.Join(dir, "pass")
	if err := os.WriteFile(passFile, []byte("test-pass-2026\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	repoPass := filepath.Join(dir, "repo-pass")
	if err := os.WriteFile(repoPass, []byte("initial-repo-pass\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 无凭据 → 启动失败且提示指引
	if _, err := New(Config{RepoDir: repoDir, PasswordFile: passFile}); err == nil ||
		!strings.Contains(err.Error(), "静态加密") {
		t.Fatalf("无凭据启动应失败并指引: %v", err)
	}

	srv, err := New(Config{RepoDir: repoDir, PasswordFile: passFile, RepoPassFile: repoPass})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	token := login(t, ts)

	// 设置接口：加密状态与算法
	res, body := get(t, ts, "/api/settings", token)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("settings 应 200: %d", res.StatusCode)
	}
	if body["repo_encrypted"] != true || body["repo_cipher"] != "aes-256-gcm" {
		t.Fatalf("settings 内容不对: %+v", body)
	}

	// 旧口令错误 → 401
	res = post(t, ts, "/api/repo/passwd", `{"old":"nope-nope-nope","new":"new-repo-pass-1"}`, token)
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("旧口令错误应 401，实际 %d", res.StatusCode)
	}
	// 正常修改 → 200；新口令可重开仓库、旧口令不行
	res = post(t, ts, "/api/repo/passwd", `{"old":"initial-repo-pass","new":"new-repo-pass-1"}`, token)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("改仓库口令应 200，实际 %d", res.StatusCode)
	}
	newCred, _ := storage.NewCredentialPassphrase("new-repo-pass-1")
	if _, err := storage.OpenWithCredential(repoDir, newCred); err != nil {
		t.Fatalf("新口令应可打开仓库: %v", err)
	}
	oldCred, _ := storage.NewCredentialPassphrase("initial-repo-pass")
	if _, err := storage.OpenWithCredential(repoDir, oldCred); err == nil {
		t.Fatal("旧口令应立即失效")
	}

	// 明文仓库：改口令接口报"未启用"
	_, tsPlain := newTestServer(t)
	token = login(t, tsPlain)
	res = post(t, tsPlain, "/api/repo/passwd", `{"old":"x","new":"yyyyyyyy"}`, token)
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("明文仓库改口令应 400，实际 %d", res.StatusCode)
	}
}

// TestWebSettingsCipherDisplay 验证 /api/info 报告加密算法。
func TestWebSettingsCipherDisplay(t *testing.T) {
	dir := t.TempDir()
	repoDir := filepath.Join(dir, "repo")
	if _, err := storage.InitEncryptedWithScheme(repoDir, "cipher-display-pass", storage.SchemeChacha20); err != nil {
		t.Fatal(err)
	}
	passFile := filepath.Join(dir, "pass")
	os.WriteFile(passFile, []byte("test-pass-2026\n"), 0o600)
	repoPass := filepath.Join(dir, "repo-pass")
	os.WriteFile(repoPass, []byte("cipher-display-pass\n"), 0o600)
	srv, err := New(Config{RepoDir: repoDir, PasswordFile: passFile, RepoPassFile: repoPass})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	token := login(t, ts)
	res, body := get(t, ts, "/api/info", token)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("info 应 200: %d", res.StatusCode)
	}
	if body["encrypted"] != true || body["cipher"] != storage.SchemeChacha20 {
		b2, _ := json.Marshal(body)
		t.Fatalf("info 加密信息不对: %s", b2)
	}
}
