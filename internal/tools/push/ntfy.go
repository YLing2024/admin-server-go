// 本文件负责「推送 → NTFY」通道：把标题/正文/优先级/标签/Markdown 开关组装为 JSON，
// 带 Bearer 令牌 POST 到部署配置的 NTFY 基址根路径（与 /root/.hermes/scripts/ntfy_push.py 一致）。
// 隐私边界：令牌与正文不进日志、审计或响应；失败统一 502 高层文案，不记录也不回显上游响应。
package push

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"

	"admin-server-go/internal/httpx"
)

const (
	// maxNtfyTitleRunes 是通知标题字符数上限（按 Unicode 字符计）。
	maxNtfyTitleRunes = 200
	// maxNtfyMessageRunes 是通知正文字符数上限（按 Unicode 字符计）。
	maxNtfyMessageRunes = 4000
	// maxNtfyTags 是一次通知最多携带的标签数，防止载荷无意义膨胀。
	maxNtfyTags = 10
	// defaultNtfyPriority 是未传 priority 时的默认优先级（ntfy 的 default 档）。
	defaultNtfyPriority = 3
)

// ntfyPayload 是 NTFY JSON 发布格式；tags / markdown 缺省或为 false 时省略，
// 与 ntfy_push.py 只在开启 Markdown 时写入 `"markdown": true` 的行为保持一致。
type ntfyPayload struct {
	Topic    string   `json:"topic"`
	Title    string   `json:"title"`
	Message  string   `json:"message"`
	Priority int      `json:"priority"`
	Tags     []string `json:"tags,omitempty"`
	Markdown bool     `json:"markdown,omitempty"`
}

// SendNtfy 处理 POST /api/admin/tools/push/ntfy/send。
// 依次检查 NTFY 配置、按 IP 限流、校验字段，再在 15 秒内 POST 到 `{base}/`；
// 上游非 2xx 或网络失败统一返回 502「NTFY 推送失败」。
func (s *Service) SendNtfy(w http.ResponseWriter, r *http.Request) {
	if !s.ConfiguredNtfy() {
		writeFail(w, http.StatusNotImplemented, "未配置 NTFY 推送")
		return
	}
	if !s.allowRequest(w, r, channelNtfy) {
		return
	}

	body := httpx.Body(r)
	title := strings.TrimSpace(httpx.BodyString(body, "title"))
	if title == "" {
		writeFail(w, http.StatusBadRequest, "标题不能为空")
		return
	}
	if runeLen(title) > maxNtfyTitleRunes {
		writeFail(w, http.StatusBadRequest, "标题不能超过 200 个字符")
		return
	}
	message := httpx.BodyString(body, "message")
	if strings.TrimSpace(message) == "" {
		writeFail(w, http.StatusBadRequest, "正文不能为空")
		return
	}
	if runeLen(message) > maxNtfyMessageRunes {
		writeFail(w, http.StatusBadRequest, "正文不能超过 4000 个字符")
		return
	}
	priority, ok := parseNtfyPriority(body)
	if !ok {
		writeFail(w, http.StatusBadRequest, "优先级必须是 1–5 的整数")
		return
	}
	tags, ok := parseNtfyTags(body)
	if !ok {
		writeFail(w, http.StatusBadRequest, "标签格式错误或超过 10 个")
		return
	}
	markdown, ok := parseNtfyMarkdown(body)
	if !ok {
		writeFail(w, http.StatusBadRequest, "Markdown 开关必须是布尔值")
		return
	}

	payload := ntfyPayload{
		Topic:    s.cfg.NtfyTopic,
		Title:    title,
		Message:  message,
		Priority: priority,
		Tags:     tags,
		Markdown: markdown,
	}
	ctx, cancel := context.WithTimeout(r.Context(), sendTimeout)
	defer cancel()
	status, _, err := s.postJSON(ctx, strings.TrimRight(s.cfg.NtfyBaseURL, "/")+"/", map[string]string{
		"Authorization": "Bearer " + s.cfg.NtfyToken,
	}, payload)
	if err != nil || status < 200 || status >= 300 {
		if s.log != nil {
			// 只记录高层原因（状态码/网络阶段），不记录令牌或通知正文。
			reason := "上游请求失败"
			if err == nil {
				reason = fmt.Sprintf("上游状态码 %d", status)
			}
			s.log.Warn("NTFY 推送失败", "reason", reason)
		}
		writeFail(w, http.StatusBadGateway, "NTFY 推送失败")
		return
	}
	writeOK(w)
}

// parseNtfyPriority 解析可选 priority：缺省为 3；出现时必须是 1–5 的整数。
// 同时接受 JSON 数字（解码后为 float64）与测试直接注入的整型；小数、越界、非数字一律拒绝。
func parseNtfyPriority(body map[string]any) (int, bool) {
	raw, exists := httpx.BodyRaw(body, "priority")
	if !exists {
		return defaultNtfyPriority, true
	}
	switch v := raw.(type) {
	case int:
		return validPriority(v)
	case int64:
		if v < math.MinInt32 || v > math.MaxInt32 {
			return 0, false
		}
		return validPriority(int(v))
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || v != math.Trunc(v) {
			return 0, false
		}
		return validPriority(int(v))
	case json.Number:
		n, err := strconv.Atoi(v.String())
		if err != nil {
			return 0, false
		}
		return validPriority(n)
	default:
		return 0, false
	}
}

// validPriority 校验优先级范围 1–5。
func validPriority(n int) (int, bool) {
	if n < 1 || n > 5 {
		return 0, false
	}
	return n, true
}

// parseNtfyTags 解析可选 tags：只接受字符串，按逗号拆分并去空白，忽略空项，最多 10 个。
func parseNtfyTags(body map[string]any) ([]string, bool) {
	raw, exists := httpx.BodyRaw(body, "tags")
	if !exists || raw == nil {
		return nil, true
	}
	text, ok := raw.(string)
	if !ok {
		return nil, false
	}
	parts := strings.Split(text, ",")
	tags := make([]string, 0, len(parts))
	for _, part := range parts {
		item := strings.TrimSpace(part)
		if item == "" {
			continue
		}
		tags = append(tags, item)
		if len(tags) > maxNtfyTags {
			return nil, false
		}
	}
	if len(tags) == 0 {
		return nil, true
	}
	return tags, true
}

// parseNtfyMarkdown 解析可选 markdown：缺省 true；出现时必须为布尔值。
func parseNtfyMarkdown(body map[string]any) (bool, bool) {
	raw, exists := httpx.BodyRaw(body, "markdown")
	if !exists {
		return true, true
	}
	value, ok := raw.(bool)
	if !ok {
		return false, false
	}
	return value, true
}
