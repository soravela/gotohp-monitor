package alerts

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"html"
	"mime"
	"strings"
	"time"

	"gotohp-monitor/internal/config"
)

// Stat represents one metric tile displayed in the email summary grid.
type Stat struct {
	Label string
	Value string
	Color string // "" | "green" | "red"
}

// Detail represents one key-value row in the email detail list.
type Detail struct {
	Label string
	Value string
}

// Callout renders an attention box at the bottom of the email (failed items or recovery steps).
type Callout struct {
	Title string
	Items []string
}

// Message defines a structured notification rendered as both rich HTML and plain text.
type Message struct {
	Level    string // info | warning | error | critical
	Tone     string // green | blue | orange | red (derived from Level if empty)
	Subject  string
	Pill     string
	Title    string
	Subtitle string
	Stats    []Stat
	Details  []Detail
	Callout  *Callout
	Version  string
	Time     time.Time
}

type toneStyle struct {
	lightBg     string
	lightFg     string
	callLightBg string
	pillClass   string
	callClass   string
}

var toneStyles = map[string]toneStyle{
	"green":  {lightBg: "rgba(52,199,89,0.14)", lightFg: "#1f8f3a", callLightBg: "rgba(52,199,89,0.08)", pillClass: "pill-green", callClass: "call-green"},
	"blue":   {lightBg: "rgba(10,132,255,0.14)", lightFg: "#0066cc", callLightBg: "rgba(10,132,255,0.07)", pillClass: "pill-blue", callClass: "call-blue"},
	"orange": {lightBg: "rgba(255,159,10,0.16)", lightFg: "#c25e00", callLightBg: "rgba(255,159,10,0.10)", pillClass: "pill-orange", callClass: "call-orange"},
	"red":    {lightBg: "rgba(255,59,48,0.14)", lightFg: "#d70015", callLightBg: "rgba(255,59,48,0.09)", pillClass: "pill-red", callClass: "call-red"},
}

func resolveMessageDefaults(m Message) Message {
	if _, ok := levels[m.Level]; !ok {
		m.Level = "info"
	}
	if m.Tone == "" {
		switch m.Level {
		case "warning":
			m.Tone = "orange"
		case "error", "critical":
			m.Tone = "red"
		default:
			m.Tone = "blue"
		}
	}
	if _, ok := toneStyles[m.Tone]; !ok {
		m.Tone = "blue"
	}
	if m.Version == "" {
		m.Version = config.Version
	}
	if m.Time.IsZero() {
		m.Time = time.Now()
	}
	if m.Pill == "" {
		switch m.Tone {
		case "green":
			m.Pill = "已完成"
		case "orange":
			m.Pill = "需要注意"
		case "red":
			m.Pill = "严重告警"
		default:
			m.Pill = "通知"
		}
	}
	if strings.TrimSpace(m.Subject) == "" {
		m.Subject = m.Title
	}
	if m.Subject != "" && !strings.HasPrefix(m.Subject, "[GotoHP]") {
		m.Subject = "[GotoHP] " + m.Subject
	}
	return m
}

