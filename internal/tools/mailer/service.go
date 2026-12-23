// Package mailer 实现「工具」面板里的「发邮件」：用部署环境注入的 SMTP 配置把用户手填的
// 纯文本邮件发出去。
//
// 隐私边界：请求体只在本进程内存停留，不写日志、审计或磁盘；SMTP 口令只交给认证过程；
// 对外错误统一收敛为中文高层文案，不回显上游响应；同 IP 限流在进程内完成（不引 Redis）。
package mailer

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/mail"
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
	// name 是工具清单里的展示名。
	name = "发邮件"
	// toolID 是工具清单里的稳定标识，前端按它路由到对应页面。
	toolID = "mail"
	// maxRecipients 是 to + cc 合计上限，防止一次请求被用来做群发放大。
	maxRecipients = 10
	// maxSubjectRunes 是主题字符数上限（按 Unicode 字符而非字节计）。
	maxSubjectRunes = 200
	// maxBodyRunes 是正文纯文本字符数上限（按 Unicode 字符而非字节计）。
	maxBodyRunes = 20000
	// maxAttemptsPerMinute 是同 IP 每窗口最多请求数，超出即 429。
	maxAttemptsPerMinute = 6
	// attemptWindow 是限流滑动窗口长度。
	attemptWindow = time.Minute
	// sendTimeout 覆盖整次 SMTP 投递（连接、TLS、认证、DATA），避免慢上游拖住管理端。
	sendTimeout = 15 * time.Second
)

var (
	// errInvalidAddress 表示某个邮箱地址无法被 net/mail 解析。
	errInvalidAddress = errors.New("邮箱地址格式错误")
	// errHeaderInjection 表示收件人或主题含有 CR / LF，会注入额外邮件头。
	errHeaderInjection = errors.New("邮件头包含换行符")
)

// Message 是已通过请求校验、等待投递的纯文本邮件。
// To / Cc 均为 net/mail 解析后的裸地址；Body 保留原文（可含换行），由投递层编码传输。
type Message struct {
	To      []string
	Cc      []string
	Subject string
	Body    string
}

// Options 是装配参数。SendMail 与 Now 留出测试注入点，生产使用真实 SMTP 与系统时钟。
type Options struct {
	Cfg *config.Config
	Log *slog.Logger
	// SendMail 为空时使用标准库 SMTP 投递；测试注入替身以避免访问网络。
	SendMail func(ctx context.Context, msg Message) error
	// Now 为空时使用 time.Now。
	Now func() time.Time
}

// Service 提供工具清单里的邮件项与发信接口。限流状态只存在进程内。
type Service struct {
	cfg      *config.Config
	log      *slog.Logger
	sendMail func(context.Context, Message) error
	now      func() time.Time

	mu       sync.Mutex
	attempts map[string][]time.Time
}

// New 构造服务；未注入 SendMail 时使用真实 SMTP 投递。
func New(opts Options) *Service {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	send := opts.SendMail
	if send == nil {
		send = func(ctx context.Context, msg Message) error {
			return sendSMTP(ctx, opts.Cfg, msg, now)
		}
	}
	return &Service{
		cfg:      opts.Cfg,
		log:      opts.Log,
		sendMail: send,
		now:      now,
		attempts: map[string][]time.Time{},
	}
}

// ToolID 返回工具清单里的 id，供路由层组装列表时引用。
func ToolID() string { return toolID }

// ToolName 返回工具清单里的展示名。
func ToolName() string { return name }

