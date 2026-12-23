// Package push 实现「工具」面板里的「推送」：一个工具下三个独立通道
// （邮箱 SMTP / 飞书开放平台 / NTFY），各自从部署环境读取配置并独立判定是否可用。
//
// 隐私边界：请求体只在本进程内存停留，不写日志、审计或磁盘；应用密钥、SMTP 口令、
// NTFY 令牌只交给对应的上游请求；对外错误统一收敛为中文高层文案，不回显上游响应。
// 限流与飞书 tenant_access_token 缓存都在进程内完成，不引入 Redis；三通道限流桶互相独立。
package push

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/mail"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"admin-server-go/internal/config"
	"admin-server-go/internal/httpx"
	"admin-server-go/internal/util"
)

const (
	// toolID 是工具清单里的稳定标识，前端按它路由到「推送」页面。
	toolID = "push"
	// toolName 是工具清单里的展示名。
	toolName = "推送"
	// maxAttemptsPerMinute 是同 IP 每通道每窗口最多请求数，超出即 429。
	// 与上一轮邮箱工具保持一致，避免推送接口被用来放大上游调用。
	maxAttemptsPerMinute = 6
	// attemptWindow 是限流滑动窗口长度。
	attemptWindow = time.Minute
	// sendTimeout 覆盖单次推送的全过程（飞书含取 token + 发消息），避免慢上游拖住管理端。
	sendTimeout = 15 * time.Second

	// channelEmail / channelFeishu / channelNtfy 是限流桶的逻辑通道名，互不共享计数。
	channelEmail  = "email"
	channelFeishu = "feishu"
	channelNtfy   = "ntfy"
)

// Options 是装配参数。SendMail / HTTPClient / Now 留出测试注入点，
// 生产使用真实 SMTP、标准 HTTP 客户端与系统时钟。
type Options struct {
	Cfg *config.Config
	Log *slog.Logger
	// SendMail 为空时使用标准库 SMTP 投递；测试注入替身以避免访问网络。
	SendMail func(ctx context.Context, msg EmailMessage) error
	// HTTPClient 为空时使用无全局超时的 http.Client；单次请求由调用方 context 的 15s 截止时间约束。
	HTTPClient *http.Client
	// FeishuBaseURL 仅测试注入替身；为空时使用飞书开放平台正式地址。
	FeishuBaseURL string
	// Now 为空时使用 time.Now。
	Now func() time.Time
}

// Service 提供「推送」工具清单项、通道状态与三个发送接口。限流与 token 缓存只存在进程内。
type Service struct {
	cfg        *config.Config
	log        *slog.Logger
	now        func() time.Time
	sendMail   func(context.Context, EmailMessage) error
	client     *http.Client
	feishuBase string
	limiter    *rateLimiter

	// tokenMu 串行化飞书 tenant_access_token 的读取与刷新，防止并发请求重复取 token。
	// token / tokenExpiry 只在持锁时读写。
	tokenMu     sync.Mutex
	token       string
	tokenExpiry time.Time
}

// New 构造推送服务；未注入 SendMail 时使用真实 SMTP 投递。
func New(opts Options) *Service {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{}
	}
	feishuBase := strings.TrimRight(strings.TrimSpace(opts.FeishuBaseURL), "/")
	if feishuBase == "" {
		feishuBase = defaultFeishuBaseURL
	}
	send := opts.SendMail
	if send == nil {
		send = func(ctx context.Context, msg EmailMessage) error {
			return sendSMTP(ctx, opts.Cfg, msg, now)
		}
	}
	return &Service{
		cfg:        opts.Cfg,
		log:        opts.Log,
		now:        now,
		sendMail:   send,
		client:     client,
		feishuBase: feishuBase,
		limiter:    newRateLimiter(),
	}
}

// ToolID 返回工具清单里的 id，供路由层组装列表时引用。
func ToolID() string { return toolID }

// ToolName 返回工具清单里的展示名。
func ToolName() string { return toolName }

// AnyConfigured 判断三个推送通道中是否至少有一个配置完整，用于工具清单的 configured 字段。
func (s *Service) AnyConfigured() bool {
	return s.ConfiguredEmail() || s.ConfiguredFeishu() || s.ConfiguredNtfy()
}