// RenderHTML renders a client-compatible table-based HTML email matching the Apple/macOS UI theme,
// including automatic @media (prefers-color-scheme: dark) adaptation.
func RenderHTML(m Message) string {
	m = resolveMessageDefaults(m)
	ts := toneStyles[m.Tone]
	stamp := m.Time.Format("2006-01-02 15:04:05")
	zone, _ := m.Time.Zone()
	if zone == "" {
		zone = "Asia/Shanghai"
	}

	var b strings.Builder
	b.WriteString(`<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="format-detection" content="telephone=no, date=no, address=no, email=no, url=no">
<meta name="color-scheme" content="light dark">
<meta name="supported-color-schemes" content="light dark">
<title>` + html.EscapeString(m.Subject) + `</title>
<style>
a[x-apple-data-detectors], .x-apple-data-detectors { color: inherit !important; text-decoration: none !important; font-size: inherit !important; font-family: inherit !important; font-weight: inherit !important; line-height: inherit !important; }
@media (prefers-color-scheme: dark) {
  .mail-bg { background:#101113 !important; }
  .mail-card { background:#1c1c1e !important; border-color:#2c2c30 !important; box-shadow:0 12px 32px rgba(0,0,0,0.45) !important; }
  .mail-subtle { background:#26262a !important; }
  .mail-fg { color:#f5f5f7 !important; }
  .mail-fg2 { color:#a1a1a6 !important; }
  .mail-fg3 { color:#636366 !important; }
  .mail-hair { border-color:#2e2e33 !important; }
  .mail-num-green { color:#32d74b !important; }
  .mail-num-red { color:#ff6961 !important; }
  .pill-green { background:rgba(48,209,88,0.20) !important; color:#32d74b !important; }
  .pill-blue { background:rgba(64,156,255,0.20) !important; color:#409cff !important; }
  .pill-orange { background:rgba(255,179,64,0.20) !important; color:#ffb340 !important; }
  .pill-red { background:rgba(255,69,58,0.22) !important; color:#ff6961 !important; }
  .call-title-green { color:#32d74b !important; }
  .call-title-blue { color:#409cff !important; }
  .call-title-orange { color:#ffb340 !important; }
  .call-title-red { color:#ff6961 !important; }
  .call-green { background:rgba(48,209,88,0.12) !important; border-color:rgba(48,209,88,0.25) !important; }
  .call-blue { background:rgba(64,156,255,0.12) !important; border-color:rgba(64,156,255,0.25) !important; }
  .call-orange { background:rgba(255,179,64,0.12) !important; border-color:rgba(255,179,64,0.25) !important; }
  .call-red { background:rgba(255,69,58,0.14) !important; border-color:rgba(255,69,58,0.28) !important; }
}
</style>
</head>
<body class="mail-bg" style="margin:0;padding:0;background:#eef1f6;font-family:-apple-system,BlinkMacSystemFont,'SF Pro Text','PingFang SC','Helvetica Neue',Arial,sans-serif;-webkit-font-smoothing:antialiased;">
<table role="presentation" class="mail-bg" width="100%" cellpadding="0" cellspacing="0" style="background:#eef1f6;">
<tr>
<td align="center" style="padding:28px 14px;">
<table role="presentation" class="mail-card" width="100%" cellpadding="0" cellspacing="0" style="max-width:560px;background:#ffffff;border:1px solid #e5e7ec;border-radius:20px;box-shadow:0 10px 30px rgba(0,0,0,0.06);overflow:hidden;">
`)

	// Top brand header
	b.WriteString(`<tr><td class="mail-hair" style="padding:18px 24px;border-bottom:1px solid #eceef2;">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0"><tr>
<td valign="middle">
<table role="presentation" cellpadding="0" cellspacing="0"><tr>
<td valign="middle" style="padding-right:10px;">
<table role="presentation" width="24" height="24" cellpadding="0" cellspacing="0" style="border-collapse:collapse;border-radius:7px;overflow:hidden;">
<tr><td width="12" height="12" style="background:#ff453a;font-size:0;line-height:0;">&nbsp;</td><td width="12" height="12" style="background:#30d158;font-size:0;line-height:0;">&nbsp;</td></tr>
<tr><td width="12" height="12" style="background:#ff9f0a;font-size:0;line-height:0;">&nbsp;</td><td width="12" height="12" style="background:#0a84ff;font-size:0;line-height:0;">&nbsp;</td></tr>
</table>
</td>
<td valign="middle">
<span class="mail-fg" style="font-size:14px;font-weight:700;color:#1d1d1f;letter-spacing:-0.01em;">GotoHP Monitor</span>
<span class="mail-fg3" style="font-size:12px;color:#8e8e93;margin-left:6px;">v` + html.EscapeString(m.Version) + `</span>
</td>
</tr></table>
</td>
<td align="right" valign="middle">
<span class="` + ts.pillClass + `" style="display:inline-block;padding:3px 10px;border-radius:999px;font-size:11px;font-weight:600;background:` + ts.lightBg + `;color:` + ts.lightFg + `;white-space:nowrap;">` + html.EscapeString(m.Pill) + `</span>
</td>
</tr></table>
</td></tr>
`)

	// Title & subtitle
	b.WriteString(`<tr><td style="padding:22px 24px 0;">
<div class="mail-fg" style="font-size:20px;font-weight:700;line-height:1.3;letter-spacing:-0.02em;color:#1d1d1f;">` + html.EscapeString(m.Title) + `</div>`)
	if m.Subtitle != "" {
		b.WriteString(`<div class="mail-fg2" style="font-size:13px;line-height:1.6;color:#6e6e73;margin-top:6px;">` + escapeNoAutoLink(m.Subtitle) + `</div>`)
	}
	b.WriteString("</td></tr>\n")

	// Stats grid (2-column rows when >=4 stats so mobile never squeezes/wraps tiles unevenly)
	if len(m.Stats) > 0 {
		cols := len(m.Stats)
		if cols >= 4 {
			cols = 2
		}
		pctW := 100 / cols
		b.WriteString(`<tr><td style="padding:18px 24px 4px;"><table role="presentation" width="100%" cellpadding="0" cellspacing="0">`)
		for rowStart := 0; rowStart < len(m.Stats); rowStart += cols {
			if rowStart > 0 {
				b.WriteString(`<tr><td colspan="` + fmt.Sprintf("%d", cols) + `" style="height:8px;font-size:0;line-height:0;">&nbsp;</td></tr>`)
			}
			b.WriteString(`<tr>`)
			for c := 0; c < cols; c++ {
				idx := rowStart + c
				pad := "0 4px"
				if cols == 1 {
					pad = "0"
				} else if c == 0 {
					pad = "0 4px 0 0"
				} else if c == cols-1 {
					pad = "0 0 0 4px"
				}
				if idx >= len(m.Stats) {
					fmt.Fprintf(&b, `<td width="%d%%" style="padding:%s;">&nbsp;</td>`, pctW, pad)
					continue
				}
				st := m.Stats[idx]
				valCls, valCol := "mail-fg", "#1d1d1f"
				switch st.Color {
				case "green":
					valCls, valCol = "mail-num-green", "#1f8f3a"
				case "red":
					valCls, valCol = "mail-num-red", "#d70015"
				}
				fmt.Fprintf(&b, `<td width="%d%%" valign="top" style="padding:%s;">
<table role="presentation" class="mail-subtle" width="100%%" cellpadding="0" cellspacing="0" style="background:#f5f6f9;border-radius:14px;">
<tr><td style="padding:14px 10px;text-align:center;">
<div class="%s" style="font-size:18px;font-weight:700;line-height:1.25;letter-spacing:-0.02em;font-variant-numeric:tabular-nums;white-space:nowrap;color:%s;">%s</div>
<div class="mail-fg2" style="font-size:11px;line-height:1.4;color:#6e6e73;margin-top:4px;">%s</div>
</td></tr></table></td>`,
					pctW, pad, valCls, valCol, escapeNoAutoLink(st.Value), html.EscapeString(st.Label))
			}
			b.WriteString(`</tr>`)
		}
		b.WriteString("</table></td></tr>\n")
	}

	// Details key-value table
	if len(m.Details) > 0 {
		b.WriteString(`<tr><td style="padding:14px 24px 4px;"><table role="presentation" width="100%" cellpadding="0" cellspacing="0">`)
		for i, d := range m.Details {
			border := ""
			if i > 0 {
				border = "border-top:1px solid #eceef2;"
			}
			fmt.Fprintf(&b, `<tr>
<td class="mail-fg2 mail-hair" style="padding:10px 0;font-size:13px;color:#6e6e73;%s">%s</td>
<td align="right" class="mail-fg mail-hair" style="padding:10px 0;font-size:13px;font-weight:500;color:#1d1d1f;text-align:right;font-variant-numeric:tabular-nums;word-break:break-word;%s">%s</td>
</tr>`,
				border, html.EscapeString(d.Label), border, escapeNoAutoLink(d.Value))
		}
		b.WriteString("</table></td></tr>\n")
	}

	// Optional Callout box
	if m.Callout != nil && (m.Callout.Title != "" || len(m.Callout.Items) > 0) {
		fmt.Fprintf(&b, `<tr><td style="padding:14px 24px 4px;">
<table role="presentation" class="%s" width="100%%" cellpadding="0" cellspacing="0" style="background:%s;border:1px solid %s;border-radius:14px;">
<tr><td style="padding:14px 16px;">`, ts.callClass, ts.callLightBg, ts.lightBg)
		if m.Callout.Title != "" {
			titleCls := "call-title-" + m.Tone
			fmt.Fprintf(&b, `<div class="%s" style="font-size:12px;font-weight:600;color:%s;margin-bottom:4px;">%s</div>`,
				titleCls, ts.lightFg, html.EscapeString(m.Callout.Title))
		}
		for _, item := range m.Callout.Items {
			fmt.Fprintf(&b, `<div class="mail-fg" style="font-size:12px;line-height:1.65;color:#1d1d1f;margin-top:4px;word-break:break-word;">%s</div>`,
				html.EscapeString(item))
		}
		b.WriteString("</td></tr></table></td></tr>\n")
	}

	// Footer
	fmt.Fprintf(&b, `<tr><td style="padding:18px 24px 20px;">
<table role="presentation" class="mail-hair" width="100%%" cellpadding="0" cellspacing="0" style="border-top:1px solid #eceef2;">
<tr>
<td class="mail-fg3" style="padding-top:14px;font-size:11px;color:#8e8e93;">%s · %s · GotoHP Monitor 自动通知</td>
<td align="right" class="mail-fg3" style="padding-top:14px;font-size:11px;color:#8e8e93;">%s</td>
</tr>
</table>
</td></tr>
</table>
</td></tr></table>
</body>
</html>`, html.EscapeString(stamp), html.EscapeString(zone), html.EscapeString(strings.ToUpper(m.Level)))

	return b.String()
}