// Configured 判断邮件工具配置是否完整且合法：HOST/PORT/USERNAME/PASSWORD/FROM 缺一不可，
// 端口必须在 1–65535，主机不得含空白/控制字符，发件地址必须可被 net/mail 解析。
// 非法配置不阻断进程启动，只让该工具显示未配置且发送接口返回 501。
func (s *Service) Configured() bool {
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

// Send 处理 POST /api/admin/tools/mail/send。
// 鉴权由路由层 authRequired 包装；这里依次做配置检查、按 IP 限流、字段校验与投递。
// 邮件内容与口令绝不写入日志、审计或响应体。
func (s *Service) Send(w http.ResponseWriter, r *http.Request) {
	if !s.Configured() {
		writeFail(w, http.StatusNotImplemented, "未配置邮件发送")
		return
	}
	ip := util.ClientIP(r)
	if retryAfter, ok := s.allowAttempt(ip); !ok {
		httpx.WriteJSON(w, http.StatusTooManyRequests, map[string]any{
			"ok":         false,
			"error":      "发送过于频繁，请稍后再试",
			"retryAfter": retryAfter,
		})
		return
	}

	body := httpx.Body(r)
	rawTo := httpx.BodyString(body, "to")
	rawCc := httpx.BodyString(body, "cc")
	rawSubject := httpx.BodyString(body, "subject")
	text := httpx.BodyString(body, "body")

	if strings.ContainsAny(rawSubject, "\r\n") {
		writeFail(w, http.StatusBadRequest, "主题不能包含换行符")
		return
	}
	subject := strings.TrimSpace(rawSubject)
	if subject == "" {
		writeFail(w, http.StatusBadRequest, "主题不能为空")
		return
	}
	if utf8.RuneCountInString(subject) > maxSubjectRunes {
		writeFail(w, http.StatusBadRequest, "主题不能超过 200 个字符")
		return
	}
	if text == "" {
		writeFail(w, http.StatusBadRequest, "正文不能为空")
		return
	}
	if utf8.RuneCountInString(text) > maxBodyRunes {
		writeFail(w, http.StatusBadRequest, "正文不能超过 20000 个字符")
		return
	}

	to, err := parseAddresses(rawTo)
	if err != nil {
		if errors.Is(err, errHeaderInjection) {
			writeFail(w, http.StatusBadRequest, "收件人不能包含换行符")
		} else {
			writeFail(w, http.StatusBadRequest, "收件人地址格式错误")
		}
		return
	}
	if len(to) == 0 {
		writeFail(w, http.StatusBadRequest, "收件人不能为空")
		return
	}
	cc, err := parseAddresses(rawCc)
	if err != nil {
		if errors.Is(err, errHeaderInjection) {
			writeFail(w, http.StatusBadRequest, "抄送不能包含换行符")
		} else {
			writeFail(w, http.StatusBadRequest, "抄送地址格式错误")
		}
		return
	}
	if len(to)+len(cc) > maxRecipients {
		writeFail(w, http.StatusBadRequest, "收件人总数不能超过 10 个")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), sendTimeout)
	defer cancel()
	msg := Message{To: to, Cc: cc, Subject: subject, Body: text}
	if err := s.sendMail(ctx, msg); err != nil {
		if s.log != nil {
			// 只记录高层失败原因；不记录主题/正文/收件人/口令。
			s.log.Warn("邮件发送失败", "error", err.Error())
		}
		writeFail(w, http.StatusBadGateway, "邮件发送失败")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// parseAddresses 按逗号/分号拆分地址列表并逐个用 net/mail 校验；空地址项忽略。
// 任何地址含 CR/LF 直接拒绝，防止邮件头注入；返回裸地址（丢弃显示名，避免二次编码风险）。
func parseAddresses(raw string) ([]string, error) {
	if strings.ContainsAny(raw, "\r\n") {
		return nil, errHeaderInjection
	}
	parts := strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ';' })
	addrs := make([]string, 0, len(parts))
	for _, part := range parts {
		item := strings.TrimSpace(part)
		if item == "" {
			continue
		}
		addr, err := mail.ParseAddress(item)
		if err != nil || addr.Address == "" || strings.ContainsAny(addr.Address, "\r\n") {
			return nil, errInvalidAddress
		}
		addrs = append(addrs, addr.Address)
	}
	return addrs, nil
}

// allowAttempt 是进程内滑动窗口限流：窗口内前 6 次放行，第 7 次返回 false 与建议重试秒数。
// 校验失败也计入，避免用无效请求绕过限流探测；过期项只在请求该 IP 时清理。
func (s *Service) allowAttempt(ip string) (int, bool) {
	now := s.now()
	cutoff := now.Add(-attemptWindow)
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.attempts[ip]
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
		s.attempts[ip] = kept
		return retry, false
	}
	kept = append(kept, now)
	s.attempts[ip] = kept
	return 0, true
}

// writeFail 输出带 ok=false 的中文错误响应。
func writeFail(w http.ResponseWriter, status int, msg string) {
	httpx.WriteJSON(w, status, map[string]any{"ok": false, "error": msg})
}
