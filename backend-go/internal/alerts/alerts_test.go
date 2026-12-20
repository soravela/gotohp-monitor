package alerts

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/mail"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gotohp-monitor/internal/config"
	"gotohp-monitor/internal/db"
	"gotohp-monitor/internal/store"
)

func TestCooldownSuppression(t *testing.T) {
	a := &Alerts{seen: map[string]time.Time{}}
	if a.SeenKey("k", time.Minute) {
		t.Fatal("first emit must not be suppressed")
	}
	if !a.SeenKey("k", time.Minute) {
		t.Fatal("second emit inside cooldown must be suppressed")
	}
	// a different key is independent
	if a.SeenKey("other", time.Minute) {
		t.Fatal("different key must not be suppressed")
	}
	// zero cooldown disables suppression
	if a.SeenKey("k", 0) {
		t.Fatal("zero cooldown must not suppress")
	}
}

func TestLevelFallback(t *testing.T) {
	a := &Alerts{store: nil, log: nil, seen: map[string]time.Time{}}
	// Emit with an unknown level and no store must not panic.
	out := a.Emit(t.Context(), "bogus", "标题", "正文", "key", 0)
	if out["suppressed"] == true {
		t.Fatal("should not be suppressed")
	}
}

func TestRenderTemplatesAndMultipartMIME(t *testing.T) {
	cases := []struct {
		level string
		tone  string
		pill  string
	}{
		{"info", "blue", "通道正常"},
		{"info", "green", "已完成"},
		{"warning", "orange", "有失败项"},
		{"critical", "red", "磁盘保护触发"},
	}
	for _, tc := range cases {
		msg := Message{
			Level:    tc.level,
			Tone:     tc.tone,
			Subject:  "上传完成 · <script>alert(1)</script> & 测试\r\nBcc:evil",
			Pill:     tc.pill,
			Title:    "任务标题 <tag> & 测试",
			Subtitle: "副标题说明",
			Stats: []Stat{
				{Label: "已处理", Value: "59 / 17246"},
				{Label: "成功", Value: "10", Color: "green"},
				{Label: "跳过", Value: "0"},
				{Label: "失败", Value: "1", Color: "red"},
			},
			Details: []Detail{
				{Label: "任务", Value: "#1"},
			},
			Callout: &Callout{
				Title: "摘要",
				Items: []string{"bad_<file>.jpg — err"},
			},
		}
		rawMIME := BuildMIME("from@example.com\r\nX:bad", "to@example.com", msg)
		if strings.Contains(rawMIME, "\nBcc:evil") || strings.Contains(rawMIME, "\nX:bad") {
			t.Fatalf("header injection not stripped: %s", rawMIME)
		}

		parsed, err := mail.ReadMessage(strings.NewReader(rawMIME))
		if err != nil {
			t.Fatalf("mail.ReadMessage(%s): %v", tc.tone, err)
		}
		dec := new(mime.WordDecoder)
		subj, err := dec.DecodeHeader(parsed.Header.Get("Subject"))
		if err != nil || !strings.HasPrefix(subj, "[GotoHP] ") {
			t.Fatalf("decoded subject = %q (err=%v)", subj, err)
		}
		mediaType, params, err := mime.ParseMediaType(parsed.Header.Get("Content-Type"))
		if err != nil || mediaType != "multipart/alternative" {
			t.Fatalf("content-type = %q (%v)", mediaType, err)
		}
		mr := multipart.NewReader(parsed.Body, params["boundary"])
		var gotPlain, gotHTML string
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("multipart NextPart: %v", err)
			}
			rawPart, _ := io.ReadAll(part)
			decoded, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(string(rawPart), "\r\n", ""))
			if err != nil {
				t.Fatalf("base64 decode: %v", err)
			}
			ct := part.Header.Get("Content-Type")
			if strings.HasPrefix(ct, "text/plain") {
				gotPlain = string(decoded)
			} else if strings.HasPrefix(ct, "text/html") {
				gotHTML = string(decoded)
			}
		}
		if !strings.Contains(gotPlain, tc.pill) || !strings.Contains(gotPlain, "bad_<file>.jpg") {
			t.Fatalf("plain fallback missing expected text for %s: %s", tc.tone, gotPlain)
		}
		if !strings.Contains(gotHTML, "@media (prefers-color-scheme: dark)") ||
			!strings.Contains(gotHTML, "x-apple-data-detectors") ||
			!strings.Contains(gotHTML, "format-detection") ||
			!strings.Contains(gotHTML, "&lt;script&gt;") ||
			!strings.Contains(gotHTML, "&lt;file&gt;") {
			t.Fatalf("HTML missing dark-mode, Apple data-detector guard, or XSS escaping for %s", tc.tone)
		}
		if !strings.Contains(gotHTML, "&#8203;/&#8203;") {
			t.Fatalf("HTML missing zero-width slash guard against Apple Mail auto-linking for %s", tc.tone)
		}
		if bytes.Contains([]byte(gotHTML), []byte("<script>")) {
			t.Fatalf("unescaped script tag leaked into HTML")
		}
	}
}

func TestEmitMessageQuietHoursRespectsCriticalBypass(t *testing.T) {
	dir := t.TempDir()
	pool, err := db.Init(filepath.Join(dir, "alerts.db"), filepath.Join(dir, "backups"))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	env := config.Env{DataDir: dir}
	st := store.New(env, pool.Writer, pool.Reader, make([]byte, 32))
	now := time.Now()
	quietWin := fmt.Sprintf("%02d:00-%02d:00", now.Hour(), (now.Hour()+1)%24)
	_ = st.Set(t.Context(), "email_enabled", true)
	_ = st.Set(t.Context(), "smtp_host", "127.0.0.1")
	_ = st.Set(t.Context(), "smtp_port", 2525)
	_ = st.Set(t.Context(), "smtp_user", "u@example.com")
	_ = st.Set(t.Context(), "quiet_hours", quietWin)

	a := New(env, st, nil)

	warnOut := a.EmitMessage(t.Context(), Message{
		Level: "warning", Subject: "测试警告", Title: "测试警告",
	}, "k-warn", 0)
	if warnOut["suppressed"] != true {
		t.Fatalf("warning inside quiet hours must be suppressed: %#v", warnOut)
	}

	// critical must bypass quiet hours (delivered=true, suppressed=false).
	critOut := a.EmitMessage(t.Context(), Message{
		Level: "critical", Subject: "磁盘不足", Title: "磁盘不足",
	}, "k-crit", 0)
	if critOut["suppressed"] == true || critOut["delivered"] != true {
		t.Fatalf("critical must bypass quiet hours: %#v", critOut)
	}
}
