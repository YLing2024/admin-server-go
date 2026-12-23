// 本文件负责把已校验的邮件编码为 RFC 5322 文本并经 net/smtp 投递。
// 与 HTTP 层解耦：单测可直接验证 Message-ID 唯一性、主题编码与正文传输编码，不访问网络。
//
// 传输口径：465 端口用隐式 TLS（SMTPS），其余端口先明文连接再强制 STARTTLS；
// 整次会话受调用方 context 的 15s 截止时间约束，任何阶段失败都返回不含邮件正文/口令的错误。
package push

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/smtp"
	"strconv"
	"strings"
	"time"

	"admin-server-go/internal/config"
)

// base64LineLength 是 RFC 2045 对传输编码行的长度上限，避免部分 MTA 截断超长行。
const base64LineLength = 76

// sendSMTP 通过 net/smtp 投递一封已校验邮件。调用方需保证 Configured() 为真。
// ctx 未带截止时间时补 15s；连接/TLS/认证/DATA 全过程共用该截止时间。
func sendSMTP(ctx context.Context, cfg *config.Config, msg EmailMessage, now func() time.Time) error {
	if cfg == nil {
		return errors.New("缺少 SMTP 配置")
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, sendTimeout)
		defer cancel()
	}
	raw, err := buildMessage(cfg, msg, now())
	if err != nil {
		return err
	}

	addr := net.JoinHostPort(cfg.MailSMTPHost, strconv.Itoa(cfg.MailSMTPPort))
	tlsConfig := &tls.Config{
		ServerName: cfg.MailSMTPHost,
		MinVersion: tls.VersionTLS12,
	}
	dialer := &net.Dialer{Timeout: sendTimeout}
	var conn net.Conn
	if cfg.MailSMTPPort == 465 {
		d := &tls.Dialer{NetDialer: dialer, Config: tlsConfig}
		conn, err = d.DialContext(ctx, "tcp", addr)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("连接 SMTP 服务器失败：%w", err)
	}
	defer func() { _ = conn.Close() }()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	// ctx 取消时关闭连接，让阻塞在协议读写上的 net/smtp 调用尽快返回。
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	client, err := smtp.NewClient(conn, cfg.MailSMTPHost)
	if err != nil {
		return fmt.Errorf("SMTP 握手失败：%w", err)
	}
	if cfg.MailSMTPPort != 465 {
		if err := client.StartTLS(tlsConfig); err != nil {
			_ = client.Close()
			return fmt.Errorf("SMTP STARTTLS 失败：%w", err)
		}
	}
	if err := client.Auth(smtp.PlainAuth("", cfg.MailUsername, cfg.MailPassword, cfg.MailSMTPHost)); err != nil {
		_ = client.Close()
		return fmt.Errorf("SMTP 认证失败：%w", err)
	}
	if err := client.Mail(cfg.MailFrom); err != nil {
		_ = client.Close()
		return fmt.Errorf("SMTP 发件人声明失败：%w", err)
	}
	for _, rcpt := range append(append([]string{}, msg.To...), msg.Cc...) {
		if err := client.Rcpt(rcpt); err != nil {
			_ = client.Close()
			return fmt.Errorf("SMTP 收件人声明失败：%w", err)
		}
	}
	writer, err := client.Data()
	if err != nil {
		_ = client.Close()
		return fmt.Errorf("SMTP 进入正文阶段失败：%w", err)
	}
	if _, err := writer.Write(raw); err != nil {
		_ = writer.Close()
		_ = client.Close()
		return fmt.Errorf("SMTP 写入正文失败：%w", err)
	}
	if err := writer.Close(); err != nil {
		_ = client.Close()
		return fmt.Errorf("SMTP 提交正文失败：%w", err)
	}
	// 正文已被服务器接受；QUIT 失败不改变投递结果。
	_ = client.Quit()
	return nil
}

// buildMessage 生成完整 RFC 5322 纯文本邮件：主题与显示名用 RFC 2047 Q 编码，
// 正文用 base64 传输编码，带 Date / Message-ID / MIME-Version 头。
// 这里再做一次换行符防御检查，避免绕过 HTTP 校验的调用把 CR/LF 拼进邮件头。
func buildMessage(cfg *config.Config, msg EmailMessage, now time.Time) ([]byte, error) {
	if cfg == nil {
		return nil, errors.New("缺少 SMTP 配置")
	}
	if strings.ContainsAny(msg.Subject, "\r\n") || strings.ContainsAny(cfg.MailFrom, "\r\n") ||
		strings.ContainsAny(cfg.MailFromName, "\r\n") {
		return nil, errors.New("邮件头包含非法换行符")
	}
	for _, list := range [][]string{msg.To, msg.Cc} {
		for _, addr := range list {
			if addr == "" || strings.ContainsAny(addr, "\r\n") {
				return nil, errors.New("收件人地址非法")
			}
		}
	}
	messageID, err := newMessageID(cfg, now)
	if err != nil {
		return nil, err
	}

	from := cfg.MailFrom
	if cfg.MailFromName != "" {
		from = mime.QEncoding.Encode("utf-8", cfg.MailFromName) + " <" + cfg.MailFrom + ">"
	}
	var b strings.Builder
	b.WriteString("From: ")
	b.WriteString(from)
	b.WriteString("\r\n")
	b.WriteString("To: ")
	b.WriteString(strings.Join(msg.To, ", "))
	b.WriteString("\r\n")
	if len(msg.Cc) > 0 {
		b.WriteString("Cc: ")
		b.WriteString(strings.Join(msg.Cc, ", "))
		b.WriteString("\r\n")
	}
	b.WriteString("Subject: ")
	b.WriteString(mime.QEncoding.Encode("utf-8", msg.Subject))
	b.WriteString("\r\n")
	b.WriteString("Date: ")
	b.WriteString(now.Format(time.RFC1123Z))
	b.WriteString("\r\n")
	b.WriteString("Message-ID: ")
	b.WriteString(messageID)
	b.WriteString("\r\n")
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/plain; charset=UTF-8\r\n")
	b.WriteString("Content-Transfer-Encoding: base64\r\n")
	b.WriteString("\r\n")
	b.WriteString(encodeBase64Lines(msg.Body))
	b.WriteString("\r\n")
	return []byte(b.String()), nil
}

// newMessageID 生成全局唯一的 Message-ID：时间戳 + 16 字节随机数 + 发件域。
// 随机段让同一纳秒内的并发发送也不会撞号，便于收件方/日志关联去重。
func newMessageID(cfg *config.Config, now time.Time) (string, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", fmt.Errorf("生成 Message-ID 失败：%w", err)
	}
	domain := cfg.MailSMTPHost
	if at := strings.LastIndexByte(cfg.MailFrom, '@'); at >= 0 && at+1 < len(cfg.MailFrom) {
		domain = cfg.MailFrom[at+1:]
	}
	return fmt.Sprintf("<%d.%s@%s>", now.UnixNano(), hex.EncodeToString(random[:]), domain), nil
}

// encodeBase64Lines 把正文编码为 base64 并按 76 字符换行（CRLF），保证长正文符合 RFC 2045。
func encodeBase64Lines(body string) string {
	encoded := base64.StdEncoding.EncodeToString([]byte(body))
	if len(encoded) <= base64LineLength {
		return encoded
	}
	var b strings.Builder
	for i := 0; i < len(encoded); i += base64LineLength {
		if i > 0 {
			b.WriteString("\r\n")
		}
		end := i + base64LineLength
		if end > len(encoded) {
			end = len(encoded)
		}
		b.WriteString(encoded[i:end])
	}
	return b.String()
}