// escapeNoAutoLink HTML-escapes text and breaks slash-delimited numbers with zero-width
// spaces so iOS/Apple Mail data detectors do not turn `59 / 17246` into blue links.
func escapeNoAutoLink(s string) string {
	return strings.ReplaceAll(html.EscapeString(s), "/", "&#8203;/&#8203;")
}

// RenderPlain generates the plain-text fallback included in multipart/alternative emails.
func RenderPlain(m Message) string {
	m = resolveMessageDefaults(m)
	stamp := m.Time.Format("2006-01-02 15:04:05")
	var b strings.Builder
	fmt.Fprintf(&b, "[GotoHP Monitor v%s] %s（%s）\n\n", m.Version, m.Title, m.Pill)
	if m.Subtitle != "" {
		b.WriteString(m.Subtitle + "\n\n")
	}
	if len(m.Stats) > 0 {
		b.WriteString("关键指标：\n")
		for _, st := range m.Stats {
			fmt.Fprintf(&b, "  - %s: %s\n", st.Label, st.Value)
		}
		b.WriteString("\n")
	}
	if len(m.Details) > 0 {
		b.WriteString("详情：\n")
		for _, d := range m.Details {
			fmt.Fprintf(&b, "  - %s: %s\n", d.Label, d.Value)
		}
		b.WriteString("\n")
	}
	if m.Callout != nil && (m.Callout.Title != "" || len(m.Callout.Items) > 0) {
		if m.Callout.Title != "" {
			b.WriteString(m.Callout.Title + "：\n")
		}
		for _, it := range m.Callout.Items {
			b.WriteString("  * " + it + "\n")
		}
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "---\n级别：%s | 时间：%s\n", m.Level, stamp)
	return b.String()
}

