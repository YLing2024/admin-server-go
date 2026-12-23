// 本文件用 httptest 替身覆盖 NTFY 通道：JSON 载荷与 Authorization 头、非 2xx → 502、
// 字段校验 400、未配置 501 与限流 429。
package push

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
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

// ntfyTestConfig 返回一份仅配置 NTFY 通道的配置；BaseURL 由用例替换为 httptest 地址。
func ntfyTestConfig(baseURL string) *config.Config {
	return &config.Config{
		NtfyBaseURL: baseURL,
		NtfyTopic:   "server",
		NtfyToken:   "ntfy-token-secret",
	}
}

// sendNtfy 发起一次 NTFY 发送请求并返回响应记录器。
func sendNtfy(svc *Service, body map[string]any, ip string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	svc.SendNtfy(rec, pushRequest("/api/admin/tools/push/ntfy/send", body, ip))
	return rec
}

// TestNtfySendPayload 校验请求方法/路径/鉴权头与 JSON 载荷，以及缺省与显式字段的省略规则。
func TestNtfySendPayload(t *testing.T) {
	cases := []struct {
		name     string
		body     map[string]any
		title    string
		priority float64
		tags     []string
		hasTags  bool
		markdown bool
		hasMD    bool
	}{
		{
			name:     "缺省priority与markdown",
			body:     map[string]any{"title": "  标题  ", "message": "正文"},
			title:    "标题",
			priority: 3,
			hasTags:  false,
			markdown: true,
			hasMD:    true,
		},
		{
			name: "完整字段且关闭markdown",
			body: map[string]any{
				"title":    "告警",
				"message":  "第一行\n第二行",
				"priority": 5,
				"tags":     " urgent, ,warning ",
				"markdown": false,
			},
			title:    "告警",
			priority: 5,
			tags:     []string{"urgent", "warning"},
			hasTags:  true,
			markdown: false,
			hasMD:    false,
		},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var mu sync.Mutex
			var raw []byte
			var auth, path, method string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("读取请求体失败: %v", err)
				}
				mu.Lock()
				method, path, auth = r.Method, r.URL.Path, r.Header.Get("Authorization")
				raw = body
				mu.Unlock()
				if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
					t.Errorf("Content-Type = %q", ct)
				}
				_, _ = w.Write([]byte(`{"id":"abc"}`))
			}))
			defer server.Close()

			svc := New(Options{
				Cfg: ntfyTestConfig(server.URL),
				Now: func() time.Time { return time.Unix(1_700_000_000, 0) },
			})
			rec := sendNtfy(svc, c.body, fmt.Sprintf("198.51.100.%d", 60+i))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
			}
			if ok, _ := decodeResult(t, rec); !ok {
				t.Fatalf("响应 ok 应为 true: %s", rec.Body.String())
			}
			for _, secret := range []string{"ntfy-token-secret", "标题", "正文"} {
				if strings.Contains(rec.Body.String(), secret) {
					t.Fatalf("响应泄漏 %q: %s", secret, rec.Body.String())
				}
			}

			mu.Lock()
			defer mu.Unlock()
			if method != http.MethodPost || path != "/" || auth != "Bearer ntfy-token-secret" {
				t.Fatalf("请求口径 method=%q path=%q auth=%q", method, path, auth)
			}
			var payload map[string]any
			if err := json.Unmarshal(raw, &payload); err != nil {
				t.Fatalf("解析载荷失败: %v; raw=%s", err, raw)
			}
			if payload["topic"] != "server" {
				t.Fatalf("topic = %v", payload["topic"])
			}
			if payload["message"] != c.body["message"] {
				t.Fatalf("message = %v", payload["message"])
			}
			if payload["title"] != c.title {
				t.Fatalf("title = %v, want %q", payload["title"], c.title)
			}
			if payload["priority"] != c.priority {
				t.Fatalf("priority = %v, want %v", payload["priority"], c.priority)
			}
			_, gotMD := payload["markdown"]
			if gotMD != c.hasMD {
				t.Fatalf("markdown 存在 = %v, want %v; payload=%s", gotMD, c.hasMD, raw)
			}
			if c.hasMD && payload["markdown"] != c.markdown {
				t.Fatalf("markdown = %v, want %v", payload["markdown"], c.markdown)
			}
			_, gotTags := payload["tags"]
			if gotTags != c.hasTags {
				t.Fatalf("tags 存在 = %v, want %v; payload=%s", gotTags, c.hasTags, raw)
			}
			if c.hasTags {
				encoded, _ := json.Marshal(c.tags)
				var want []any
				_ = json.Unmarshal(encoded, &want)
				got, _ := json.Marshal(payload["tags"])
				wantRaw, _ := json.Marshal(want)
				if string(got) != string(wantRaw) {
					t.Fatalf("tags = %s, want %s", got, wantRaw)
				}
			}
		})
	}
}