// Status 处理 GET /api/admin/tools/push/status：返回三个通道各自的配置状态，不暴露任何配置值。
func (s *Service) Status(w http.ResponseWriter, _ *http.Request) {
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"email":  map[string]any{"configured": s.ConfiguredEmail()},
		"feishu": map[string]any{"configured": s.ConfiguredFeishu()},
		"ntfy":   map[string]any{"configured": s.ConfiguredNtfy()},
	})
}

// ConfiguredEmail 判断邮箱通道配置是否完整且合法：HOST / PORT / USERNAME / PASSWORD / FROM 缺一不可，
// 端口必须在 1–65535，主机不得含空白/控制字符，发件地址必须可被 net/mail 解析。
// 非法配置不阻断进程启动，只让该通道返回 501。
func (s *Service) ConfiguredEmail() bool {
	cfg := s.cfg
	if cfg == nil {
		return false
	}
	if cfg.MailSMTPHost == "" || !validHost(cfg.MailSMTPHost) {
		return false
	}
	if cfg.MailSMTPPort < 1 || cfg.MailSMTPPort > 65535 {
		return false
	}
	if cfg.MailUsername == "" || cfg.MailPassword == "" || cfg.MailFrom == "" {
		return false
	}
	if strings.ContainsAny(cfg.MailFrom, "\r\n") || strings.ContainsAny(cfg.MailFromName, "\r\n") {
		return false
	}
	addr, err := mail.ParseAddress(cfg.MailFrom)
	if err != nil || addr.Address != cfg.MailFrom {
		return false
	}
	return true
}

// ConfiguredFeishu 判断飞书通道配置是否完整：APP_ID / APP_SECRET / CHAT_ID 均非空，
// 且 ID / 会话标识不含换行或控制字符。
func (s *Service) ConfiguredFeishu() bool {
	cfg := s.cfg
	if cfg == nil {
		return false
	}
	if cfg.FeishuAppID == "" || cfg.FeishuAppSecret == "" || cfg.FeishuChatID == "" {
		return false
	}
	if strings.TrimSpace(cfg.FeishuAppSecret) == "" {
		return false
	}
	return validIdentifier(cfg.FeishuAppID) && validTokenText(cfg.FeishuAppSecret) && validIdentifier(cfg.FeishuChatID)
}

