// Package alerts implements notification delivery. Bark is disabled (per the
// 1.1.3 decision); email via SMTP is the only channel. Emits respect a
// per-key cooldown so a failing task cannot spam notifications.
package alerts

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"net"
	"net/smtp"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"gotohp-monitor/internal/config"
	"gotohp-monitor/internal/logs"
	"gotohp-monitor/internal/store"
)

var levels = map[string]int{"debug": 10, "info": 20, "warning": 30, "error": 40, "critical": 50}

type Alerts struct {
	env   config.Env
	store *store.Store
	log   *logs.Logger

	mu   sync.Mutex
	seen map[string]time.Time
}

func New(env config.Env, st *store.Store, log *logs.Logger) *Alerts {
	return &Alerts{env: env, store: st, log: log, seen: map[string]time.Time{}}
}

// SeenKey reports whether the key was already emitted within the cooldown.
func (a *Alerts) SeenKey(key string, cooldown time.Duration) bool {
	if key == "" || cooldown <= 0 {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	if at, ok := a.seen[key]; ok && now.Sub(at) < cooldown {
		return true
	}
	a.seen[key] = now
	// keep the map bounded
	if len(a.seen) > 500 {
		for k, t := range a.seen {
			if now.Sub(t) > time.Hour {
				delete(a.seen, k)
			}
		}
	}
	return false
}

// Emit records a simple alert and delivers it in the background.
func (a *Alerts) Emit(ctx context.Context, level, title, body, key string, cooldown time.Duration) map[string]any {
	return a.EmitMessage(ctx, Message{
		Level:    level,
		Subject:  title,
		Title:    title,
		Subtitle: body,
	}, key, cooldown)
}

// EmitMessage records a structured notification and delivers a rich HTML+text email in the background.
func (a *Alerts) EmitMessage(ctx context.Context, m Message, key string, cooldown time.Duration) map[string]any {
	m = resolveMessageDefaults(m)
	if a.SeenKey(key, cooldown) {
		return map[string]any{"suppressed": true}
	}
	message := m.Title
	if m.Subtitle != "" {
		message = m.Title + "：" + m.Subtitle
	}
	if a.log != nil {
		a.log.WithKey(ctx, logs.ParseLevel(m.Level), "alert", message, key, 0)
	}
	if a.store == nil {
		return map[string]any{"suppressed": false, "delivered": false}
	}
	settings, err := a.store.All(ctx)
	if err != nil {
		return map[string]any{"suppressed": false, "delivered": false}
	}
	if !boolOf(settings["email_enabled"], false) || stringOf(settings["smtp_host"], "") == "" {
		return map[string]any{"suppressed": false, "delivered": false}
	}
	if m.Level != "critical" && inQuietHours(stringOf(settings["quiet_hours"], ""), time.Now()) {
		return map[string]any{"suppressed": true, "delivered": false}
	}
	go func() {
		out := a.sendEmailMessage(settings, m)
		if ok, _ := out["ok"].(bool); !ok && a.log != nil {
			a.log.Warn(context.Background(), "alert", fmt.Sprintf("email 推送失败：%v", out["error"]))
		}
	}()
	return map[string]any{"suppressed": false, "delivered": true}
}

// Test sends a styled test notification using the unified rich email template.
func (a *Alerts) Test(ctx context.Context, channel string) map[string]any {
	if a.store == nil {
		return map[string]any{"email": map[string]any{"ok": false, "error": "设置未初始化"}}
	}
	settings, err := a.store.All(ctx)
	if err != nil {
		return map[string]any{"email": map[string]any{"ok": false, "error": err.Error()}}
	}
	result := map[string]any{}
	if channel == "all" || channel == "email" {
		host := stringOf(settings["smtp_host"], "未配置")
		port := intVal(settings["smtp_port"], 465)
		proto := "STARTTLS"
		if port == 465 {
			proto = "SSL/TLS"
		}
		user := stringOf(settings["smtp_user"], "—")
		rcpt := stringOf(settings["smtp_to"], user)
		proxyDesc := "未启用（直连）"
		if boolOf(settings["alerts_via_proxy"], false) && boolOf(settings["proxy_enabled"], true) && stringOf(settings["proxy"], "") != "" {
			proxyDesc = "已启用（跟随系统代理）"
		}
		quiet := stringOf(settings["quiet_hours"], "")
		if quiet == "" {
			quiet = "不限制"
		} else {
			quiet += "（关键告警仍会发送）"
		}
		result["email"] = a.sendEmailMessage(settings, Message{
			Level:    "info",
			Tone:     "blue",
			Subject:  "邮件通知测试成功",
			Pill:     "通道正常",
			Title:    "邮件通知测试成功",
			Subtitle: "收到这封邮件，说明你的 SMTP 配置和网络连接均已正常工作。",
			Details: []Detail{
				{Label: "SMTP 服务器", Value: fmt.Sprintf("%s:%d (%s)", host, port, proto)},
				{Label: "发件账号", Value: user},
				{Label: "收件人", Value: rcpt},
				{Label: "网络代理", Value: proxyDesc},
				{Label: "免打扰时段", Value: quiet},
			},
		})
	}
	if a.log != nil {
		a.log.Info(ctx, "alert", "发送测试通知")
	}
	return result
}

func (a *Alerts) sendEmail(settings map[string]any, level, title, body string) map[string]any {
	return a.sendEmailMessage(settings, Message{
		Level:    level,
		Subject:  title,
		Title:    title,
		Subtitle: body,
	})
}

// sendEmailMessage delivers the multipart/alternative notification over SMTP (implicit TLS on port 465, STARTTLS otherwise).
func (a *Alerts) sendEmailMessage(settings map[string]any, m Message) map[string]any {
	host := stringOf(settings["smtp_host"], "")
	if host == "" {
		return map[string]any{"ok": false, "error": "未配置 SMTP 服务器"}
	}
	port := intVal(settings["smtp_port"], 465)
	user := stringOf(settings["smtp_user"], "")
	secret := stringOf(settings["smtp_secret"], "")
	recipient := stringOf(settings["smtp_to"], "")
	if recipient == "" {
		recipient = user
	}
	if recipient == "" {
		return map[string]any{"ok": false, "error": "未配置收件人"}
	}
	from := user
	if from == "" {
		from = "gotohp@localhost"
	}
	payload := BuildMIME(from, recipient, m)

	proxyURL := ""
	if boolOf(settings["alerts_via_proxy"], false) && boolOf(settings["proxy_enabled"], true) {
		proxyURL = stringOf(settings["proxy"], "")
	}
	addr := net.JoinHostPort(host, fmt.Sprintf("%d", port))
	rawConn, err := dialTarget(addr, proxyURL, 15*time.Second)
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	tlsCfg := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	var client *smtp.Client
	if port == 465 {
		tlsConn := tls.Client(rawConn, tlsCfg)
		if err := tlsConn.Handshake(); err != nil {
			_ = rawConn.Close()
			return map[string]any{"ok": false, "error": err.Error()}
		}
		client, err = smtp.NewClient(tlsConn, host)
	} else {
		client, err = smtp.NewClient(rawConn, host)
		if err == nil {
			if ok, _ := client.Extension("STARTTLS"); ok {
				if err := client.StartTLS(tlsCfg); err != nil {
					_ = client.Close()
					return map[string]any{"ok": false, "error": err.Error()}
				}
			}
		}
	}
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	defer client.Close()
	if user != "" {
		if err := client.Auth(smtp.PlainAuth("", user, secret, host)); err != nil {
			return map[string]any{"ok": false, "error": err.Error()}
		}
	}
	if err := client.Mail(from); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	for _, rcpt := range strings.Split(recipient, ",") {
		rcpt = strings.TrimSpace(rcpt)
		if rcpt == "" {
			continue
		}
		if err := client.Rcpt(rcpt); err != nil {
			return map[string]any{"ok": false, "error": err.Error()}
		}
	}
	w, err := client.Data()
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	if _, err := w.Write([]byte(payload)); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	if err := w.Close(); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	_ = client.Quit()
	return map[string]any{"ok": true}
}

func dialTarget(addr, proxyRaw string, timeout time.Duration) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: timeout}
	if strings.TrimSpace(proxyRaw) == "" {
		return dialer.Dial("tcp", addr)
	}
	u, err := url.Parse(strings.TrimSpace(proxyRaw))
	if err != nil || u.Host == "" {
		return dialer.Dial("tcp", addr)
	}
	conn, err := dialer.Dial("tcp", u.Host)
	if err != nil {
		return nil, err
	}
	req := fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\n", addr, addr)
	if u.User != nil {
		pw, _ := u.User.Password()
		tok := base64.StdEncoding.EncodeToString([]byte(u.User.Username() + ":" + pw))
		req += "Proxy-Authorization: Basic " + tok + "\r\n"
	}
	req += "\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		_ = conn.Close()
		return nil, err
	}
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil || !strings.Contains(statusLine, "200") {
		_ = conn.Close()
		return nil, fmt.Errorf("代理隧道建立失败：%s", strings.TrimSpace(statusLine))
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil || line == "\r\n" || line == "\n" {
			break
		}
	}
	return conn, nil
}

func inQuietHours(window string, now time.Time) bool {
	window = strings.TrimSpace(window)
	if window == "" || !strings.Contains(window, "-") {
		return false
	}
	parts := strings.SplitN(window, "-", 2)
	var h1, m1, h2, m2 int
	if _, err := fmt.Sscanf(strings.TrimSpace(parts[0]), "%d:%d", &h1, &m1); err != nil {
		return false
	}
	if _, err := fmt.Sscanf(strings.TrimSpace(parts[1]), "%d:%d", &h2, &m2); err != nil {
		return false
	}
	cur, s, e := now.Hour()*60+now.Minute(), h1*60+m1, h2*60+m2
	if s <= e {
		return cur >= s && cur < e
	}
	return cur >= s || cur < e
}

func intVal(v any, def int) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(x)); err == nil {
			return n
		}
	}
	return def
}

func boolOf(v any, def bool) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return x == "true" || x == "1"
	}
	return def
}

func stringOf(v any, def string) string {
	if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
		return s
	}
	return def
}