// TestNtfyNon2xxReturns502 校验上游非 2xx 统一 502「NTFY 推送失败」，响应与日志不泄漏令牌/正文/上游响应。
func TestNtfyNon2xxReturns502(t *testing.T) {
	for i, status := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusInternalServerError} {
		t.Run(fmt.Sprintf("HTTP%d", status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"error":"ntfy-token-secret upstream-secret"}`))
			}))
			defer server.Close()
			var logBuf bytes.Buffer
			svc := New(Options{
				Cfg: ntfyTestConfig(server.URL),
				Log: slog.New(slog.NewTextHandler(&logBuf, nil)),
				Now: func() time.Time { return time.Unix(1_700_000_000, 0) },
			})
			rec := sendNtfy(svc, map[string]any{"title": "title-secret", "message": "body-secret"}, fmt.Sprintf("198.51.100.%d", 80+i))
			if rec.Code != http.StatusBadGateway {
				t.Fatalf("status = %d, want 502; body=%s", rec.Code, rec.Body.String())
			}
			ok, msg := decodeResult(t, rec)
			if ok || msg != "NTFY 推送失败" {
				t.Fatalf("响应 = %s", rec.Body.String())
			}
			if logBuf.Len() == 0 {
				t.Fatalf("失败应记录一条高层日志")
			}
			for _, secret := range []string{"ntfy-token-secret", "title-secret", "body-secret", "upstream-secret"} {
				if strings.Contains(rec.Body.String(), secret) || strings.Contains(logBuf.String(), secret) {
					t.Fatalf("响应或日志泄漏 %q: response=%s log=%s", secret, rec.Body.String(), logBuf.String())
				}
			}
		})
	}
}

// TestNtfyValidation 覆盖全部 400 分支：标题/正文必填与上限、优先级范围与整数、标签格式与数量、markdown 布尔。
func TestNtfyValidation(t *testing.T) {
	with := func(key string, value any) map[string]any {
		b := map[string]any{"title": "标题", "message": "正文"}
		if value == nil {
			delete(b, key)
		} else {
			b[key] = value
		}
		return b
	}
	var tooManyTags []string
	for i := 0; i < 11; i++ {
		tooManyTags = append(tooManyTags, fmt.Sprintf("t%d", i))
	}
	cases := []struct {
		name string
		body map[string]any
	}{
		{"缺标题", with("title", nil)},
		{"标题空白", with("title", " \n\t ")},
		{"标题过长", with("title", strings.Repeat("标", maxNtfyTitleRunes+1))},
		{"缺正文", with("message", nil)},
		{"正文空白", with("message", " \n ")},
		{"正文过长", with("message", strings.Repeat("文", maxNtfyMessageRunes+1))},
		{"优先级过小", with("priority", 0)},
		{"优先级过大", with("priority", 6)},
		{"优先级小数", with("priority", 3.5)},
		{"优先级字符串", with("priority", "3")},
		{"标签过多", with("tags", strings.Join(tooManyTags, ","))},
		{"标签非字符串", with("tags", []string{"a"})},
		{"markdown非布尔", with("markdown", "true")},
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"id":"x"}`))
	}))
	defer server.Close()
	svc := New(Options{
		Cfg: ntfyTestConfig(server.URL),
		Now: func() time.Time { return time.Unix(1_700_000_000, 0) },
	})
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := sendNtfy(svc, c.body, fmt.Sprintf("192.0.2.%d", 120+i))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
			}
			ok, msg := decodeResult(t, rec)
			if ok || msg == "" {
				t.Fatalf("响应应含 ok=false 与中文错误: %s", rec.Body.String())
			}
		})
	}
	if calls.Load() != 0 {
		t.Fatalf("校验失败不应访问上游，calls=%d", calls.Load())
	}

	t.Run("边界值通过", func(t *testing.T) {
		body := map[string]any{
			"title":    strings.Repeat("标", maxNtfyTitleRunes),
			"message":  strings.Repeat("文", maxNtfyMessageRunes),
			"priority": 1,
			"tags":     strings.Join([]string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j"}, ","),
			"markdown": true,
		}
		rec := sendNtfy(svc, body, "192.0.2.250")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
	})
}

