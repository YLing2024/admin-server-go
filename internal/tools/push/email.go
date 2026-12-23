// 本文件负责「推送 → 邮箱」通道的 HTTP 入口与字段校验，复用部署环境内的 SMTP 配置，
// 把用户手填的纯文本邮件交给 sendMail（生产为 smtp.go，测试可注入替身）。
// 不变量与上一轮发邮件工具一致：正文/收件人/主题/口令不进日志、审计或响应；整体 15 秒超时。
package push

import (
	"context"
	"errors"
	"net/http"
	"net/mail"
	"strings"

	"admin-server-go/internal/httpx"
)

const (
	// maxRecipients 是 to + cc 合计上限，防止一次请求被用来做群发放大。
	maxRecipients = 10
	// maxSubjectRunes 是主题字符数上限（按 Unicode 字符而非字节计）。
	maxSubjectRunes = 200
	// maxBodyRunes 是正文纯文本字符数上限（按 Unicode 字符而非字节计）。
	maxBodyRunes = 20000
)

var (
	// errInvalidAddress 表示某个邮箱地址无法被 net/mail 解析。
	errInvalidAddress = errors.New("邮箱地址格式错误")
	// errHeaderInjection 表示收件人或主题含有 CR / LF，会注入额外邮件头。
	errHeaderInjection = errors.New("邮件头包含换行符")
)

// EmailMessage 是已通过请求校验、等待投递的纯文本邮件。
// To / Cc 均为 net/mail 解析后的裸地址；Body 保留原文（可含换行），由投递层编码传输。
type EmailMessage struct {
	To      []string
	Cc      []string
	Subject string
	Body    string
}

// SendEmail 处理 POST /api/admin/tools/push/email/send。
// 鉴权由路由层 authRequired 包装；这里依次做配置检查、按 IP 限流、字段校验与投递。
// 邮件内容与口令绝不写入日志、审计或响应体。
func (s *Service) SendEmail(w http.ResponseWriter, r *http.Request) {
	if !s.ConfiguredEmail() {
		writeFail(w, http.StatusNotImplemented, "未配置邮件发送")
		return
	}
	if !s.allowRequest(w, r, channelEmail) {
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
	if runeLen(subject) > maxSubjectRunes {
		writeFail(w, http.StatusBadRequest, "主题不能超过 200 个字符")
		return
	}
	if text == "" {
		writeFail(w, http.StatusBadRequest, "正文不能为空")
		return
	}
	if runeLen(text) > maxBodyRunes {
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
	msg := EmailMessage{To: to, Cc: cc, Subject: subject, Body: text}
	if err := s.sendMail(ctx, msg); err != nil {
		if s.log != nil {
			// 只记录高层失败原因；不记录主题/正文/收件人/口令。
			s.log.Warn("邮件发送失败", "error", err.Error())
		}
		writeFail(w, http.StatusBadGateway, "邮件发送失败")
		return
	}
	writeOK(w)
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
