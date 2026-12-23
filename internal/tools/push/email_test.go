package push

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"strings"
	"testing"
	"time"

	"admin-server-go/internal/config"
	"admin-server-go/internal/httpx"
)

// testConfig 返回一份完整可用的邮件配置；测试各用例按需改字段。
func testConfig() *config.Config {
	return &config.Config{
		MailSMTPHost: "smtp.example.com",
		MailSMTPPort: 465,
		MailUsername: "user@example.com",
		MailPassword: "auth-secret",
		MailFrom:     "user@example.com",
	}
}

// sendRequest 构造与路由层一致的请求：body 已由 httpx.WithBody 写入上下文。
func sendRequest(body map[string]any, ip string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/api/admin/tools/push/email/send", nil)
	r.Header.Set("X-Real-IP", ip)
	return httpx.WithBody(r, body)
}

// validBody 返回一条通过校验的最小请求体。
func validBody() map[string]any {
	return map[string]any{
		"to":      "a@example.com",
		"subject": "主题",
		"body":    "正文",
	}
}

// decodeResult 解析响应体里的 ok/error 字段。
func decodeResult(t *testing.T, rec *httptest.ResponseRecorder) (bool, string) {
	t.Helper()
	var out struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("解析响应失败: %v; body=%s", err, rec.Body.String())
	}
	return out.OK, out.Error
}

// TestSendSuccess 校验成功路径：多地址分隔、主题去空白、正文原样、响应只有 ok=true。
func TestSendSuccess(t *testing.T) {
	var got EmailMessage
	calls := 0
	cfg := testConfig()
	svc := New(Options{
		Cfg: cfg,
		SendMail: func(_ context.Context, msg EmailMessage) error {
			calls++
			got = msg
			return nil
		},
	})
	rec := httptest.NewRecorder()
	svc.SendEmail(rec, sendRequest(map[string]any{
		"to":      " a@example.com , b@example.com ; ",
		"cc":      "c@example.com;",
		"subject": "  测试主题  ",
		"body":    "第一行\n第二行",
	}, "198.51.100.1"))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	ok, _ := decodeResult(t, rec)
	if !ok {
		t.Fatalf("响应 ok 应为 true: %s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), cfg.MailPassword) || strings.Contains(rec.Body.String(), "第一行") {
		t.Fatalf("响应不得回显口令或正文: %s", rec.Body.String())
	}
	if calls != 1 {
		t.Fatalf("投递调用次数 = %d, want 1", calls)
	}
	if strings.Join(got.To, ",") != "a@example.com,b@example.com" {
		t.Fatalf("To = %v", got.To)
	}
	if strings.Join(got.Cc, ",") != "c@example.com" {
		t.Fatalf("Cc = %v", got.Cc)
	}
	if got.Subject != "测试主题" {
		t.Fatalf("Subject = %q, want 去空白后的值", got.Subject)
	}
	if got.Body != "第一行\n第二行" {
		t.Fatalf("Body = %q, want 原样保留", got.Body)
	}
}

// TestSendRecipientLimitAllowsTen 校验 to+cc 合计恰好 10 个地址仍可发送。
func TestSendRecipientLimitAllowsTen(t *testing.T) {
	var got EmailMessage
	svc := New(Options{
		Cfg: testConfig(),
		SendMail: func(_ context.Context, msg EmailMessage) error {
			got = msg
			return nil
		},
	})
	body := validBody()
	body["to"] = "a1@example.com,a2@example.com,a3@example.com,a4@example.com,a5@example.com"
	body["cc"] = "c1@example.com;c2@example.com;c3@example.com;c4@example.com;c5@example.com"
	rec := httptest.NewRecorder()
	svc.SendEmail(rec, sendRequest(body, "198.51.100.2"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if len(got.To) != 5 || len(got.Cc) != 5 {
		t.Fatalf("收件人数量 = %d+%d, want 5+5", len(got.To), len(got.Cc))
	}
}

// TestSendUnconfiguredReturns501 校验必填缺失、端口/主机非法都返回 501，且不触发投递。
func TestSendUnconfiguredReturns501(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*config.Config)
	}{
		{"缺主机", func(c *config.Config) { c.MailSMTPHost = "" }},
		{"主机含空格", func(c *config.Config) { c.MailSMTPHost = "smtp example.com" }},
		{"端口为 0", func(c *config.Config) { c.MailSMTPPort = 0 }},
		{"端口越界", func(c *config.Config) { c.MailSMTPPort = 70000 }},
		{"缺账号", func(c *config.Config) { c.MailUsername = "" }},
		{"缺口令", func(c *config.Config) { c.MailPassword = "" }},
		{"缺发件人", func(c *config.Config) { c.MailFrom = "" }},
		{"发件人非法", func(c *config.Config) { c.MailFrom = "not-an-email" }},
		{"发件人名含换行", func(c *config.Config) { c.MailFromName = "x\r\nBcc: y@example.com" }},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := testConfig()
			c.mutate(cfg)
			called := false
			svc := New(Options{
				Cfg: cfg,
				SendMail: func(context.Context, EmailMessage) error {
					called = true
					return nil
				},
			})
			if svc.ConfiguredEmail() {
				t.Fatalf("Configured() = true, want false")
			}
			rec := httptest.NewRecorder()
			svc.SendEmail(rec, sendRequest(validBody(), fmt.Sprintf("203.0.113.%d", i+1)))
			if rec.Code != http.StatusNotImplemented {
				t.Fatalf("status = %d, want 501; body=%s", rec.Code, rec.Body.String())
			}
			ok, msg := decodeResult(t, rec)
			if ok || msg != "未配置邮件发送" {
				t.Fatalf("响应 = %s", rec.Body.String())
			}
			if called {
				t.Fatalf("未配置时不应调用投递")
			}
		})
	}
}

