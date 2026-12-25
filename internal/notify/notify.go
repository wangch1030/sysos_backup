// Package notify 实现备份控制台的通知分发：webhook 与邮件（SMTP）。
//
// 零外部依赖：net/http 与 net/smtp 都是标准库。配置持久化在控制台
// 仓库目录 notify.json（0600，含邮件口令）。事件源：任务失败告警、
// （可选）任务成功、手动测试。
package notify

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"strings"
	"sync"
	"time"
)

// Config 是通知配置。
type Config struct {
	// Enabled 总开关。
	Enabled bool `json:"enabled"`
	// NotifyOnSuccess 为 true 时任务成功也发通知（缺省只发失败）。
	NotifyOnSuccess bool `json:"notify_on_success,omitempty"`
	// DiskAlertPercent 是仓库磁盘水位告警阈值（使用百分比，0=关闭）。
	// 越过阈值时产生 capacity 告警并经渠道外发；带迟滞防抖。
	DiskAlertPercent int `json:"disk_alert_percent,omitempty"`
	// AnomalyEnabled 启用备份异常检测（勒索特征：变化率/体量突增告警）。
	AnomalyEnabled bool `json:"anomaly_enabled,omitempty"`
	// AnomalyChangeRatio 是变化率告警阈值（0-1；缺省 0.5）。
	AnomalyChangeRatio float64 `json:"anomaly_change_ratio,omitempty"`
	// AnomalyVolumeMult 是体量突增倍数（相对历史均值；缺省 5）。
	AnomalyVolumeMult float64 `json:"anomaly_volume_mult,omitempty"`
	// Webhook 与 Email 至少配置一个才有意义；都为 nil 时 Send 报错。
	Webhook *Webhook `json:"webhook,omitempty"`
	Email   *Email   `json:"email,omitempty"`
}

// Webhook 是一个 HTTP 回调渠道：事件以 JSON POST 到 URL。
type Webhook struct {
	URL string `json:"url"`
}

// Email 是邮件渠道（SMTP）。
type Email struct {
	SMTPHost string   `json:"smtp_host"`
	SMTPPort int      `json:"smtp_port"` // 25/465/587；0 按 TLSMode 推断
	Username string   `json:"username,omitempty"`
	Password string   `json:"password,omitempty"`
	From     string   `json:"from"`
	To       []string `json:"to"`
	// TLSMode："starttls"（25/587 常见）或 "implicit"（465 常见）；空按端口推断。
	TLSMode string `json:"tls_mode,omitempty"`
}

// Event 是一条通知事件。
type Event struct {
	Time    time.Time `json:"time"`
	Level   string    `json:"level"` // error / info
	Kind    string    `json:"kind"`  // 任务类型；测试为 "test"
	Target  string    `json:"target"`
	Message string    `json:"message"`
}

// sendTimeout 是单渠道发送超时。
const sendTimeout = 15 * time.Second

// Notifier 持有配置并分发事件。并发安全。
type Notifier struct {
	mu  sync.RWMutex
	cfg Config
}

// New 构造通知器。
func New(cfg Config) *Notifier { return &Notifier{cfg: cfg} }

// Config 返回配置副本。渠道字段是指针，必须深拷贝——
// 否则调用方修改副本（如给口令打码）会改写运行中的配置。
func (n *Notifier) Config() Config {
	n.mu.RLock()
	defer n.mu.RUnlock()
	out := n.cfg
	if n.cfg.Webhook != nil {
		w := *n.cfg.Webhook
		out.Webhook = &w
	}
	if n.cfg.Email != nil {
		e := *n.cfg.Email
		if n.cfg.Email.To != nil {
			e.To = append([]string(nil), n.cfg.Email.To...)
		}
		out.Email = &e
	}
	return out
}

// SetConfig 更新配置。
func (n *Notifier) SetConfig(c Config) {
	n.mu.Lock()
	n.cfg = c
	n.mu.Unlock()
}

// validate 检查配置可用性；返回问题描述。
func (c *Config) validate() error {
	if !c.Enabled {
		return errors.New("通知未启用")
	}
	if c.Webhook == nil && c.Email == nil {
		return errors.New("至少配置一个通知渠道（webhook 或邮件）")
	}
	if w := c.Webhook; w != nil {
		if !strings.HasPrefix(w.URL, "http://") && !strings.HasPrefix(w.URL, "https://") {
			return errors.New("webhook URL 必须以 http:// 或 https:// 开头")
		}
	}
	if e := c.Email; e != nil {
		if e.SMTPHost == "" {
			return errors.New("邮件渠道缺少 SMTP 服务器")
		}
		if _, err := mail.ParseAddress(e.From); err != nil {
			return fmt.Errorf("发件人地址非法: %w", err)
		}
		if len(e.To) == 0 {
			return errors.New("邮件渠道缺少收件人")
		}
		for _, addr := range e.To {
			if _, err := mail.ParseAddress(addr); err != nil {
				return fmt.Errorf("收件人地址非法 %q: %w", addr, err)
			}
		}
	}
	return nil
}

// Validate 导出配置校验（控制台保存前调用）。
func (c *Config) Validate() error { return c.validate() }

