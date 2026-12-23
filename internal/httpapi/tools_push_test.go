package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"admin-server-go/internal/config"
	"admin-server-go/internal/tools/push"
)

// fakeTools 只实现清单接口，Bitwarden 的其它方法在本次测试不会走到。
type fakeTools struct {
	body   string
	status int
}

func (f fakeTools) List(w http.ResponseWriter, _ *http.Request) {
	if f.status != 0 {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(f.status)
		_, _ = w.Write([]byte(f.body))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write([]byte(f.body))
}
func (fakeTools) Status(http.ResponseWriter, *http.Request) {}
func (fakeTools) Unlock(http.ResponseWriter, *http.Request) {}
func (fakeTools) Lock(http.ResponseWriter, *http.Request)   {}

// emailPushConfig 返回仅邮箱通道配置完整的配置。
func emailPushConfig() *config.Config {
	return &config.Config{
		MailSMTPHost: "smtp.example.com",
		MailSMTPPort: 465,
		MailUsername: "user@example.com",
		MailPassword: "secret",
		MailFrom:     "user@example.com",
	}
}

// decodeToolList 解析 GET /api/admin/tools 响应为工具项数组。
func decodeToolList(t *testing.T, rec *httptest.ResponseRecorder) []toolListItem {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var items []toolListItem
	if err := json.Unmarshal(rec.Body.Bytes(), &items); err != nil {
		t.Fatalf("解析清单失败: %v; body=%s", err, rec.Body.String())
	}
	return items
}

// TestHandleToolsListIncludesPush 校验清单保留既有 Bitwarden 项并追加 push 项（含 configured）。
func TestHandleToolsListIncludesPush(t *testing.T) {
	s := &Server{
		tools: fakeTools{body: `[{"id":"bitwarden","name":"Bitwarden 解锁","configured":true,"unlocked":false,"expiresAt":null}]`},
		push:  push.New(push.Options{Cfg: emailPushConfig()}),
	}
	rec := httptest.NewRecorder()
	s.handleToolsList(rec, httptest.NewRequest(http.MethodGet, "/api/admin/tools", nil))
	items := decodeToolList(t, rec)
	if len(items) != 2 || items[0].ID != "bitwarden" || items[0].Name != "Bitwarden 解锁" {
		t.Fatalf("清单 = %+v", items)
	}
	pushItem := items[1]
	if pushItem.ID != "push" || pushItem.Name != "推送" || !pushItem.Configured ||
		!pushItem.Unlocked || pushItem.ExpiresAt != nil {
		t.Fatalf("push 项 = %+v", pushItem)
	}
}

// TestHandleToolsListUnconfiguredPush 校验三通道全未配置时 push 项 configured=false、unlocked 仍为 true。
func TestHandleToolsListUnconfiguredPush(t *testing.T) {
	s := &Server{
		tools: fakeTools{body: `[{"id":"bitwarden","name":"Bitwarden 解锁","configured":false,"unlocked":false,"expiresAt":null}]`},
		push:  push.New(push.Options{Cfg: &config.Config{}}),
	}
	rec := httptest.NewRecorder()
	s.handleToolsList(rec, httptest.NewRequest(http.MethodGet, "/api/admin/tools", nil))
	items := decodeToolList(t, rec)
	if len(items) != 2 || items[1].Configured || !items[1].Unlocked {
		t.Fatalf("清单 = %+v", items)
	}
}

// TestHandleToolsListConfiguredByAnyChannel 校验任一通道配置完整即让 push 项 configured=true。
func TestHandleToolsListConfiguredByAnyChannel(t *testing.T) {
	cases := []struct {
		name string
		cfg  *config.Config
	}{
		{"仅邮箱", emailPushConfig()},
		{"仅飞书", &config.Config{FeishuAppID: "cli_example", FeishuAppSecret: "secret", FeishuChatID: "oc_example"}},
		{"仅NTFY", &config.Config{NtfyBaseURL: "https://ntfy.example.com", NtfyTopic: "server", NtfyToken: "token"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := &Server{
				tools: fakeTools{body: `[{"id":"bitwarden","name":"Bitwarden 解锁","configured":true,"unlocked":false,"expiresAt":null}]`},
				push:  push.New(push.Options{Cfg: c.cfg}),
			}
			rec := httptest.NewRecorder()
			s.handleToolsList(rec, httptest.NewRequest(http.MethodGet, "/api/admin/tools", nil))
			items := decodeToolList(t, rec)
			if len(items) != 2 || !items[1].Configured {
				t.Fatalf("清单 = %+v", items)
			}
		})
	}
}

// stubMetrics / stubApps / stubSystem / stubSSHKeys 只满足路由表装配的最小空实现。
type stubMetrics struct{}

func (stubMetrics) StartSampler()                               {}
func (stubMetrics) System(http.ResponseWriter, *http.Request)   {}
func (stubMetrics) History(http.ResponseWriter, *http.Request)  {}
func (stubMetrics) Metrics(http.ResponseWriter, *http.Request)  {}
func (stubMetrics) Stream(http.ResponseWriter, *http.Request)   {}
func (stubMetrics) Services(http.ResponseWriter, *http.Request) {}
func (stubApps) PublicApps(http.ResponseWriter, *http.Request)  {}

type stubApps struct{}

type stubSystem struct{}

func (stubSystem) Info(http.ResponseWriter, *http.Request)      {}
func (stubSystem) Processes(http.ResponseWriter, *http.Request) {}
func (stubSystem) Services(http.ResponseWriter, *http.Request)  {}

type stubSSHKeys struct{}

func (stubSSHKeys) List(http.ResponseWriter, *http.Request)   {}
func (stubSSHKeys) Create(http.ResponseWriter, *http.Request) {}
func (stubSSHKeys) Update(http.ResponseWriter, *http.Request) {}
func (stubSSHKeys) Delete(http.ResponseWriter, *http.Request) {}

// TestRouteTableHasPushAndNoMail 校验三条推送发送路由与状态路由已登记，旧 mail 路由已删除。
func TestRouteTableHasPushAndNoMail(t *testing.T) {
	s := &Server{
		metrics: stubMetrics{},
		apps:    stubApps{},
		system:  stubSystem{},
		sshKeys: stubSSHKeys{},
		tools:   fakeTools{},
	}
	got := map[string]bool{}
	for _, rt := range s.routeTable() {
		got[rt.pattern] = true
	}
	for _, want := range []string{
		"GET /api/admin/tools/push/status",
		"POST /api/admin/tools/push/email/send",
		"POST /api/admin/tools/push/feishu/send",
		"POST /api/admin/tools/push/ntfy/send",
	} {
		if !got[want] {
			t.Errorf("缺少路由 %s", want)
		}
	}
	if got["POST /api/admin/tools/mail/send"] {
		t.Errorf("旧路由 POST /api/admin/tools/mail/send 应已删除")
	}
}