// TestSendValidation 校验全部 400 分支：必填、地址格式、数量上限、换行注入与长度上限。
func TestSendValidation(t *testing.T) {
	tooManyCc := make([]string, 0, 6)
	for i := 0; i < 10; i++ {
		tooManyCc = append(tooManyCc, "c"+string(rune('a'+i))+"@example.com")
	}
	with := func(key string, value any) map[string]any {
		b := validBody()
		if value == nil {
			delete(b, key)
		} else {
			b[key] = value
		}
		return b
	}
	cases := []struct {
		name string
		body map[string]any
	}{
		{"缺收件人", with("to", nil)},
		{"收件人为空", with("to", " , ; ")},
		{"收件人非法", with("to", "not-an-email")},
		{"收件人含换行", with("to", "a@example.com\r\nBcc: b@example.com")},
		{"抄送非法", with("cc", "bad")},
		{"抄送含换行", with("cc", "c@example.com\nBcc: d@example.com")},
		{"收件人合计超限", with("cc", strings.Join(tooManyCc, ","))},
		{"缺主题", with("subject", nil)},
		{"主题空白", with("subject", "   ")},
		{"主题过长", with("subject", strings.Repeat("主", 201))},
		{"主题含换行", with("subject", "a\r\nBcc: x@example.com")},
		{"缺正文", with("body", nil)},
		{"正文过长", with("body", strings.Repeat("文", 20001))},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			called := false
			svc := New(Options{
				Cfg: testConfig(),
				SendMail: func(context.Context, EmailMessage) error {
					called = true
					return nil
				},
			})
			rec := httptest.NewRecorder()
			svc.SendEmail(rec, sendRequest(c.body, fmt.Sprintf("192.0.2.%d", i+1)))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
			}
			ok, msg := decodeResult(t, rec)
			if ok || msg == "" {
				t.Fatalf("响应应含 ok=false 与非空中文错误: %s", rec.Body.String())
			}
			if called {
				t.Fatalf("校验失败不应调用投递")
			}
		})
	}
}

