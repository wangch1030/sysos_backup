package webserver

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"sysos_backup/storage"
)

// ---- 测试许可基建 ----
//
// 功能接口受许可封锁，所有走功能 API 的测试都需要一份有效许可。
// 测试用统一密钥对（包级共享，避免测试间换钥互相污染）签发测试许可，
// 并把全局公钥换成测试公钥。官方公钥常量不被测试修改以外的路径使用。

var (
	testKeyOnce sync.Once
	testPubHex  string
	testPriv    ed25519.PrivateKey
)

// ensureTestKey 生成统一的测试签发密钥对。
func ensureTestKey() {
	testKeyOnce.Do(func() {
		pub, priv, err := ed25519.GenerateKey(nil)
		if err != nil {
			panic(err)
		}
		testPubHex = hex.EncodeToString(pub)
		testPriv = priv
	})
}

// installTestLicense 把全局公钥换为测试公钥，并向仓库目录写入有效测试许可。
func installTestLicense(t *testing.T, repoDir string) {
	t.Helper()
	ensureTestKey()
	licensePublicKeyHex = testPubHex
	content := signTestLicense(t, "测试环境", "community", 0)
	if err := os.WriteFile(filepath.Join(repoDir, "license.json"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// signTestLicense 用测试私钥签发许可，返回 JSON 文本。
func signTestLicense(t *testing.T, customer, edition string, expiresAt int64) string {
	t.Helper()
	ensureTestKey()
	p := licensePayload{
		Format: licenseFileFormat, Edition: edition, Customer: customer,
		IssuedAt: time.Now().Unix(), ExpiresAt: expiresAt,
	}
	canonical, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	sig := ed25519.Sign(testPriv, canonical)
	lf := struct {
		licensePayload
		Signature string `json:"signature"`
	}{p, base64.StdEncoding.EncodeToString(sig)}
	b, err := json.Marshal(lf)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// ---- 测试 ----

// TestLicenseVerify 验证许可校验全分支：有效/篡改/过期/版本非法/垃圾数据/错误密钥。
func TestLicenseVerify(t *testing.T) {
	ensureTestKey()
	licensePublicKeyHex = testPubHex

	if _, err := licenseVerify([]byte(signTestLicense(t, "客户A", "community", 0))); err != nil {
		t.Fatalf("有效许可应通过: %v", err)
	}
	// 篡改授权对象（未重签）→ 验签失败
	tampered := strings.Replace(signTestLicense(t, "客户A", "community", 0), "客户A", "客户B", 1)
	if _, err := licenseVerify([]byte(tampered)); err == nil {
		t.Fatal("篡改应验签失败")
	}
	// 过期
	if _, err := licenseVerify([]byte(signTestLicense(t, "X", "community", time.Now().Add(-time.Hour).Unix()))); err == nil ||
		!strings.Contains(err.Error(), "到期") {
		t.Fatalf("过期许可应被拒: %v", err)
	}
	// 版本非法
	if _, err := licenseVerify([]byte(signTestLicense(t, "X", "ultimate", 0))); err == nil {
		t.Fatal("非法版本应被拒")
	}
	// 垃圾数据
	if _, err := licenseVerify([]byte("not json")); err == nil {
		t.Fatal("垃圾数据应被拒")
	}
	// 错误密钥签发（内容合法、签名密钥不对）
	_, otherPriv, _ := ed25519.GenerateKey(nil)
	p := licensePayload{Format: licenseFileFormat, Edition: "community", Customer: "X", IssuedAt: time.Now().Unix()}
	canonical, _ := json.Marshal(p)
	lf := struct {
		licensePayload
		Signature string `json:"signature"`
	}{p, base64.StdEncoding.EncodeToString(ed25519.Sign(otherPriv, canonical))}
	b, _ := json.Marshal(lf)
	if _, err := licenseVerify(b); err == nil {
		t.Fatal("错误密钥签发的许可应验签失败")
	}
}

// TestLicenseEnforcement 验证功能封锁闭环：未许可 → 功能 403 license_required、
// 只读放行；激活后功能恢复；非法内容激活被拒；许可落盘。
func TestLicenseEnforcement(t *testing.T) {
	ensureTestKey()
	licensePublicKeyHex = testPubHex
	dir := t.TempDir()
	repoDir := filepath.Join(dir, "repo")
	if _, err := storage.Init(repoDir); err != nil {
		t.Fatal(err)
	}
	passFile := filepath.Join(dir, "pass")
	if err := os.WriteFile(passFile, []byte("test-pass-2026\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv, err := New(Config{RepoDir: repoDir, PasswordFile: passFile}) // 未装许可
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	token := login(t, ts)

	// 未许可：功能接口 403 + license_required 标记
	res := post(t, ts, "/api/backups", `{"source":"`+filepath.ToSlash(dir)+`"}`, token)
	var body map[string]any
	json.NewDecoder(res.Body).Decode(&body)
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden || body["license_required"] != true {
		t.Fatalf("未许可功能接口应 403 license_required: %d %v", res.StatusCode, body)
	}
	// 只读接口不封锁
	if res2, _ := get(t, ts, "/api/overview", token); res2.StatusCode != http.StatusOK {
		t.Fatal("只读接口不应被封锁")
	}
	if _, lb := get(t, ts, "/api/license", token); lb["licensed"] != false {
		t.Fatal("许可状态应为未许可")
	}

	// 激活：粘贴许可内容
	content := signTestLicense(t, "测试客户", "community", 0)
	payload, _ := json.Marshal(map[string]string{"content": content})
	res = post(t, ts, "/api/license", string(payload), token)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("激活应 200，实际 %d", res.StatusCode)
	}
	// 功能接口恢复
	src := t.TempDir()
	res = post(t, ts, "/api/backups", `{"source":"`+filepath.ToSlash(src)+`"}`, token)
	res.Body.Close()
	if res.StatusCode == http.StatusForbidden {
		t.Fatal("激活后功能接口应恢复")
	}
	// 许可落盘
	if _, err := os.Stat(filepath.Join(repoDir, "license.json")); err != nil {
		t.Fatal("许可应落盘")
	}
	// 非法内容激活 → 400
	res = post(t, ts, "/api/license", `{"content":"垃圾数据"}`, token)
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("非法许可激活应 400，实际 %d", res.StatusCode)
	}
}