// Send 向所有已启用渠道分发事件；全部成功返回 nil，
// 否则返回合并错误（errors.Join）。
func (n *Notifier) Send(ev Event) error {
	cfg := n.Config()
	if err := cfg.validate(); err != nil {
		return err
	}
	if ev.Time.IsZero() {
		ev.Time = time.Now()
	}
	var errs []error
	if cfg.Webhook != nil {
		if err := sendWebhook(cfg.Webhook, ev); err != nil {
			errs = append(errs, fmt.Errorf("webhook: %w", err))
		}
	}
	if cfg.Email != nil {
		if err := sendEmail(cfg.Email, ev); err != nil {
			errs = append(errs, fmt.Errorf("邮件: %w", err))
		}
	}
	return errors.Join(errs...)
}

// sendWebhook POST 事件 JSON。
func sendWebhook(w *Webhook, ev Event) error {
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: sendTimeout}
	req, err := http.NewRequest(http.MethodPost, w.URL, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "sysos_backup-notify/1.0")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("回调返回 %s", resp.Status)
	}
	return nil
}

// tlsModeFor 按显式配置或端口推断 TLS 模式。
func tlsModeFor(e *Email) string {
	switch e.TLSMode {
	case "starttls", "implicit", "none":
		return e.TLSMode
	}
	switch e.SMTPPort {
	case 465:
		return "implicit"
	default:
		return "starttls" // 25/587/其他：先明文再升级（服务器不支持则回退明文）
	}
}

// sendEmail 通过 SMTP 发送事件邮件。
func sendEmail(e *Email, ev Event) error {
	port := e.SMTPPort
	if port == 0 {
		port = 25
	}
	addr := net.JoinHostPort(e.SMTPHost, fmt.Sprint(port))
	var (
		c   *smtp.Client
		err error
	)
	if tlsModeFor(e) == "implicit" {
		conn, derr := tls.DialWithDialer(&net.Dialer{Timeout: sendTimeout}, "tcp", addr, &tls.Config{
			ServerName: e.SMTPHost, MinVersion: tls.VersionTLS12,
		})
		if derr != nil {
			return fmt.Errorf("连接 %s 失败: %w", addr, derr)
		}
		c, err = smtp.NewClient(conn, e.SMTPHost)
	} else {
		c, err = smtp.Dial(addr)
		if err == nil {
			// STARTTLS 升级失败不致命：许多内网 SMTP 是纯明文
			if ok, _ := c.Extension("STARTTLS"); ok {
				_ = c.StartTLS(&tls.Config{ServerName: e.SMTPHost, MinVersion: tls.VersionTLS12})
			}
		}
	}
	if err != nil {
		return fmt.Errorf("连接 %s 失败: %w", addr, err)
	}
	defer c.Close()
	if e.Username != "" || e.Password != "" {
		auth := smtp.PlainAuth("", e.Username, e.Password, e.SMTPHost)
		if err := c.Auth(auth); err != nil {
			return fmt.Errorf("SMTP 认证失败: %w", err)
		}
	}
	if err := c.Mail(e.From); err != nil {
		return fmt.Errorf("MAIL FROM 失败: %w", err)
	}
	for _, to := range e.To {
		if err := c.Rcpt(to); err != nil {
			return fmt.Errorf("RCPT TO %s 失败: %w", to, err)
		}
	}
	w, err := c.Data()
	if err != nil {
		return fmt.Errorf("DATA 失败: %w", err)
	}
	msg, err := buildMessage(e, ev)
	if err != nil {
		return err
	}
	if _, err := w.Write(msg); err != nil {
		return fmt.Errorf("写入邮件失败: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("发送邮件失败: %w", err)
	}
	return c.Quit()
}

// buildMessage 构造 RFC 5322 邮件（文本正文，UTF-8）。
func buildMessage(e *Email, ev Event) ([]byte, error) {
	subject := fmt.Sprintf("[sysos_backup] %s：%s %s", levelLabel(ev.Level), ev.Kind, ev.Target)
	subject = sanitizeHeader(subject)
	var buf bytes.Buffer
	buf.WriteString(fmt.Sprintf("From: %s\r\n", e.From))
	buf.WriteString(fmt.Sprintf("To: %s\r\n", strings.Join(e.To, ", ")))
	buf.WriteString(fmt.Sprintf("Subject: %s\r\n", subject))
	buf.WriteString(fmt.Sprintf("Date: %s\r\n", ev.Time.Format(time.RFC1123Z)))
	buf.WriteString("MIME-Version: 1.0\r\n")
	buf.WriteString("Content-Type: text/plain; charset=UTF-8\r\n")
	buf.WriteString("Content-Transfer-Encoding: 8bit\r\n\r\n")
	// 正文与主题按 UTF-8 明文（8bit）发送：现代邮件系统通行支持，
	// 可读性最好；主题中的换行等控制字符已在 sanitizeHeader 处理。
	fmt.Fprintf(&buf, "时间: %s\r\n级别: %s\r\n类型: %s\r\n目标: %s\r\n\r\n%s\r\n",
		ev.Time.Format("2006-01-02 15:04:05"), ev.Level, ev.Kind, sanitizeHeader(ev.Target), sanitizeHeader(ev.Message))
	return buf.Bytes(), nil
}

func levelLabel(level string) string {
	if level == "error" {
		return "告警"
	}
	return "通知"
}

// sanitizeHeader 去除换行等控制字符，防止邮件头注入。
func sanitizeHeader(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r == '\r' || r == '\n' || r < 0x20 {
			b.WriteRune(' ')
			continue
		}
		b.WriteRune(r)
	}
	if b.Len() > 200 {
		return b.String()[:200]
	}
	return b.String()
}
