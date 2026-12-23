package config

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

// loadWith 用最小可用环境跑 Load（DB_USER 必填），供终端开关用例复用。
func loadWith(t *testing.T, env map[string]string) *Config {
	t.Helper()
	env["DB_USER"] = "test"
	cfg, err := Load(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("Load 失败: %v", err)
	}
	return cfg
}

// TestParseTermUnlock 覆盖 ADMIN_TERM_UNLOCK 的取值口径：缺省与 password 保留口令门，
// off 关闭，大小写与首尾空白不敏感，非法值回落 password。
func TestParseTermUnlock(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want TermUnlockMode
	}{
		{"缺省", "", TermUnlockPassword},
		{"password", "password", TermUnlockPassword},
		{"off", "off", TermUnlockOff},
		{"大小写不敏感", "OFF", TermUnlockOff},
		{"去首尾空白", " off ", TermUnlockOff},
		{"非法值回落", "disabled", TermUnlockPassword},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := parseTermUnlock(c.raw); got != c.want {
				t.Fatalf("parseTermUnlock(%q) = %q, want %q", c.raw, got, c.want)
			}
		})
	}
}

// TestLoadTermUnlockField 校验 Config 字段接线：未设置 → password；off → off。
func TestLoadTermUnlockField(t *testing.T) {
	if cfg := loadWith(t, map[string]string{}); cfg.TermUnlock != TermUnlockPassword {
		t.Fatalf("未设置时 TermUnlock = %q, want %q", cfg.TermUnlock, TermUnlockPassword)
	}
	if cfg := loadWith(t, map[string]string{"ADMIN_TERM_UNLOCK": "off"}); cfg.TermUnlock != TermUnlockOff {
		t.Fatalf("off 时 TermUnlock = %q, want %q", cfg.TermUnlock, TermUnlockOff)
	}
}

// TestLoadProbeIntervalSec 校验采样间隔默认 1 秒、显式值生效、0/负数/非法值回落 1。
func TestLoadProbeIntervalSec(t *testing.T) {
	cases := []struct {
		raw  string
		want int
	}{
		{"", 1},
		{"3", 3},
		{"0", 1},
		{"-2", 1},
		{"abc", 1},
	}
	for _, c := range cases {
		if got := loadWith(t, map[string]string{"PROBE_INTERVAL_SEC": c.raw}).ProbeIntervalSec; got != c.want {
			t.Errorf("PROBE_INTERVAL_SEC=%q → %d，want %d", c.raw, got, c.want)
		}
	}
}

// TestLoadBitwardenFields 校验 Bitwarden 三项必填与会话文件默认值/覆盖。
func TestLoadBitwardenFields(t *testing.T) {
	cfg := loadWith(t, map[string]string{
		"BITWARDEN_SERVER":    "https://vault.example.com/",
		"BITWARDEN_EMAIL":     "user@example.com",
		"BITWARDEN_DEVICE_ID": "device-1",
	})
	if cfg.BitwardenServer != "https://vault.example.com" {
		t.Fatalf("BitwardenServer = %q（应去掉尾部斜杠）", cfg.BitwardenServer)
	}
	if cfg.BitwardenEmail != "user@example.com" || cfg.BitwardenDeviceID != "device-1" {
		t.Fatalf("BitwardenEmail/DeviceID = %q/%q", cfg.BitwardenEmail, cfg.BitwardenDeviceID)
	}
	if !strings.HasSuffix(cfg.BitwardenSessionFile, ".bw_session") {
		t.Fatalf("默认会话文件 = %q", cfg.BitwardenSessionFile)
	}
	custom := loadWith(t, map[string]string{"BITWARDEN_SESSION_FILE": "/tmp/example-bw-session"})
	if custom.BitwardenSessionFile != "/tmp/example-bw-session" {
		t.Fatalf("会话文件覆盖 = %q", custom.BitwardenSessionFile)
	}
}