// TestSendValidationBoundary 校验主题 200 与正文 20000 个 Unicode 字符恰好通过。
func TestSendValidationBoundary(t *testing.T) {
	svc := New(Options{
		Cfg:      testConfig(),
		SendMail: func(context.Context, EmailMessage) error { return nil },
	})
	rec := httptest.NewRecorder()
	svc.SendEmail(rec, sendRequest(map[string]any{
		"to":      "a@example.com",
		"subject": strings.Repeat("主", 200),
		"body":    strings.Repeat("文", 20000),
	}, "192.0.2.55"))
	if rec.Code != http.StatusOK {
		t.Fatalf("边界值应通过，status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

// TestSendRateLimit 校验同 IP 每分钟 6 次放行、第 7 次 429，窗口滑过后恢复，其它 IP 不受影响。
func TestSendRateLimit(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	calls := 0
	svc := New(Options{
		Cfg: testConfig(),
		SendMail: func(context.Context, EmailMessage) error {
			calls++
			return nil
		},
		Now: func() time.Time { return now },
	})
	for i := 1; i <= 6; i++ {
		rec := httptest.NewRecorder()
		svc.SendEmail(rec, sendRequest(validBody(), "192.0.2.10"))
		if rec.Code != http.StatusOK {
			t.Fatalf("第 %d 次 status = %d, want 200", i, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	svc.SendEmail(rec, sendRequest(validBody(), "192.0.2.10"))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("第 7 次 status = %d, want 429", rec.Code)
	}
	var limited struct {
		OK         bool   `json:"ok"`
		Error      string `json:"error"`
		RetryAfter int    `json:"retryAfter"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &limited); err != nil {
		t.Fatalf("解析 429 响应失败: %v", err)
	}
	if limited.OK || limited.Error == "" || limited.RetryAfter < 1 {
		t.Fatalf("429 响应不符合预期: %s", rec.Body.String())
	}
	if calls != 6 {
		t.Fatalf("投递调用次数 = %d, want 6", calls)
	}

	rec = httptest.NewRecorder()
	svc.SendEmail(rec, sendRequest(validBody(), "192.0.2.11"))
	if rec.Code != http.StatusOK {
		t.Fatalf("其它 IP status = %d, want 200", rec.Code)
	}
	now = now.Add(attemptWindow + time.Second)
	rec = httptest.NewRecorder()
	svc.SendEmail(rec, sendRequest(validBody(), "192.0.2.10"))
	if rec.Code != http.StatusOK {
		t.Fatalf("窗口滑过后 status = %d, want 200", rec.Code)
	}
}

// TestSendSMTPFailureIsOpaque 校验投递失败统一 502 固定文案，响应与日志都不含正文/口令。
func TestSendSMTPFailureIsOpaque(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	cfg := testConfig()
	cfg.MailPassword = "pw-secret-123"
	svc := New(Options{
		Cfg: cfg,
		Log: logger,
		SendMail: func(context.Context, EmailMessage) error {
			return errors.New("smtp 550 rejected")
		},
	})
	rec := httptest.NewRecorder()
	svc.SendEmail(rec, sendRequest(map[string]any{
		"to":      "a@example.com",
		"subject": "subject-secret",
		"body":    "body-secret-456",
	}, "198.51.100.3"))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502; body=%s", rec.Code, rec.Body.String())
	}
	ok, msg := decodeResult(t, rec)
	if ok || msg != "邮件发送失败" {
		t.Fatalf("响应 = %s", rec.Body.String())
	}
	for _, secret := range []string{"body-secret-456", "subject-secret", "pw-secret-123", "550 rejected"} {
		if strings.Contains(rec.Body.String(), secret) {
			t.Fatalf("响应泄漏 %q: %s", secret, rec.Body.String())
		}
	}
	logged := logBuf.String()
	if logged == "" {
		t.Fatalf("失败应记录一条高层日志")
	}
	for _, secret := range []string{"body-secret-456", "subject-secret", "pw-secret-123"} {
		if strings.Contains(logged, secret) {
			t.Fatalf("日志泄漏 %q: %s", secret, logged)
		}
	}
}

// TestBuildMessageEncoding 校验 RFC 2047 主题/显示名、必需邮件头与 base64 正文可还原。
func TestBuildMessageEncoding(t *testing.T) {
	cfg := testConfig()
	cfg.MailFromName = "发信人"
	now := time.Date(2026, 12, 23, 10, 20, 30, 0, time.UTC)
	body := strings.Repeat("这是一段较长的正文，用于验证 base64 按行折行。", 6)
	msg := EmailMessage{
		To:      []string{"a@example.com", "b@example.com"},
		Cc:      []string{"c@example.com"},
		Subject: "测试主题：报告",
		Body:    body,
	}
	raw, err := buildMessage(cfg, msg, now)
	if err != nil {
		t.Fatalf("buildMessage 失败: %v", err)
	}
	parsed, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("解析生成邮件失败: %v; raw=%s", err, raw)
	}
	decoder := new(mime.WordDecoder)
	subject, err := decoder.DecodeHeader(parsed.Header.Get("Subject"))
	if err != nil || subject != msg.Subject {
		t.Fatalf("Subject 解码 = %q, err=%v", subject, err)
	}
	if !strings.Contains(parsed.Header.Get("Subject"), "=?utf-8?") {
		t.Fatalf("主题应使用 RFC 2047 编码: %q", parsed.Header.Get("Subject"))
	}
	from, err := decoder.DecodeHeader(parsed.Header.Get("From"))
	if err != nil {
		t.Fatalf("From 解码失败: %v", err)
	}
	if !strings.Contains(from, "发信人") || !strings.Contains(from, "<user@example.com>") {
		t.Fatalf("From = %q", from)
	}
	if strings.Join(parsed.Header["To"], ",") != "a@example.com, b@example.com" {
		t.Fatalf("To = %v", parsed.Header["To"])
	}
	if strings.Join(parsed.Header["Cc"], ",") != "c@example.com" {
		t.Fatalf("Cc = %v", parsed.Header["Cc"])
	}
	if parsed.Header.Get("Date") != now.Format(time.RFC1123Z) {
		t.Fatalf("Date = %q", parsed.Header.Get("Date"))
	}
	if !strings.HasPrefix(parsed.Header.Get("Message-ID"), "<") || !strings.Contains(parsed.Header.Get("Message-ID"), "@example.com>") {
		t.Fatalf("Message-ID = %q", parsed.Header.Get("Message-ID"))
	}
	if parsed.Header.Get("MIME-Version") != "1.0" {
		t.Fatalf("MIME-Version = %q", parsed.Header.Get("MIME-Version"))
	}
	if ct := parsed.Header.Get("Content-Type"); !strings.Contains(ct, "text/plain") || !strings.Contains(strings.ToUpper(ct), "CHARSET=UTF-8") {
		t.Fatalf("Content-Type = %q", ct)
	}
	if parsed.Header.Get("Content-Transfer-Encoding") != "base64" {
		t.Fatalf("Content-Transfer-Encoding = %q", parsed.Header.Get("Content-Transfer-Encoding"))
	}
	encodedBody, err := io.ReadAll(parsed.Body)
	if err != nil {
		t.Fatalf("读取正文失败: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(encodedBody), "\r\n"), "\r\n")
	for _, line := range lines {
		if len(line) > 76 {
			t.Fatalf("base64 行长度 %d 超过 76", len(line))
		}
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(string(encodedBody), "\r\n", ""))
	if err != nil {
		t.Fatalf("base64 解码失败: %v", err)
	}
	if string(decoded) != body {
		t.Fatalf("正文还原不一致: got %q", string(decoded))
	}
}

// TestBuildMessageIDUnique 校验同一时刻连续构造的 Message-ID 互不相同。
func TestBuildMessageIDUnique(t *testing.T) {
	cfg := testConfig()
	now := time.Date(2026, 12, 23, 10, 20, 30, 0, time.UTC)
	msg := EmailMessage{To: []string{"a@example.com"}, Subject: "主题", Body: "正文"}
	first, err := buildMessage(cfg, msg, now)
	if err != nil {
		t.Fatalf("buildMessage 失败: %v", err)
	}
	second, err := buildMessage(cfg, msg, now)
	if err != nil {
		t.Fatalf("buildMessage 失败: %v", err)
	}
	m1, err := mail.ReadMessage(bytes.NewReader(first))
	if err != nil {
		t.Fatalf("解析第一封失败: %v", err)
	}
	m2, err := mail.ReadMessage(bytes.NewReader(second))
	if err != nil {
		t.Fatalf("解析第二封失败: %v", err)
	}
	id1, id2 := m1.Header.Get("Message-ID"), m2.Header.Get("Message-ID")
	if id1 == "" || id2 == "" || id1 == id2 {
		t.Fatalf("Message-ID 应非空且唯一: %q vs %q", id1, id2)
	}
}

// TestBuildMessageRejectsHeaderInjection 校验绕过 HTTP 校验直接构造时的换行符防御。
func TestBuildMessageRejectsHeaderInjection(t *testing.T) {
	cfg := testConfig()
	now := time.Date(2026, 12, 23, 10, 20, 30, 0, time.UTC)
	cases := []EmailMessage{
		{To: []string{"a@example.com"}, Subject: "x\r\nBcc: y@example.com", Body: "正文"},
		{To: []string{"a@example.com\r\nRCPT TO:<b@example.com>"}, Subject: "主题", Body: "正文"},
		{Cc: []string{"c@example.com\nX: y"}, Subject: "主题", Body: "正文"},
	}
	for i, msg := range cases {
		if _, err := buildMessage(cfg, msg, now); err == nil {
			t.Errorf("用例 %d 应拒绝换行注入", i)
		}
	}
}
