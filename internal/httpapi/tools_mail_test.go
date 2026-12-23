package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"admin-server-go/internal/config"
	"admin-server-go/internal/tools/mailer"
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

// TestHandleToolsListIncludesMail 校验清单保留既有 Bitwarden 项并追加 mail 项（含 configured）。
func TestHandleToolsListIncludesMail(t *testing.T) {
	cfg := &config.Config{
		MailSMTPHost: "smtp.example.com",
		MailSMTPPort: 465,
		MailUsername: "user@example.com",
		MailPassword: "secret",
		MailFrom:     "user@example.com",
	}
	s := &Server{
		tools: fakeTools{body: `[{"id":"bitwarden","name":"Bitwarden 解锁","configured":true,"unlocked":false,"expiresAt":null}]`},
		mail:  mailer.New(mailer.Options{Cfg: cfg}),
	}
	rec := httptest.NewRecorder()
	s.handleToolsList(rec, httptest.NewRequest(http.MethodGet, "/api/admin/tools", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var items []toolListItem
	if err := json.Unmarshal(rec.Body.Bytes(), &items); err != nil {
		t.Fatalf("解析清单失败: %v; body=%s", err, rec.Body.String())
	}
	if len(items) != 2 || items[0].ID != "bitwarden" || items[0].Name != "Bitwarden 解锁" {
		t.Fatalf("清单 = %+v", items)
	}
	mailItem := items[1]
	if mailItem.ID != "mail" || mailItem.Name != "发邮件" || !mailItem.Configured ||
		!mailItem.Unlocked || mailItem.ExpiresAt != nil {
		t.Fatalf("mail 项 = %+v", mailItem)
	}
}

// TestHandleToolsListUnconfiguredMail 校验 SMTP 配置不全时 mail 项 configured=false、unlocked 仍为 true。
func TestHandleToolsListUnconfiguredMail(t *testing.T) {
	s := &Server{
		tools: fakeTools{body: `[{"id":"bitwarden","name":"Bitwarden 解锁","configured":false,"unlocked":false,"expiresAt":null}]`},
		mail:  mailer.New(mailer.Options{Cfg: &config.Config{}}),
	}
	rec := httptest.NewRecorder()
	s.handleToolsList(rec, httptest.NewRequest(http.MethodGet, "/api/admin/tools", nil))
	var items []toolListItem
	if err := json.Unmarshal(rec.Body.Bytes(), &items); err != nil {
		t.Fatalf("解析清单失败: %v", err)
	}
	if len(items) != 2 || items[1].Configured || !items[1].Unlocked {
		t.Fatalf("清单 = %+v", items)
	}
}
