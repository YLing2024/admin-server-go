// 本文件负责「推送 → 飞书」通道：取 tenant_access_token（进程内缓存、并发防重复）后
// 以文本消息发送到部署配置的会话（chat_id）。
// 隐私边界：app_secret / tenant_access_token / 消息正文不进日志、审计或响应；
// 取 token 与发消息共用调用方 context 的 15 秒总截止时间。
package push

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"admin-server-go/internal/httpx"
)

const (
	// defaultFeishuBaseURL 是飞书开放平台正式地址；测试可通过 Options.FeishuBaseURL 指向替身。
	defaultFeishuBaseURL = "https://open.feishu.cn"
	// feishuTokenPath 是内部应用换取 tenant_access_token 的固定路径。
	feishuTokenPath = "/open-apis/auth/v3/tenant_access_token/internal"
	// feishuMessagePath 是按 chat_id 发消息的固定路径（查询参数见 feishuMessageQuery）。
	feishuMessagePath = "/open-apis/im/v1/messages"
	// feishuMessageQuery 指定 receive_id 的类型为会话 chat_id。
	feishuMessageQuery = "receive_id_type=chat_id"
	// tokenSafetyMargin 提前 60 秒丢弃缓存 token：飞书 token 有效期约 2 小时，
	// 留出余量避免请求发出时恰好过期导致一次可见失败。
	tokenSafetyMargin = 60 * time.Second
	// maxFeishuTextRunes 是单条飞书文本消息的字符数上限（按 Unicode 字符计）。
	maxFeishuTextRunes = 4000
)

// feishuTokenRequest 是换取 tenant_access_token 的请求体。
type feishuTokenRequest struct {
	AppID     string `json:"app_id"`
	AppSecret string `json:"app_secret"`
}

// feishuTokenResponse 是换取 tenant_access_token 的响应体（只读取必要字段）。
type feishuTokenResponse struct {
	Code              int    `json:"code"`
	TenantAccessToken string `json:"tenant_access_token"`
	Expire            int    `json:"expire"`
}

// feishuMessageRequest 是发送文本消息的请求体；Content 必须是 JSON 字符串。
type feishuMessageRequest struct {
	ReceiveID string `json:"receive_id"`
	MsgType   string `json:"msg_type"`
	Content   string `json:"content"`
}

// feishuMessageResponse 是发送消息的响应体（code != 0 即失败）。
type feishuMessageResponse struct {
	Code int `json:"code"`
}

// SendFeishu 处理 POST /api/admin/tools/push/feishu/send。
// 依次检查飞书配置、按 IP 限流、校验 text（去空白后 1–4000 字符），再在 15 秒内完成取 token 与发消息。
// 失败统一返回 502「飞书推送失败」，不把上游 msg/响应或任何凭据回显给调用方。
func (s *Service) SendFeishu(w http.ResponseWriter, r *http.Request) {
	if !s.ConfiguredFeishu() {
		writeFail(w, http.StatusNotImplemented, "未配置飞书推送")
		return
	}
	if !s.allowRequest(w, r, channelFeishu) {
		return
	}
	text := strings.TrimSpace(httpx.BodyString(httpx.Body(r), "text"))
	if text == "" {
		writeFail(w, http.StatusBadRequest, "消息内容不能为空")
		return
	}
	if runeLen(text) > maxFeishuTextRunes {
		writeFail(w, http.StatusBadRequest, "消息内容不能超过 4000 个字符")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), sendTimeout)
	defer cancel()
	if err := s.pushFeishu(ctx, text); err != nil {
		if s.log != nil {
			// 只记录阶段与不含凭据的失败描述；正文/secret/token 不进日志。
			s.log.Warn("飞书推送失败", "reason", err.Error())
		}
		writeFail(w, http.StatusBadGateway, "飞书推送失败")
		return
	}
	writeOK(w)
}

// pushFeishu 在同一个 context 截止时间内完成取 token 与发消息两步。
func (s *Service) pushFeishu(ctx context.Context, text string) error {
	token, err := s.feishuToken(ctx)
	if err != nil {
		return fmt.Errorf("获取 token：%w", err)
	}
	if err := s.feishuSendMessage(ctx, token, text); err != nil {
		return fmt.Errorf("发送消息：%w", err)
	}
	return nil
}

// feishuToken 返回可用的 tenant_access_token：命中未过期缓存直接复用，
// 否则在互斥锁内请求飞书并按 expire 提前 60 秒记录失效时间，避免并发请求重复取 token。
func (s *Service) feishuToken(ctx context.Context) (string, error) {
	s.tokenMu.Lock()
	defer s.tokenMu.Unlock()
	now := s.now()
	if s.token != "" && now.Before(s.tokenExpiry) {
		return s.token, nil
	}
	cfg := s.cfg
	status, body, err := s.postJSON(ctx, s.feishuBase+feishuTokenPath, nil, feishuTokenRequest{
		AppID:     cfg.FeishuAppID,
		AppSecret: cfg.FeishuAppSecret,
	})
	if err != nil {
		return "", err
	}
	if status < 200 || status >= 300 {
		return "", fmt.Errorf("上游状态码 %d", status)
	}
	var parsed feishuTokenResponse
	if err := decodeJSONBody(body, &parsed); err != nil {
		return "", err
	}
	if parsed.Code != 0 {
		return "", fmt.Errorf("上游业务码 %d", parsed.Code)
	}
	if parsed.TenantAccessToken == "" {
		return "", fmt.Errorf("上游未返回 token")
	}
	s.token = parsed.TenantAccessToken
	s.tokenExpiry = now.Add(time.Duration(parsed.Expire)*time.Second - tokenSafetyMargin)
	return s.token, nil
}

// feishuSendMessage 用给定 token 向配置的 chat_id 发送一条文本消息。
// content 使用 encoding/json 序列化 {"text":...} 后再作为外层 JSON 字符串字段提交，不手拼转义。
func (s *Service) feishuSendMessage(ctx context.Context, token, text string) error {
	content, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		return err
	}
	payload := feishuMessageRequest{
		ReceiveID: s.cfg.FeishuChatID,
		MsgType:   "text",
		Content:   string(content),
	}
	target := s.feishuBase + feishuMessagePath + "?" + feishuMessageQuery
	status, body, err := s.postJSON(ctx, target, map[string]string{
		"Authorization": "Bearer " + token,
	}, payload)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("上游状态码 %d", status)
	}
	var parsed feishuMessageResponse
	if err := decodeJSONBody(body, &parsed); err != nil {
		return err
	}
	if parsed.Code != 0 {
		return fmt.Errorf("上游业务码 %d", parsed.Code)
	}
	return nil
}
