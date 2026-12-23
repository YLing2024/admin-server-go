// 本文件负责工具面板清单的聚合：Bitwarden 清单仍由 internal/tools/bitwarden 产出，
// 这里在不改动该包的前提下取回其数组并追加「发邮件」项，保持原有顺序与字段形状。
// 不变量：邮件项固定 unlocked=true、expiresAt=null，configured 只反映 SMTP 配置是否齐全。
package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"

	"admin-server-go/internal/httpx"
	"admin-server-go/internal/tools/mailer"
)

// toolListItem 是 GET /api/admin/tools 的单项形状（与 bitwarden.Tool 的 JSON 字段对齐）。
type toolListItem struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Configured bool   `json:"configured"`
	Unlocked   bool   `json:"unlocked"`
	ExpiresAt  *int64 `json:"expiresAt"`
}

// toolsListCapture 承接被包装的 List 处理器输出：既保留状态码/响应头以便透传错误分支，
// 也保留原始 JSON 以便只追加新项而不重写 Bitwarden 的业务判定。
type toolsListCapture struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (c *toolsListCapture) Header() http.Header {
	if c.header == nil {
		c.header = http.Header{}
	}
	return c.header
}

func (c *toolsListCapture) WriteHeader(status int) {
	if c.status == 0 {
		c.status = status
	}
}

func (c *toolsListCapture) Write(p []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	return c.body.Write(p)
}

// handleToolsList 处理 GET /api/admin/tools：先执行既有 Bitwarden 清单，再追加「发邮件」项。
// 既有清单若返回非 200 则原样透传，避免把错误响应误包装成成功数组。
func (s *Server) handleToolsList(w http.ResponseWriter, r *http.Request) {
	var items []json.RawMessage
	if s.tools != nil {
		capture := &toolsListCapture{}
		s.tools.List(capture, r)
		if capture.status != 0 && capture.status != http.StatusOK {
			for key, values := range capture.header {
				for _, value := range values {
					w.Header().Add(key, value)
				}
			}
			w.WriteHeader(capture.status)
			_, _ = w.Write(capture.body.Bytes())
			return
		}
		if err := json.Unmarshal(capture.body.Bytes(), &items); err != nil {
			httpx.Error(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
	}
	mailItem := toolListItem{
		ID:         mailer.ToolID(),
		Name:       mailer.ToolName(),
		Configured: s.mail != nil && s.mail.Configured(),
		Unlocked:   true,
		ExpiresAt:  nil,
	}
	raw, err := json.Marshal(mailItem)
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	items = append(items, raw)
	httpx.WriteJSON(w, http.StatusOK, items)
}
