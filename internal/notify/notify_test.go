package notify

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestWebhookSend 验证 webhook 渠道：事件以 JSON POST，非 2xx 判失败。
func TestWebhookSend(t *testing.T) {
	var got Event
	var gotCT string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCT = r.Header.Get("Content-Type")
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("解码失败: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	n := New(Config{Enabled: true, Webhook: &Webhook{URL: srv.URL}})
	err := n.Send(Event{Level: "error", Kind: "backup", Target: "/data", Message: "磁盘已满"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Level != "error" || got.Kind != "backup" || got.Message != "磁盘已满" {
		t.Fatalf("事件内容不对: %+v", got)
	}
	if got.Time.IsZero() {
		t.Fatal("时间戳应自动补齐")
	}
	if gotCT != "application/json" {
		t.Fatalf("Content-Type 不对: %s", gotCT)
	}

	// 500 响应 → 报错
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer bad.Close()
	n2 := New(Config{Enabled: true, Webhook: &Webhook{URL: bad.URL}})
	if err := n2.Send(Event{Level: "info", Kind: "test"}); err == nil {
		t.Fatal("非 2xx 应判失败")
	}
}

// TestEmailViaFakeSMTP 用最小 SMTP 服务器验证邮件链路：
// MAIL FROM / RCPT TO / DATA 内容与主题头。
func TestEmailViaFakeSMTP(t *testing.T) {
	addr, mails := fakeSMTP(t)
	host, port := splitHostPort(t, addr)

	n := New(Config{Enabled: true, Email: &Email{
		SMTPHost: host, SMTPPort: port, TLSMode: "none",
		From: "backup@test.local", To: []string{"ops1@test.local", "ops2@test.local"},
	}})
	err := n.Send(Event{
		Time: time.Now(), Level: "error", Kind: "backup", Target: "/data\nX-Injected: yes",
		Message: "任务失败",
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-mails:
		if m.from != "backup@test.local" {
			t.Fatalf("MAIL FROM 不对: %s", m.from)
		}
		if len(m.to) != 2 || m.to[0] != "ops1@test.local" || m.to[1] != "ops2@test.local" {
			t.Fatalf("RCPT TO 不对: %v", m.to)
		}
		if !strings.Contains(m.data, "Subject: [sysos_backup] 告警：backup /data X-Injected: yes") {
			t.Fatalf("主题不对（换行应被替换为空格）:\n%s", head(m.data, 400))
		}
		if !strings.Contains(m.data, "任务失败") {
			t.Fatal("正文应包含事件消息")
		}
	default:
		t.Fatal("未收到邮件")
	}
}

// TestValidate 验证配置校验的边界。
func TestValidate(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
		ok   bool
	}{
		{"未启用", Config{}, false},
		{"启用但无渠道", Config{Enabled: true}, false},
		{"webhook 非 http", Config{Enabled: true, Webhook: &Webhook{URL: "ftp://x"}}, false},
		{"邮件缺收件人", Config{Enabled: true, Email: &Email{SMTPHost: "h", From: "a@b.c"}}, false},
		{"收件人非法", Config{Enabled: true, Email: &Email{SMTPHost: "h", From: "a@b.c", To: []string{"not-an-address"}}}, false},
		{"webhook 合法", Config{Enabled: true, Webhook: &Webhook{URL: "https://x.example/hook"}}, true},
		{"邮件合法", Config{Enabled: true, Email: &Email{SMTPHost: "h", From: "a@b.c", To: []string{"d@e.f"}}}, true},
	}
	for _, tc := range cases {
		err := tc.cfg.Validate()
		if (err == nil) != tc.ok {
			t.Errorf("%s: ok=%v err=%v", tc.name, tc.ok, err)
		}
	}
}

// TestSendDisabled 未启用时 Send 直接报错，不触网。
func TestSendDisabled(t *testing.T) {
	n := New(Config{})
	if err := n.Send(Event{Level: "info", Kind: "test"}); err == nil {
		t.Fatal("未启用应报错")
	}
}

// ---- 假 SMTP 服务器 ----

type fakeMail struct {
	from string
	to   []string
	data string
}

func fakeSMTP(t *testing.T) (string, chan fakeMail) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	ch := make(chan fakeMail, 4)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		rw := bufio.NewReadWriter(bufio.NewReader(conn), bufio.NewWriter(conn))
		// resp 写响应并立即刷出：bufio 缓冲滞留会让客户端永远等不到回包。
		resp := func(s string) { fmt.Fprint(rw, s); rw.Flush() }
		resp("220 fake SMTP ready\r\n")
		var m fakeMail
		inData := false
		var data bytes.Buffer
		for {
			line, err := rw.ReadString('\n')
			if err != nil {
				return
			}
			trimmed := strings.TrimRight(line, "\r\n")
			if inData {
				if trimmed == "." {
					inData = false
					m.data = data.String()
					ch <- m
					resp("250 OK\r\n")
					continue
				}
				data.WriteString(line)
				continue
			}
			upper := strings.ToUpper(trimmed)
			switch {
			case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
				resp("250-fake\r\n250 OK\r\n")
			case strings.HasPrefix(upper, "MAIL FROM:"):
				m.from = extractAddr(trimmed)
				resp("250 OK\r\n")
			case strings.HasPrefix(upper, "RCPT TO:"):
				m.to = append(m.to, extractAddr(trimmed))
				resp("250 OK\r\n")
			case upper == "DATA":
				inData = true
				data.Reset()
				resp("354 End data with <CR><LF>.<CR><LF>\r\n")
			case upper == "QUIT":
				resp("221 Bye\r\n")
				return
			default:
				resp("250 OK\r\n")
			}
		}
	}()
	return ln.Addr().String(), ch
}

func extractAddr(cmd string) string {
	i := strings.Index(cmd, ":")
	if i < 0 {
		return cmd
	}
	addr := strings.TrimSpace(cmd[i+1:])
	addr = strings.TrimPrefix(addr, "<>")
	return strings.Trim(addr, "<>")
}

func splitHostPort(t *testing.T, addr string) (string, int) {
	t.Helper()
	h, p, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	var port int
	fmt.Sscanf(p, "%d", &port)
	return h, port
}

func head(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
