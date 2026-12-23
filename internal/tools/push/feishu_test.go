// 本文件用 httptest 替身覆盖飞书通道：token 获取与缓存（含并发防重复）、
// 失败 502（token / 发消息 / 业务码）、校验 400、未配置 501 与限流 429。
package push

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"admin-server-go/internal/config"
)

// feishuTestConfig 返回一份仅配置飞书通道的配置，避免依赖邮箱 / NTFY 配置。
func feishuTestConfig() *config.Config {
	return &config.Config{
		FeishuAppID:     "cli_example",
		FeishuAppSecret: "secret-app",
		FeishuChatID:    "oc_example",
	}
}

// sendFeishu 发起一次飞书发送请求并返回响应记录器。
func sendFeishu(svc *Service, text, ip string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	svc.SendFeishu(rec, pushRequest("/api/admin/tools/push/feishu/send", map[string]any{"text": text}, ip))
	return rec
}

// TestFeishuSendCachesTokenAndEncodesContent 校验 token 请求体、消息请求头与 content JSON 字符串，
// 第二次复用缓存 token，超过 expire-60s 后重新获取。
func TestFeishuSendCachesTokenAndEncodesContent(t *testing.T) {
	var tokenCalls, messageCalls atomic.Int32
	var mu sync.Mutex
	var lastRequest feishuMessageRequest
	var lastContent map[string]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case feishuTokenPath:
			if r.Method != http.MethodPost || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
				t.Errorf("token 请求方法/类型错误: %s %s", r.Method, r.Header.Get("Content-Type"))
			}
			var req feishuTokenRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("解析 token 请求失败: %v", err)
			}
			if req.AppID != "cli_example" || req.AppSecret != "secret-app" {
				t.Errorf("token 请求凭据 = %+v", req)
			}
			tokenCalls.Add(1)
			_, _ = w.Write([]byte(`{"code":0,"tenant_access_token":"tok-secret-123","expire":7200}`))
		case feishuMessagePath:
			if r.URL.Query().Get("receive_id_type") != "chat_id" {
				t.Errorf("receive_id_type = %q", r.URL.RawQuery)
			}
			if r.Header.Get("Authorization") != "Bearer tok-secret-123" {
				t.Errorf("Authorization = %q", r.Header.Get("Authorization"))
			}
			var req feishuMessageRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("解析消息请求失败: %v", err)
			}
			var content map[string]string
			if err := json.Unmarshal([]byte(req.Content), &content); err != nil {
				t.Errorf("content 不是合法 JSON 字符串: %q, err=%v", req.Content, err)
			}
			mu.Lock()
			lastRequest = req
			lastContent = content
			mu.Unlock()
			messageCalls.Add(1)
			_, _ = w.Write([]byte(`{"code":0}`))
		default:
			t.Errorf("意外请求路径: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	now := time.Unix(1_700_000_000, 0)
	svc := New(Options{
		Cfg:           feishuTestConfig(),
		FeishuBaseURL: server.URL,
		Now:           func() time.Time { return now },
	})
	rec := sendFeishu(svc, "  第一行\n第二行  ", "198.51.100.10")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if ok, _ := decodeResult(t, rec); !ok {
		t.Fatalf("响应 ok 应为 true: %s", rec.Body.String())
	}
	for _, secret := range []string{"secret-app", "tok-secret-123", "第一行"} {
		if strings.Contains(rec.Body.String(), secret) {
			t.Fatalf("响应泄漏 %q: %s", secret, rec.Body.String())
		}
	}
	mu.Lock()
	if lastRequest.ReceiveID != "oc_example" || lastRequest.MsgType != "text" {
		t.Fatalf("消息请求 = %+v", lastRequest)
	}
	if lastContent["text"] != "第一行\n第二行" {
		t.Fatalf("content.text = %q，应为去首尾空白后的原文", lastContent["text"])
	}
	mu.Unlock()

	rec = sendFeishu(svc, "第二条", "198.51.100.10")
	if rec.Code != http.StatusOK {
		t.Fatalf("第二次 status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if tokenCalls.Load() != 1 || messageCalls.Load() != 2 {
		t.Fatalf("tokenCalls=%d messageCalls=%d, want 1/2（应复用缓存 token）", tokenCalls.Load(), messageCalls.Load())
	}

	now = now.Add(2 * time.Hour)
	rec = sendFeishu(svc, "第三条", "198.51.100.10")
	if rec.Code != http.StatusOK {
		t.Fatalf("过期后 status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if tokenCalls.Load() != 2 || messageCalls.Load() != 3 {
		t.Fatalf("tokenCalls=%d messageCalls=%d, want 2/3（过期后应重新取 token）", tokenCalls.Load(), messageCalls.Load())
	}
}

// TestFeishuConcurrentTokenFetch 校验并发请求只触发一次取 token（互斥锁防重复），
// 其余请求等待后复用同一 token 发消息。
func TestFeishuConcurrentTokenFetch(t *testing.T) {
	var tokenCalls, messageCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case feishuTokenPath:
			tokenCalls.Add(1)
			time.Sleep(30 * time.Millisecond)
			_, _ = w.Write([]byte(`{"code":0,"tenant_access_token":"tok-concurrent","expire":7200}`))
		case feishuMessagePath:
			messageCalls.Add(1)
			_, _ = w.Write([]byte(`{"code":0}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	now := time.Unix(1_700_000_000, 0)
	svc := New(Options{
		Cfg:           feishuTestConfig(),
		FeishuBaseURL: server.URL,
		Now:           func() time.Time { return now },
	})
	const workers = 4
	var wg sync.WaitGroup
	codes := make([]int, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rec := sendFeishu(svc, "并发消息", fmt.Sprintf("198.51.100.%d", 30+idx))
			codes[idx] = rec.Code
		}(i)
	}
	wg.Wait()
	for i, code := range codes {
		if code != http.StatusOK {
			t.Fatalf("goroutine %d status = %d, want 200", i, code)
		}
	}
	if tokenCalls.Load() != 1 || messageCalls.Load() != workers {
		t.Fatalf("tokenCalls=%d messageCalls=%d, want 1/%d", tokenCalls.Load(), messageCalls.Load(), workers)
	}
}

// TestFeishuTokenFailureReturns502 校验取 token 阶段各类失败统一 502，且不调用发消息、不泄漏凭据或上游响应。
func TestFeishuTokenFailureReturns502(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"HTTP 500", http.StatusInternalServerError, `{"code":0,"tenant_access_token":"tok-secret","expire":7200}`},
		{"业务码非0", http.StatusOK, `{"code":10003,"msg":"secret-app tok-secret upstream-secret"}`},
		{"非法JSON", http.StatusOK, `not-json secret-app tok-secret`},
		{"缺少token", http.StatusOK, `{"code":0,"expire":7200}`},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var messageCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == feishuMessagePath {
					messageCalls.Add(1)
					_, _ = w.Write([]byte(`{"code":0}`))
					return
				}
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(c.body))
			}))
			defer server.Close()

			var logBuf bytes.Buffer
			svc := New(Options{
				Cfg:           feishuTestConfig(),
				Log:           slog.New(slog.NewTextHandler(&logBuf, nil)),
				FeishuBaseURL: server.URL,
				Now:           func() time.Time { return time.Unix(1_700_000_000, 0) },
			})
			rec := sendFeishu(svc, "body-secret", fmt.Sprintf("203.0.113.%d", i+1))
			if rec.Code != http.StatusBadGateway {
				t.Fatalf("status = %d, want 502; body=%s", rec.Code, rec.Body.String())
			}
			ok, msg := decodeResult(t, rec)
			if ok || msg != "飞书推送失败" {
				t.Fatalf("响应 = %s", rec.Body.String())
			}
			if messageCalls.Load() != 0 {
				t.Fatalf("取 token 失败不应继续发消息")
			}
			for _, secret := range []string{"secret-app", "tok-secret", "body-secret", "upstream-secret"} {
				if strings.Contains(rec.Body.String(), secret) || strings.Contains(logBuf.String(), secret) {
					t.Fatalf("响应或日志泄漏 %q: response=%s log=%s", secret, rec.Body.String(), logBuf.String())
				}
			}
		})
	}
}

// TestFeishuMessageFailureReturns502 校验取 token 成功后发消息失败（HTTP 非 2xx 或 code!=0）返回 502，
// 响应与日志均不含 token / secret / 正文 / 上游响应。
func TestFeishuMessageFailureReturns502(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"HTTP 500", http.StatusInternalServerError, `{"code":0,"msg":"tok-secret upstream-secret"}`},
		{"业务码非0", http.StatusOK, `{"code":230002,"msg":"body-secret upstream-secret"}`},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == feishuTokenPath {
					_, _ = w.Write([]byte(`{"code":0,"tenant_access_token":"tok-secret","expire":7200}`))
					return
				}
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(c.body))
			}))
			defer server.Close()

			var logBuf bytes.Buffer
			svc := New(Options{
				Cfg:           feishuTestConfig(),
				Log:           slog.New(slog.NewTextHandler(&logBuf, nil)),
				FeishuBaseURL: server.URL,
				Now:           func() time.Time { return time.Unix(1_700_000_000, 0) },
			})
			rec := sendFeishu(svc, "body-secret", fmt.Sprintf("203.0.113.%d", 20+i))
			if rec.Code != http.StatusBadGateway {
				t.Fatalf("status = %d, want 502; body=%s", rec.Code, rec.Body.String())
			}
			ok, msg := decodeResult(t, rec)
			if ok || msg != "飞书推送失败" {
				t.Fatalf("响应 = %s", rec.Body.String())
			}
			if logBuf.Len() == 0 {
				t.Fatalf("失败应记录一条高层日志")
			}
			for _, secret := range []string{"secret-app", "tok-secret", "body-secret", "upstream-secret"} {
				if strings.Contains(rec.Body.String(), secret) || strings.Contains(logBuf.String(), secret) {
					t.Fatalf("响应或日志泄漏 %q: response=%s log=%s", secret, rec.Body.String(), logBuf.String())
				}
			}
		})
	}
}

// TestFeishuValidation 校验空文本 / 全空白 / 超 4000 字符返回 400 且不发起上游请求，
// 恰好 4000 字符可以通过并原样发送。
func TestFeishuValidation(t *testing.T) {
	var tokenCalls, messageCalls atomic.Int32
	var mu sync.Mutex
	var lastContent map[string]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case feishuTokenPath:
			tokenCalls.Add(1)
			_, _ = w.Write([]byte(`{"code":0,"tenant_access_token":"tok-ok","expire":7200}`))
		case feishuMessagePath:
			var req feishuMessageRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("解析消息请求失败: %v", err)
			}
			var content map[string]string
			if err := json.Unmarshal([]byte(req.Content), &content); err != nil {
				t.Errorf("content 非法: %v", err)
			}
			mu.Lock()
			lastContent = content
			mu.Unlock()
			messageCalls.Add(1)
			_, _ = w.Write([]byte(`{"code":0}`))
		}
	}))
	defer server.Close()

	now := time.Unix(1_700_000_000, 0)
	svc := New(Options{
		Cfg:           feishuTestConfig(),
		FeishuBaseURL: server.URL,
		Now:           func() time.Time { return now },
	})
	invalid := []struct {
		name string
		text string
	}{
		{"空文本", ""},
		{"全空白", " \n\t "},
		{"超过4000", strings.Repeat("长", maxFeishuTextRunes+1)},
	}
	for i, c := range invalid {
		rec := sendFeishu(svc, c.text, fmt.Sprintf("192.0.2.%d", 40+i))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s status = %d, want 400; body=%s", c.name, rec.Code, rec.Body.String())
		}
		ok, msg := decodeResult(t, rec)
		if ok || msg == "" {
			t.Fatalf("%s 响应应含 ok=false 与中文错误: %s", c.name, rec.Body.String())
		}
	}
	if tokenCalls.Load() != 0 || messageCalls.Load() != 0 {
		t.Fatalf("校验失败不应访问上游: token=%d message=%d", tokenCalls.Load(), messageCalls.Load())
	}

	boundary := strings.Repeat("飞", maxFeishuTextRunes)
	rec := sendFeishu(svc, boundary, "192.0.2.99")
	if rec.Code != http.StatusOK {
		t.Fatalf("4000 字符边界应通过: status=%d body=%s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	if lastContent["text"] != boundary {
		t.Fatalf("边界文本发送不一致: len=%d", len(lastContent["text"]))
	}
	mu.Unlock()
}

// TestFeishuUnconfiguredReturns501 校验飞书三项必填任一缺失或非法都返回 501「未配置飞书推送」且不访问上游。
func TestFeishuUnconfiguredReturns501(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	cases := []struct {
		name   string
		mutate func(*config.Config)
	}{
		{"缺APP_ID", func(c *config.Config) { c.FeishuAppID = "" }},
		{"缺APP_SECRET", func(c *config.Config) { c.FeishuAppSecret = "" }},
		{"缺CHAT_ID", func(c *config.Config) { c.FeishuChatID = "" }},
		{"APP_ID含空白", func(c *config.Config) { c.FeishuAppID = "cli example" }},
		{"CHAT_ID含换行", func(c *config.Config) { c.FeishuChatID = "oc\r\nX: y" }},
		{"SECRET含换行", func(c *config.Config) { c.FeishuAppSecret = "secret\nX: y" }},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := feishuTestConfig()
			c.mutate(cfg)
			svc := New(Options{
				Cfg:           cfg,
				FeishuBaseURL: server.URL,
				Now:           func() time.Time { return time.Unix(1_700_000_000, 0) },
			})
			if svc.ConfiguredFeishu() {
				t.Fatalf("ConfiguredFeishu() = true, want false")
			}
			rec := sendFeishu(svc, "正文", fmt.Sprintf("203.0.113.%d", 100+i))
			if rec.Code != http.StatusNotImplemented {
				t.Fatalf("status = %d, want 501; body=%s", rec.Code, rec.Body.String())
			}
			ok, msg := decodeResult(t, rec)
			if ok || msg != "未配置飞书推送" {
				t.Fatalf("响应 = %s", rec.Body.String())
			}
			if calls.Load() != 0 {
				t.Fatalf("未配置不应访问上游")
			}
		})
	}
}

// TestFeishuRateLimit 校验同 IP 每分钟 6 次放行、第 7 次 429 并带 retryAfter，其它 IP 不受影响。
func TestFeishuRateLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == feishuTokenPath {
			_, _ = w.Write([]byte(`{"code":0,"tenant_access_token":"tok-limit","expire":7200}`))
			return
		}
		_, _ = w.Write([]byte(`{"code":0}`))
	}))
	defer server.Close()

	now := time.Unix(1_700_000_000, 0)
	svc := New(Options{
		Cfg:           feishuTestConfig(),
		FeishuBaseURL: server.URL,
		Now:           func() time.Time { return now },
	})
	for i := 1; i <= maxAttemptsPerMinute; i++ {
		rec := sendFeishu(svc, "限流测试", "198.51.100.50")
		if rec.Code != http.StatusOK {
			t.Fatalf("第 %d 次 status = %d, want 200; body=%s", i, rec.Code, rec.Body.String())
		}
	}
	rec := sendFeishu(svc, "限流测试", "198.51.100.50")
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
	if rec := sendFeishu(svc, "限流测试", "198.51.100.51"); rec.Code != http.StatusOK {
		t.Fatalf("其它 IP status = %d, want 200", rec.Code)
	}
}