// ConfiguredNtfy 判断 NTFY 通道配置是否完整：BASE_URL 必须是 http/https 地址且无空白/控制字符，
// TOPIC 非空且不含路径分隔或空白，TOKEN 非空且不含换行/控制字符（防请求头注入）。
func (s *Service) ConfiguredNtfy() bool {
	cfg := s.cfg
	if cfg == nil {
		return false
	}
	if cfg.NtfyBaseURL == "" || cfg.NtfyTopic == "" || cfg.NtfyToken == "" {
		return false
	}
	if strings.TrimSpace(cfg.NtfyToken) == "" || !validTokenText(cfg.NtfyToken) || !validTopic(cfg.NtfyTopic) {
		return false
	}
	u, err := url.Parse(cfg.NtfyBaseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return false
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	return true
}

// validHost 拒绝含空白、控制字符或路径分隔符的主机名，避免被拼进地址/邮件头时产生歧义。
func validHost(host string) bool {
	if host == "" {
		return false
	}
	for _, r := range host {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r == '/' {
			return false
		}
	}
	return true
}

// validTokenText 拒绝空串或含空白/控制字符的凭据/标识，避免 JSON 或请求头里被注入额外字段。
// 这里只做结构防御，不改变原值（口令类字段可能含普通空格，原样透传即可）。
func validTokenText(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if r == '\r' || r == '\n' || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// validIdentifier 拒绝含空白、控制字符或路径分隔符的应用 ID / 会话 ID。
func validIdentifier(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r == '/' {
			return false
		}
	}
	return true
}

// validTopic 拒绝含空白、控制字符或路径分隔符的 NTFY 主题，避免拼进 URL 路径时越界。
func validTopic(topic string) bool {
	return validIdentifier(topic)
}

// allowRequest 在已完成通道配置检查后执行同 IP 每通道限流；被限流时写 429 并返回 false。
// 校验失败也计入（与上一轮邮件工具一致），避免用无效请求绕过限流探测。
func (s *Service) allowRequest(w http.ResponseWriter, r *http.Request, channel string) bool {
	retryAfter, ok := s.limiter.allow(channel, util.ClientIP(r), s.now())
	if ok {
		return true
	}
	httpx.WriteJSON(w, http.StatusTooManyRequests, map[string]any{
		"ok":         false,
		"error":      "发送过于频繁，请稍后再试",
		"retryAfter": retryAfter,
	})
	return false
}

// rateLimiter 是进程内按「通道 + IP」隔离的滑动窗口计数器。
// 每个通道单独一个 IP 列表，互不消耗额度；过期时间戳只在对应键被访问时清理。
type rateLimiter struct {
	mu       sync.Mutex
	attempts map[string]map[string][]time.Time
}

// newRateLimiter 构造空的限流器。
func newRateLimiter() *rateLimiter {
	return &rateLimiter{attempts: map[string]map[string][]time.Time{}}
}

// allow 记录一次尝试并判断是否放行：窗口内前 6 次放行，第 7 次返回 false 与建议重试秒数。
func (l *rateLimiter) allow(channel, ip string, now time.Time) (int, bool) {
	cutoff := now.Add(-attemptWindow)
	l.mu.Lock()
	defer l.mu.Unlock()
	byIP := l.attempts[channel]
	if byIP == nil {
		byIP = map[string][]time.Time{}
		l.attempts[channel] = byIP
	}
	list := byIP[ip]
	kept := list[:0]
	for _, t := range list {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= maxAttemptsPerMinute {
		retry := int(kept[0].Add(attemptWindow).Sub(now).Seconds())
		if retry < 1 {
			retry = 1
		}
		byIP[ip] = kept
		return retry, false
	}
	kept = append(kept, now)
	byIP[ip] = kept
	return 0, true
}

// writeFail 输出带 ok=false 的中文错误响应。
func writeFail(w http.ResponseWriter, status int, msg string) {
	httpx.WriteJSON(w, status, map[string]any{"ok": false, "error": msg})
}

// writeOK 输出推送成功响应。
func writeOK(w http.ResponseWriter) {
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// maxUpstreamBodyBytes 是读取上游响应体的上限（64 KiB）：飞书确认体很小，
// 限制上限避免异常上游用无限响应拖住内存；超过即按上游失败处理。
const maxUpstreamBodyBytes = 64 * 1024

// postJSON 以 JSON 方式 POST 到上游并返回状态码与受限长度的响应体。
// 错误文案不包含请求地址/凭据或上游原文，调用方统一映射为 502；请求头按需传入（如 Authorization）。
func (s *Service) postJSON(ctx context.Context, target string, headers map[string]string, payload any) (int, []byte, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return 0, nil, errors.New("编码上游请求失败")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(data))
	if err != nil {
		return 0, nil, errors.New("构造上游请求失败")
	}
	req.Header.Set("Content-Type", "application/json")
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, nil, errors.New("请求上游失败")
	}
	defer func() { _ = resp.Body.Close() }()
	// 多读 1 字节用于判断超限；不把上游正文拼进错误信息，避免回显。
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamBodyBytes+1))
	if err != nil {
		return resp.StatusCode, nil, errors.New("读取上游响应失败")
	}
	if len(body) > maxUpstreamBodyBytes {
		return resp.StatusCode, nil, errors.New("上游响应过大")
	}
	return resp.StatusCode, body, nil
}

// decodeJSONBody 把受限长度的响应体解析为 v；解码失败返回错误且不携带原始响应内容。
func decodeJSONBody(data []byte, v any) error {
	if err := json.Unmarshal(data, v); err != nil {
		return errors.New("上游响应不是合法 JSON")
	}
	return nil
}

// runeLen 返回字符串的 Unicode 字符数，用于校验长度上限（按字符而非字节）。
func runeLen(s string) int {
	return utf8.RuneCountInString(s)
}
