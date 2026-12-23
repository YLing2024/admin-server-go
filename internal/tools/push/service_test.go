// 本文件覆盖「推送」服务的元信息、通道状态汇总与按通道隔离的限流行为。
package push

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"admin-server-go/internal/config"
	"admin-server-go/internal/httpx"
)

// pushRequest 构造与路由层一致的请求：指定目标路径、body 已由 httpx.WithBody 写入上下文。
func pushRequest(path string, body map[string]any, ip string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, path, nil)
	r.Header.Set("X-Real-IP", ip)
	return httpx.WithBody(r, body)
}

// fullPushConfig 返回三个通道都配置完整的配置，供状态与限流测试使用。
func fullPushConfig() *config.Config {
	cfg := testConfig()
	cfg.FeishuAppID = "cli_example"
	cfg.FeishuAppSecret = "feishu-secret"
	cfg.FeishuChatID = "oc_example"
	cfg.NtfyBaseURL = "https://ntfy.example.com"
	cfg.NtfyTopic = "server"
	cfg.NtfyToken = "ntfy-token"
	return cfg
}

// TestToolMetadata 校验工具 id / 名称与「任一通道已配置」判定。
func TestToolMetadata(t *testing.T) {
	if ToolID() != "push" || ToolName() != "推送" {
		t.Fatalf("工具元信息 = %q/%q", ToolID(), ToolName())
	}
	if New(Options{Cfg: &config.Config{}}).AnyConfigured() {
		t.Fatalf("空配置不应视为已配置")
	}
	if !New(Options{Cfg: fullPushConfig()}).AnyConfigured() {
		t.Fatalf("三通道齐全应视为已配置")
	}
	onlyFeishu := &config.Config{FeishuAppID: "cli_example", FeishuAppSecret: "secret", FeishuChatID: "oc_example"}
	if !New(Options{Cfg: onlyFeishu}).AnyConfigured() {
		t.Fatalf("仅飞书配置也应视为已配置")
	}
}

// TestStatusReportsPerChannel 校验 status 接口逐通道返回 configured，且不受其它通道缺失影响。
func TestStatusReportsPerChannel(t *testing.T) {
	cfg := fullPushConfig()
	cfg.NtfyToken = ""
	svc := New(Options{Cfg: cfg})
	rec := httptest.NewRecorder()
	svc.Status(rec, httptest.NewRequest(http.MethodGet, "/api/admin/tools/push/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var out map[string]struct {
		Configured bool `json:"configured"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("解析 status 失败: %v; body=%s", err, rec.Body.String())
	}
	if !out["email"].Configured || !out["feishu"].Configured || out["ntfy"].Configured {
		t.Fatalf("status = %s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "ntfy-token") || strings.Contains(rec.Body.String(), "feishu-secret") {
		t.Fatalf("status 不得泄漏凭据: %s", rec.Body.String())
	}
}

// TestRateLimitIsolatedPerChannel 校验同 IP 每通道独立计数：邮箱 6 次后 429，飞书不受影响；
// 校验失败也计入额度（与上一轮邮件工具一致）。
func TestRateLimitIsolatedPerChannel(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	svc := New(Options{
		Cfg: fullPushConfig(),
		Now: func() time.Time { return now },
	})
	for i := 1; i <= maxAttemptsPerMinute; i++ {
		rec := httptest.NewRecorder()
		svc.SendEmail(rec, pushRequest("/api/admin/tools/push/email/send", map[string]any{}, "192.0.2.20"))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("邮箱第 %d 次 status = %d, want 400", i, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	svc.SendEmail(rec, pushRequest("/api/admin/tools/push/email/send", map[string]any{}, "192.0.2.20"))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("邮箱第 7 次 status = %d, want 429", rec.Code)
	}
	rec = httptest.NewRecorder()
	svc.SendFeishu(rec, pushRequest("/api/admin/tools/push/feishu/send", map[string]any{}, "192.0.2.20"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("飞书同 IP 首次 status = %d, want 400（限流应独立）", rec.Code)
	}
	for i := 0; i < maxAttemptsPerMinute; i++ {
		rec = httptest.NewRecorder()
		svc.SendNtfy(rec, pushRequest("/api/admin/tools/push/ntfy/send", map[string]any{}, "192.0.2.20"))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("NTFY 第 %d 次 status = %d, want 400", i+1, rec.Code)
		}
	}
	rec = httptest.NewRecorder()
	svc.SendNtfy(rec, pushRequest("/api/admin/tools/push/ntfy/send", map[string]any{}, "192.0.2.20"))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("NTFY 第 7 次 status = %d, want 429", rec.Code)
	}
	rec = httptest.NewRecorder()
	svc.SendNtfy(rec, pushRequest("/api/admin/tools/push/ntfy/send", map[string]any{}, "192.0.2.21"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("另一 IP status = %d, want 400", rec.Code)
	}
	now = now.Add(attemptWindow + time.Second)
	rec = httptest.NewRecorder()
	svc.SendEmail(rec, pushRequest("/api/admin/tools/push/email/send", map[string]any{}, "192.0.2.20"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("窗口滑过后 status = %d, want 400", rec.Code)
	}
}