// BuildMIME builds a complete RFC 5322 / 2045 multipart/alternative payload
// with UTF-8 base64 headers and 76-col base64 parts for maximum SMTP compatibility.
func BuildMIME(from, to string, m Message) string {
	m = resolveMessageDefaults(m)
	boundary := randomBoundary()
	clean := strings.NewReplacer("\r", "", "\n", "")
	from = clean.Replace(from)
	to = clean.Replace(to)
	encodedSubject := mime.BEncoding.Encode("utf-8", clean.Replace(m.Subject))
	plainBody := wrapBase64(RenderPlain(m))
	htmlBody := wrapBase64(RenderHTML(m))

	var b strings.Builder
	fmt.Fprintf(&b, "From: %s\r\n", from)
	fmt.Fprintf(&b, "To: %s\r\n", to)
	fmt.Fprintf(&b, "Subject: %s\r\n", encodedSubject)
	fmt.Fprintf(&b, "Date: %s\r\n", m.Time.Format(time.RFC1123Z))
	b.WriteString("MIME-Version: 1.0\r\n")
	fmt.Fprintf(&b, "Content-Type: multipart/alternative; boundary=%q\r\n\r\n", boundary)

	fmt.Fprintf(&b, "--%s\r\n", boundary)
	b.WriteString("Content-Type: text/plain; charset=UTF-8\r\n")
	b.WriteString("Content-Transfer-Encoding: base64\r\n\r\n")
	b.WriteString(plainBody)

	fmt.Fprintf(&b, "--%s\r\n", boundary)
	b.WriteString("Content-Type: text/html; charset=UTF-8\r\n")
	b.WriteString("Content-Transfer-Encoding: base64\r\n\r\n")
	b.WriteString(htmlBody)

	fmt.Fprintf(&b, "--%s--\r\n", boundary)
	return b.String()
}

func randomBoundary() string {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err == nil {
		return "gotohp-alt-" + hex.EncodeToString(raw[:])
	}
	return fmt.Sprintf("gotohp-alt-%d", time.Now().UnixNano())
}

func wrapBase64(s string) string {
	encoded := base64.StdEncoding.EncodeToString([]byte(s))
	var b strings.Builder
	for i := 0; i < len(encoded); i += 76 {
		end := i + 76
		if end > len(encoded) {
			end = len(encoded)
		}
		b.WriteString(encoded[i:end])
		b.WriteString("\r\n")
	}
	return b.String()
}