// TestLoadMailFields 校验邮件工具环境变量：端口默认 465、显式端口生效、非法端口记 0（判未配置），
// 其余字段去空白而口令原样保留；缺失字段不影响 Load 本身。
func TestLoadMailFields(t *testing.T) {
	cfg := loadWith(t, map[string]string{})
	if cfg.MailSMTPPort != 465 || cfg.MailSMTPHost != "" || cfg.MailUsername != "" ||
		cfg.MailPassword != "" || cfg.MailFrom != "" || cfg.MailFromName != "" {
		t.Fatalf("缺省邮件配置不符合预期: %+v", cfg)
	}

	cfg = loadWith(t, map[string]string{
		"ADMIN_MAIL_SMTP_HOST": " smtp.example.com ",
		"ADMIN_MAIL_SMTP_PORT": "587",
		"ADMIN_MAIL_USERNAME":  " user@example.com ",
		"ADMIN_MAIL_PASSWORD":  " auth code ",
		"ADMIN_MAIL_FROM":      " user@example.com ",
		"ADMIN_MAIL_FROM_NAME": " 发信人 ",
	})
	if cfg.MailSMTPHost != "smtp.example.com" || cfg.MailSMTPPort != 587 ||
		cfg.MailUsername != "user@example.com" || cfg.MailPassword != " auth code " ||
		cfg.MailFrom != "user@example.com" || cfg.MailFromName != "发信人" {
		t.Fatalf("显式邮件配置解析错误: %+v", cfg)
	}

	for _, raw := range []string{"0", "65536", "abc", "-1"} {
		cfg = loadWith(t, map[string]string{"ADMIN_MAIL_SMTP_PORT": raw})
		if cfg.MailSMTPPort != 0 {
			t.Errorf("ADMIN_MAIL_SMTP_PORT=%q → %d，want 0", raw, cfg.MailSMTPPort)
		}
	}
}

// TestLoadPushFields 校验飞书 / NTFY 推送环境变量：缺省全空（不硬编码地址与凭据），
// ID / 目标地址去空白、NTFY 基址去尾部斜杠，密钥 / 令牌原样保留。
func TestLoadPushFields(t *testing.T) {
	cfg := loadWith(t, map[string]string{})
	if cfg.FeishuAppID != "" || cfg.FeishuAppSecret != "" || cfg.FeishuChatID != "" ||
		cfg.NtfyBaseURL != "" || cfg.NtfyTopic != "" || cfg.NtfyToken != "" {
		t.Fatalf("缺省推送配置应全为空: %+v", cfg)
	}

	cfg = loadWith(t, map[string]string{
		"ADMIN_FEISHU_APP_ID":     " cli_example ",
		"ADMIN_FEISHU_APP_SECRET": " secret-value ",
		"ADMIN_FEISHU_CHAT_ID":    " oc_example ",
		"ADMIN_NTFY_BASE_URL":     " https://ntfy.example.com/ ",
		"ADMIN_NTFY_TOPIC":        " server ",
		"ADMIN_NTFY_TOKEN":        " tk_token ",
	})
	if cfg.FeishuAppID != "cli_example" || cfg.FeishuAppSecret != " secret-value " || cfg.FeishuChatID != "oc_example" {
		t.Fatalf("飞书配置解析错误: %+v", cfg)
	}
	if cfg.NtfyBaseURL != "https://ntfy.example.com" || cfg.NtfyTopic != "server" || cfg.NtfyToken != " tk_token " {
		t.Fatalf("NTFY 配置解析错误: %+v", cfg)
	}
}

// TestLoadTermUnlockWarnsOnIllegal 校验非法值除回落外还告警一次（用于运维排错）。
// 合法值与缺省不得产生该告警。
func TestLoadTermUnlockWarnsOnIllegal(t *testing.T) {
	orig := slog.Default()
	defer slog.SetDefault(orig)

	var buf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))

	if cfg := loadWith(t, map[string]string{"ADMIN_TERM_UNLOCK": "bogus"}); cfg.TermUnlock != TermUnlockPassword {
		t.Fatalf("非法值应回落 password，得到 %q", cfg.TermUnlock)
	}
	if !strings.Contains(buf.String(), "ADMIN_TERM_UNLOCK") {
		t.Fatalf("非法值应告警，实际日志=%q", buf.String())
	}

	buf.Reset()
	loadWith(t, map[string]string{"ADMIN_TERM_UNLOCK": "off"})
	if buf.Len() != 0 {
		t.Fatalf("合法值不应告警，实际日志=%q", buf.String())
	}
}
