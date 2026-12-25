// 管理员账户：用户名 + 口令（scrypt 哈希）存于 admin-account.json（0600）。
//
// 从旧版 web-password 明文口令文件自动迁移：账户名 admin、口令沿用原值
// （原文件保留不动，由运维自行清理）。全新部署时生成随机口令并打印一次
// （与旧行为一致）。口令不落明文——文件泄露不等于口令泄露。
package webserver

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/crypto/scrypt"
)

// adminAccount 是管理员账户的持久化形态（哈希，不含明文口令）。
type adminAccount struct {
	Username  string `json:"username"`
	Salt      string `json:"salt"`       // hex（16 字节随机）
	Hash      string `json:"hash"`       // scrypt(password, salt) hex
	UpdatedAt int64  `json:"updated_at"` // UnixNano
}

// accountFile 是账户文件的落盘形态（独立文件，避免嵌入 Server 结构序列化）。
func accountPath(repoDir string) string { return filepath.Join(repoDir, "admin-account.json") }

// accountHash 用 scrypt 派生口令哈希（与仓库 KDF 同参数级别）。
func accountHash(password string, salt []byte) (string, error) {
	key, err := scrypt.Key([]byte(password), salt, 32768, 8, 1, 32)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(key), nil
}

// loadOrCreateAccount 读取管理员账户；不存在时迁移 web-password 或生成随机口令。
// 返回账户与账户文件路径。
func loadOrCreateAccount(cfg Config) (*adminAccount, string, error) {
	path := accountPath(cfg.RepoDir)
	if b, err := os.ReadFile(path); err == nil {
		var acc adminAccount
		if json.Unmarshal(b, &acc) == nil && acc.Username != "" && acc.Hash != "" && acc.Salt != "" {
			return &acc, path, nil
		}
		log.Printf("admin-account.json 解析失败，将重新创建管理员账户")
	} else if !os.IsNotExist(err) {
		return nil, path, err
	}

	// 迁移来源：旧版 web-password 明文口令。
	passPath := cfg.PasswordFile
	if passPath == "" {
		passPath = filepath.Join(cfg.RepoDir, "web-password")
	}
	password := ""
	generated := false
	if b, err := os.ReadFile(passPath); err == nil {
		password = strings.TrimSpace(string(b))
	}
	if password == "" {
		b := make([]byte, 16)
		if _, err := rand.Read(b); err != nil {
			return nil, path, err
		}
		password = hex.EncodeToString(b)
		generated = true
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, path, err
	}
	hash, err := accountHash(password, salt)
	if err != nil {
		return nil, path, err
	}
	acc := &adminAccount{Username: "admin", Salt: hex.EncodeToString(salt), Hash: hash, UpdatedAt: time.Now().UnixNano()}
	b, err := json.MarshalIndent(acc, "", "  ")
	if err != nil {
		return nil, path, err
	}
	if err := writeSecretFile(path, string(b)); err != nil {
		return nil, path, err
	}
	if generated {
		log.Printf("已创建管理员账户 %s，初始口令: %s（存于 %s，登录后请在「设置」页修改）", acc.Username, password, path)
	} else {
		log.Printf("已从 web-password 迁移管理员账户 %s（口令不变；旧文件保留，可自行清理）", acc.Username)
	}
	return acc, path, nil
}

// checkLogin 校验用户名与口令（常数时间比较）。
func (s *Server) checkLogin(username, password string) bool {
	s.acctMu.RLock()
	acc := *s.account
	s.acctMu.RUnlock()
	if username != acc.Username || acc.Username == "" {
		return false
	}
	salt, err := hex.DecodeString(acc.Salt)
	if err != nil {
		return false
	}
	hash, err := accountHash(password, salt)
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(hash), []byte(acc.Hash)) == 1
}

// updateAccount 校验旧口令后更新账户（用户名可选），原子写回文件。
func (s *Server) updateAccount(newUsername, oldPassword, newPassword string) error {
	s.acctMu.Lock()
	defer s.acctMu.Unlock()
	salt, err := hex.DecodeString(s.account.Salt)
	if err != nil {
		return fmt.Errorf("账户 salt 异常")
	}
	oldHash, err := accountHash(oldPassword, salt)
	if err != nil {
		return err
	}
	if subtle.ConstantTimeCompare([]byte(oldHash), []byte(s.account.Hash)) != 1 {
		return errBadCredentials
	}
	if newUsername != "" {
		if len([]rune(newUsername)) < 1 || len([]rune(newUsername)) > 64 || strings.ContainsAny(newUsername, " \t\r\n") {
			return fmt.Errorf("用户名须为 1-64 个字符且不含空白")
		}
		s.account.Username = newUsername
	}
	if newPassword != "" {
		if len([]rune(newPassword)) < 8 {
			return fmt.Errorf("新口令至少 8 个字符")
		}
		newSalt := make([]byte, 16)
		if _, err := rand.Read(newSalt); err != nil {
			return err
		}
		hash, err := accountHash(newPassword, newSalt)
		if err != nil {
			return err
		}
		s.account.Salt = hex.EncodeToString(newSalt)
		s.account.Hash = hash
	}
	s.account.UpdatedAt = time.Now().UnixNano()
	b, err := json.MarshalIndent(s.account, "", "  ")
	if err != nil {
		return err
	}
	if err := writeSecretFile(s.acctFile, string(b)); err != nil {
		return err
	}
	return nil
}

// errBadCredentials 旧口令错误。
var errBadCredentials = fmt.Errorf("旧口令错误")

// adminUsername 返回当前用户名（展示用）。
func (s *Server) adminUsername() string {
	s.acctMu.RLock()
	defer s.acctMu.RUnlock()
	return s.account.Username
}