// TestNtfyUnconfiguredReturns501 校验 BASE_URL / TOPIC / TOKEN 缺失或非法都返回 501「未配置 NTFY 推送」。
func TestNtfyUnconfiguredReturns501(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"id":"x"}`))
	}))
	defer server.Close()
	cases := []struct {
		name   string
		mutate func(*config.Config)
	}{
		{"缺BASE_URL", func(c *config.Config) { c.NtfyBaseURL = "" }},
		{"缺TOPIC", func(c *config.Config) { c.NtfyTopic = "" }},
		{"缺TOKEN", func(c *config.Config) { c.NtfyToken = "" }},
		{"BASE_URL非http", func(c *config.Config) { c.NtfyBaseURL = "ftp://ntfy.example.com" }},
		{"BASE_URL非法", func(c *config.Config) { c.NtfyBaseURL = "not a url" }},
		{"TOPIC含斜杠", func(c *config.Config) { c.NtfyTopic = "a/b" }},
		{"TOPIC含空白", func(c *config.Config) { c.NtfyTopic = "a b" }},
		{"TOKEN含换行", func(c *config.Config) { c.NtfyToken = "tk\r\nX: y" }},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := ntfyTestConfig(server.URL)
			c.mutate(cfg)
			svc := New(Options{
				Cfg: cfg,
				Now: func() time.Time { return time.Unix(1_700_000_000, 0) },
			})
			if svc.ConfiguredNtfy() {
				t.Fatalf("ConfiguredNtfy() = true, want false")
			}
			rec := sendNtfy(svc, map[string]any{"title": "标题", "message": "正文"}, fmt.Sprintf("203.0.113.%d", 150+i))
			if rec.Code != http.StatusNotImplemented {
				t.Fatalf("status = %d, want 501; body=%s", rec.Code, rec.Body.String())
			}
			ok, msg := decodeResult(t, rec)
			if ok || msg != "未配置 NTFY 推送" {
				t.Fatalf("响应 = %s", rec.Body.String())
			}
		})
	}
	if calls.Load() != 0 {
		t.Fatalf("未配置不应访问上游，calls=%d", calls.Load())
	}
}

// TestNtfyRateLimit 校验同 IP 每分钟 6 次放行、第 7 次 429 并带 retryAfter，其它 IP 不受影响。
func TestNtfyRateLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":"x"}`))
	}))
	defer server.Close()
	now := time.Unix(1_700_000_000, 0)
	svc := New(Options{
		Cfg: ntfyTestConfig(server.URL),
		Now: func() time.Time { return now },
	})
	body := map[string]any{"title": "标题", "message": "正文"}
	for i := 1; i <= maxAttemptsPerMinute; i++ {
		rec := sendNtfy(svc, body, "198.51.100.70")
		if rec.Code != http.StatusOK {
			t.Fatalf("第 %d 次 status = %d, want 200; body=%s", i, rec.Code, rec.Body.String())
		}
	}
	rec := sendNtfy(svc, body, "198.51.100.70")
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
	if rec := sendNtfy(svc, body, "198.51.100.71"); rec.Code != http.StatusOK {
		t.Fatalf("其它 IP status = %d, want 200", rec.Code)
	}
	now = now.Add(attemptWindow + time.Second)
	if rec := sendNtfy(svc, body, "198.51.100.70"); rec.Code != http.StatusOK {
		t.Fatalf("窗口滑过后 status = %d, want 200", rec.Code)
	}
}
