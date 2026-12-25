// 授权许可：Ed25519 验签 + 到期检查 + 功能封锁 + 控制台激活。
//
// 产品语义（社区版与商业版均需许可）：
//   - 许可文件 <仓库目录>/license.json，由官方签发工具生成（生成工具与
//     私钥和代码分离，不随仓库分发；仓库只嵌公钥验签）。
//   - 无有效许可：登录与只读视图可用，一切功能接口被封锁（403
//     license_required），前端呈现激活门。
//   - 许可到期/被篡改/格式不符：同样封锁，并给出原因。
//
// v1 许可不绑定机器（诚实边界，见 docs/license.md）；签发渠道与到期
// 策略由官方掌握（README：微信 wang_chang_c）。
package webserver

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// licensePublicKeyHex 是官方签发公钥（32 字节 Ed25519）。
// 声明为 var 以便测试注入测试密钥——生产路径不修改它。
var licensePublicKeyHex = "460a5fd838fd4a9ed7c8f519fe097a83bcd47189eb683df24cbf8c2067602c04"

const (
	// licenseFileFormat 是许可格式版本。
	licenseFileFormat = 1
	// licenseExpiryWarnDays 是"即将到期"横幅的天数阈值。
	licenseExpiryWarnDays = 30
	// licenseCacheTTL 是许可状态缓存时长（激活/换文件后即时失效）。
	licenseCacheTTL = 15 * time.Second
)

// licensePayload 是被签名的许可内容（字段序即规范序列化序，与签发工具一致）。
type licensePayload struct {
	Format    int    `json:"format"`
	Edition   string `json:"edition"`  // community | commercial
	Customer  string `json:"customer"` // 授权对象
	IssuedAt  int64  `json:"issued_at"`
	ExpiresAt int64  `json:"expires_at"` // Unix 秒；0 = 永久
}

// licenseFile 是落盘的许可文件（payload + 签名）。
type licenseFile struct {
	licensePayload
	Signature string `json:"signature"` // base64 Ed25519
}

// licenseCache 是许可状态的内存缓存。
type licenseCache struct {
	mu        sync.RWMutex
	checkedAt time.Time
	loaded    bool
	ok        bool
	lic       *licensePayload
	reason    string
}

func (s *Server) licensePath() string { return filepath.Join(s.cfg.RepoDir, "license.json") }

// licenseVerify 校验许可内容：格式、版本、版本别、到期、签名。
func licenseVerify(content []byte) (*licensePayload, error) {
	var lf licenseFile
	if err := json.Unmarshal(content, &lf); err != nil {
		return nil, errors.New("许可文件格式错误（非合法 JSON）")
	}
	if lf.Format != licenseFileFormat {
		return nil, fmt.Errorf("许可格式版本 %d 不受支持", lf.Format)
	}
	if lf.Edition != "community" && lf.Edition != "commercial" {
		return nil, fmt.Errorf("许可版本非法: %q（community/commercial）", lf.Edition)
	}
	if lf.Customer == "" {
		return nil, errors.New("许可缺少授权对象")
	}
	if lf.ExpiresAt < 0 {
		return nil, errors.New("许可到期时间非法")
	}
	if lf.ExpiresAt > 0 && lf.ExpiresAt <= time.Now().Unix() {
		return nil, fmt.Errorf("许可已于 %s 到期", time.Unix(lf.ExpiresAt, 0).Format("2006-01-02"))
	}
	pub, err := hex.DecodeString(licensePublicKeyHex)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return nil, errors.New("内置公钥异常，请联系官方")
	}
	sig, err := base64.StdEncoding.DecodeString(lf.Signature)
	if err != nil {
		return nil, errors.New("许可签名编码错误")
	}
	canonical, err := json.Marshal(lf.licensePayload)
	if err != nil {
		return nil, err
	}
	if !ed25519.Verify(ed25519.PublicKey(pub), canonical, sig) {
		return nil, errors.New("许可签名验证失败（非官方签发）")
	}
	p := lf.licensePayload
	return &p, nil
}

// licenseStatus 返回当前许可状态（缓存 TTL 内不重复读盘验签）。
func (s *Server) licenseStatus() (ok bool, lic *licensePayload, reason string) {
	s.licenseCache.mu.RLock()
	fresh := s.licenseCache.loaded && time.Since(s.licenseCache.checkedAt) < licenseCacheTTL
	ok, lic, reason = s.licenseCache.ok, s.licenseCache.lic, s.licenseCache.reason
	s.licenseCache.mu.RUnlock()
	if fresh {
		return ok, lic, reason
	}
	ok, lic, reason = s.reloadLicense()
	s.licenseCache.mu.Lock()
	s.licenseCache.checkedAt = time.Now()
	s.licenseCache.loaded = true
	s.licenseCache.ok, s.licenseCache.lic, s.licenseCache.reason = ok, lic, reason
	s.licenseCache.mu.Unlock()
	return ok, lic, reason
}

// reloadLicense 读盘并验签许可文件。
func (s *Server) reloadLicense() (bool, *licensePayload, string) {
	b, err := os.ReadFile(s.licensePath())
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil, "未安装许可"
		}
		return false, nil, "许可文件读取失败: " + err.Error()
	}
	lic, err := licenseVerify(b)
	if err != nil {
		return false, nil, err.Error()
	}
	return true, lic, ""
}

// licenseDaysLeft 返回剩余天数（永久许可返回 -1；已过期返回负数）。
func licenseDaysLeft(lic *licensePayload) int {
	if lic == nil || lic.ExpiresAt <= 0 {
		return -1
	}
	return int((lic.ExpiresAt - time.Now().Unix()) / 86400)
}

// licensed 是功能封锁中间件：无有效许可时功能接口一律 403。
func (s *Server) licensed(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ok, _, reason := s.licenseStatus()
		if !ok {
			writeJSON(w, http.StatusForbidden, map[string]any{
				"error":            fmt.Sprintf("许可不可用（%s）：功能已锁定，请在控制台激活许可", reason),
				"license_required": true,
			})
			return
		}
		next(w, r)
	}
}

// handleGetLicense 返回许可状态（登录后可读；激活门也依赖它）。
func (s *Server) handleGetLicense(w http.ResponseWriter, r *http.Request) {
	ok, lic, reason := s.licenseStatus()
	out := map[string]any{"licensed": ok, "reason": reason}
	if ok {
		out["edition"] = lic.Edition
		out["customer"] = lic.Customer
		out["issued_at"] = lic.IssuedAt
		out["expires_at"] = lic.ExpiresAt
		out["days_left"] = licenseDaysLeft(lic)
		out["permanent"] = lic.ExpiresAt <= 0
	}
	writeJSON(w, http.StatusOK, out)
}

// handleActivateLicense 激活许可：{"content": "<license.json 全文>"}。
// 验签通过后写入 <仓库目录>/license.json（0600）并即时生效。
func (s *Server) handleActivateLicense(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 POST"})
		return
	}
	var req struct {
		Content string `json:"content"`
	}
	if err := readJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请求体解析失败"})
		return
	}
	lic, err := licenseVerify([]byte(req.Content))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "许可无效: " + err.Error()})
		return
	}
	if err := os.WriteFile(s.licensePath(), []byte(strings.TrimSpace(req.Content)+"\n"), 0o600); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	// 即时失效缓存，下次读取即新状态。
	s.licenseCache.mu.Lock()
	s.licenseCache.loaded = false
	s.licenseCache.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "edition": lic.Edition, "customer": lic.Customer,
		"days_left": licenseDaysLeft(lic),
	})
}
