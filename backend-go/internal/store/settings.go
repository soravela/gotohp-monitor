// Package store implements page-level settings with v2.0 defaults (R3) and secret encryption.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"strings"

	"gotohp-monitor/internal/config"
	"gotohp-monitor/internal/crypto"
)

type Store struct {
	env    config.Env
	writer *sql.DB
	reader *sql.DB
	key    []byte
}

func New(env config.Env, writer, reader *sql.DB, key []byte) *Store {
	return &Store{env: env, writer: writer, reader: reader, key: key}
}

// Defaults v2.0: syno_watch=true (R3), include_video=true (R3).
func Defaults(env config.Env) map[string]any {
	defaultExclude := []string{}
	if dm := strings.TrimSpace(env.DownloadMount); dm != "" {
		defaultExclude = []string{dm}
	}
	d := map[string]any{
		"upload_include": []string{""}, "upload_exclude": defaultExclude,
		"include_video": true, "live_photos": true,
		"album": "", "album_mode": "root", "threads": 16,
		"proxy": env.DefaultProxy, "proxy_enabled": env.DefaultProxy != "",
		"alerts_via_proxy": false, "scan_interval_minutes": 360,
		"auto_upload": false, "upload_window": "", "upload_speed_limit_mb": 0,
		"alerts_enabled": false, "bark_enabled": false, "email_enabled": false,
		"bark_server": "https://api.day.app", "bark_key": "",
		"smtp_host": "", "smtp_port": 465, "smtp_user": "", "smtp_secret": "", "smtp_to": "",
		"quiet_hours": "", "log_retention_days": 30,
		"syno_enabled": false, "syno_logged_in": false, "syno_url": "", "syno_account": "", "syno_password": "", "syno_otp": "",
		"syno_shared": false, "syno_watch": true, "syno_watch_interval_sec": 30,
		"remote_sync_interval_min": 0, "auto_download": false,
		"download_window": "", "download_album": "", "download_date_from": "", "download_date_to": "",
		"download_verify_sha1": true, "download_min_free_gb": 20, "download_threads": 16, "download_speed_limit_mb": 0,
		"remote_index_path": "", "download_layout": "ym",
	}
	return d
}

var encryptedKeys = map[string]bool{
	"bark_key": true, "smtp_secret": true, "syno_password": true, "syno_otp": true, "proxy": true,
}

func (s *Store) All(ctx context.Context) (map[string]any, error) {
	out := Defaults(s.env)
	rows, err := s.reader.QueryContext(ctx, "SELECT key, value FROM settings")
	if err != nil {
		return out, err
	}
	defer rows.Close()
	hasSynoEnabled := false
	for rows.Next() {
		var k, raw string
		if err := rows.Scan(&k, &raw); err != nil {
			continue
		}
		if k == "syno_enabled" {
			hasSynoEnabled = true
		}
		var v any
		if err := json.Unmarshal([]byte(raw), &v); err != nil {
			v = raw
		}
		if encryptedKeys[k] {
			if str, ok := v.(string); ok && crypto.IsEncrypted(str) {
				if plain, err := crypto.Decrypt(s.key, str); err == nil {
					v = plain
				}
			}
		}
		out[k] = v
	}
	// Backwards compatibility: pre-existing configs with url+account before syno_enabled existed stay enabled.
	if !hasSynoEnabled {
		u, _ := out["syno_url"].(string)
		a, _ := out["syno_account"].(string)
		if strings.TrimSpace(u) != "" && strings.TrimSpace(a) != "" {
			out["syno_enabled"] = true
		}
	}
	return out, rows.Err()
}

func (s *Store) Set(ctx context.Context, key string, value any) error {
	if key == "proxy" {
		// If the UI saved back a masked proxy password ("***"), preserve existing secret.
		if str, ok := value.(string); ok && strings.Contains(str, ":***@") {
			if existing, err := s.All(ctx); err == nil {
				if prev, ok := existing["proxy"].(string); ok && prev != "" {
					if uNew, e1 := url.Parse(str); e1 == nil {
						if uOld, e2 := url.Parse(prev); e2 == nil && uOld.Host == uNew.Host && uOld.User != nil {
							if oldPw, hasPw := uOld.User.Password(); hasPw {
								uNew.User = url.UserPassword(uNew.User.Username(), oldPw)
								value = uNew.String()
							}
						}
					}
				}
			}
		}
	}
	if encryptedKeys[key] {
		if str, ok := value.(string); ok && str != "" {
			enc, err := crypto.Encrypt(s.key, str)
			if err != nil {
				return err
			}
			value = enc
		}
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = s.writer.ExecContext(ctx,
		"INSERT INTO settings (key,value,updated_at) VALUES (?,?,datetime('now')) ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at",
		key, string(raw))
	return err
}

// SecretKeys are the settings whose plaintext must never leave the backend.
var SecretKeys = []string{"bark_key", "smtp_secret", "syno_password", "syno_otp"}

// MaskProxy redacts embedded userinfo passwords in a proxy URL while keeping host:port visible.
func MaskProxy(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	// A scheme-less "user:pass@host:port" parses as scheme="user" with no
	// userinfo, so try again with a placeholder scheme to find the password.
	if !strings.Contains(raw, "://") && strings.Contains(raw, "@") {
		if u, err := url.Parse("http://" + raw); err == nil && u.User != nil {
			if _, hasPw := u.User.Password(); hasPw {
				return strings.ReplaceAll(url.UserPassword(u.User.Username(), "***").String()+"@"+u.Host, "%2A%2A%2A", "***")
			}
		}
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return raw
	}
	if _, hasPw := u.User.Password(); hasPw {
		u.User = url.UserPassword(u.User.Username(), "***")
		return strings.ReplaceAll(u.String(), "%2A%2A%2A", "***")
	}
	return raw
}

// Public returns the settings with every secret masked: write-only passwords become
// empty with "<key>_set" flags, while proxy only redacts any embedded password so the
// configured host:port remains visible and directly testable in Settings.
func (s *Store) Public(ctx context.Context) (map[string]any, error) {
	out, err := s.All(ctx)
	if err != nil {
		return out, err
	}
	for _, key := range SecretKeys {
		out[key+"_set"] = out[key] != nil && out[key] != ""
		out[key] = ""
	}
	if proxy, ok := out["proxy"].(string); ok {
		out["proxy_set"] = proxy != ""
		out["proxy"] = MaskProxy(proxy)
	}
	return out, nil
}

func (s *Store) Get(ctx context.Context, key string) (string, error) {
	var value string
	err := s.reader.QueryRowContext(ctx, "SELECT value FROM settings WHERE key = ?", key).Scan(&value)
	return value, err
}

func BoolValue(v any, def bool) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return strings.EqualFold(x, "true") || x == "1"
	}
	return def
}
