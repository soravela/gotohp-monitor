package gphotos

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"gotohp-monitor/internal/config"
	"gotohp-monitor/internal/crypto"
	"gotohp-monitor/internal/hub"
	"gotohp-monitor/internal/store"
)

// GpmcProvider shells out to the Python gpmc component.
//
// The Google Photos mobile API that gpmc speaks is reverse engineered and has
// no published schema. Re-implementing it in Go would mean keeping a second,
// hand-written copy of a fragile protocol. Instead the Go backend calls the
// upstream Python package (https://pypi.org/project/gpmc/) through a small
// adapter script, so the protocol stays in one place and can be upgraded with
// a normal `pip install -U gpmc`.
//
// The adapter (scripts/gpmc_sync.py) does three things: read the decrypted
// credential, update the gpmc cache, and print the cloud items as JSON.
type GpmcProvider struct {
	env    config.Env
	key    []byte
	hub    *hub.Hub
	store  *store.Store
	script string
	python string
}

// GpmcResult is what the adapter prints on stdout.
type GpmcResult struct {
	OK    bool         `json:"ok"`
	Count int          `json:"count"`
	Items []RemoteItem `json:"items"`
	Error string       `json:"error"`
}

// NewGpmcProvider builds the provider. The script and interpreter default to
// the paths baked into the image and can be overridden by the environment.
func NewGpmcProvider(env config.Env, key []byte, h *hub.Hub) *GpmcProvider {
	script := os.Getenv("GPMC_SYNC_SCRIPT")
	if script == "" {
		script = "/app/scripts/gpmc_sync.py"
	}
	python := os.Getenv("GPMC_PYTHON")
	if python == "" {
		python = "python3"
	}
	return &GpmcProvider{env: env, key: key, hub: h, script: script, python: python}
}

// SetStore attaches the settings store: the proxy lives there (encrypted in
// the database), not in the environment.
func (g *GpmcProvider) SetStore(s *store.Store) { g.store = s }

// Available reports whether the Python component can be used at all.
func (g *GpmcProvider) Available() bool {
	if _, err := os.Stat(g.script); err != nil {
		return false
	}
	_, err := exec.LookPath(g.python)
	return err == nil
}

// Name identifies the provider in the UI ("gpmc-builtin" like Python v1.2).
func (g *GpmcProvider) Name() string { return "gpmc-builtin" }

// Items refreshes the gpmc cache and returns the cloud index.
//
// The credential is handed over as a short-lived file with 0600 permissions
// and removed as soon as the component exits: the plaintext never sits in the
// process arguments and never outlives the call.
// Items refreshes the gpmc cache and returns the cloud index.
//
// The fetch has no reliable total: gpmc exposes none, and the previous sync's
// count is only a guess that drifts as soon as photos are added or removed.
// A precise-looking percentage built on a guess is more misleading than an
// honest "fetching" bar, so the phase reports the live rate only.
func (g *GpmcProvider) Items(ctx context.Context) ([]RemoteItem, error) {
	plain, err := g.readAuthData()
	if err != nil {
		return nil, err
	}
	if plain == "" {
		return nil, errors.New("还没有登录 Google 账号")
	}
	dir, err := os.MkdirTemp("", "gpmc-auth-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	credPath := filepath.Join(dir, "auth.txt")
	if err := os.WriteFile(credPath, []byte(plain), 0o600); err != nil {
		return nil, err
	}
	// The credential file is written by this process; make sure the umask
	// cannot widen it.
	_ = os.Chmod(credPath, 0o600)

	args := []string{
		g.script,
		"--auth-data-file", credPath,
		"--cache-dir", g.cacheDir(),
	}
	if proxy := g.proxy(ctx); proxy != "" {
		args = append(args, "--proxy", proxy)
	}

	cmd := exec.CommandContext(ctx, g.python, args...)
	cmd.WaitDelay = 2 * time.Second
	cmd.Env = append(os.Environ(),
		"PYTHONUNBUFFERED=1",
		"PYTHONIOENCODING=utf-8",
	)
	// stderrPipe carries the NDJSON progress lines; stderrBuffer keeps the
	// last lines around so a failure can be explained.
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	stderrBuffer := &strings.Builder{}
	stdout := &bytes.Buffer{}
	cmd.Stdout = stdout

	// The adapter prints NDJSON progress lines to stderr; forward them to the
	// hub so the UI can show how many cloud items have arrived.
	// gpmc reports progress in one of two ways (see gpmc_sync.py):
	//   source="hook" – items is the number actually requested from Google
	//                   during this sync, delivered per page. Accurate.
	//   source="poll"  – items is the cache row count, which includes every
	//                   item from earlier syncs. Only usable as a rough
	//                   "something is happening" signal, never for a rate.
	// Rate is a sliding window over the hook samples so it tracks the current
	// throughput instead of an average dragged down by the slow start.
	type sample struct {
		at    time.Time
		items int64
	}
	const rateWindow = 10 * time.Second
	var (
		samples  []sample
		maxItems int64
		hooked   bool
		lastRate float64
	)
	progressDone := make(chan struct{})
	go func() {
		defer close(progressDone)
		scanner := bufio.NewScanner(stderrPipe)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for scanner.Scan() {
			line := scanner.Text()
			stderrBuffer.WriteString(line)
			stderrBuffer.WriteString("\n")
			var payload struct {
				Event  string `json:"event"`
				Items  int64  `json:"items"`
				Pages  int64  `json:"pages"`
				Source string `json:"source"`
			}
			if err := json.Unmarshal(scanner.Bytes(), &payload); err != nil {
				continue
			}
			if payload.Event != "progress" {
				continue
			}
			if payload.Source == "hook" {
				hooked = true
			}
			if payload.Items > maxItems {
				maxItems = payload.Items
			}
			now := time.Now()
			if hooked && payload.Source == "hook" {
				samples = append(samples, sample{at: now, items: payload.Items})
				cutoff := now.Add(-rateWindow)
				for len(samples) > 2 && samples[0].at.Before(cutoff) {
					samples = samples[1:]
				}
				if len(samples) >= 2 {
					first, last := samples[0], samples[len(samples)-1]
					if dt := last.at.Sub(first.at).Seconds(); dt >= 1.0 && last.items > first.items {
						lastRate = float64(last.items-first.items) / dt
					}
				}
			}
			if ctx.Err() != nil {
				continue
			}
			g.hub.SetProgress(hub.Progress{
				Kind: "remote", Phase: "reading", Running: true,
				Done: maxItems, Total: 0, Rate: lastRate, ItemsPerSec: lastRate, Cancelable: true,
			})
		}
	}()

	if ctx.Err() == nil {
		g.hub.SetProgress(hub.Progress{Kind: "remote", Phase: "reading", Running: true, Cancelable: true})
	}
	runErr := cmd.Run()
	<-progressDone
	if runErr != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		detail := lastErrorLine(stderrBuffer.String())
		if detail == "" {
			detail = runErr.Error()
		}
		g.hub.SetProgress(hub.Progress{Kind: "remote", Phase: "error", Running: false})
		return nil, fmt.Errorf("云端索引拉取失败：%s", truncate(detail, 400))
	}
	var result GpmcResult
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		g.hub.SetProgress(hub.Progress{Kind: "remote", Phase: "error", Running: false})
		return nil, fmt.Errorf("云端索引返回格式不对: %w", err)
	}
	if !result.OK {
		g.hub.SetProgress(hub.Progress{Kind: "remote", Phase: "error", Running: false})
		return nil, fmt.Errorf("云端索引拉取失败：%s", result.Error)
	}
	return result.Items, nil
}

// readAuthData decrypts the gotohp credential file and extracts the selected
// account's auth data (the query-string form gpmc expects).
func (g *GpmcProvider) readAuthData() (string, error) {
	raw, err := os.ReadFile(g.env.GotohpConfig)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return "", nil
	}
	if crypto.IsEncrypted(text) {
		plain, err := crypto.Decrypt(g.key, text)
		if err != nil {
			return "", fmt.Errorf("gotohp 凭据解密失败: %w", err)
		}
		text = strings.TrimSpace(plain)
	}
	return selectAuthData(text), nil
}

// selectAuthData picks the credential line of the selected account.
//
// The gotohp config lists credentials as YAML-ish lines:
//
//	account:
//	    credentials:
//	        - Email=...&Token=...&androidId=...
//	    selected: someone@example.com
//
// gpmc wants one query string, so the line of the selected account is picked.
func selectAuthData(configText string) string {
	// The "selected:" marker can sit before or after the credential list, so
	// the config is read in two passes: first the marker, then the list.
	selected := ""
	for _, raw := range strings.Split(configText, "\n") {
		line := strings.TrimSpace(raw)
		if !strings.HasPrefix(line, "selected:") {
			continue
		}
		selected = strings.TrimSpace(strings.TrimPrefix(line, "selected:"))
		selected = strings.Trim(selected, "'\"")
		break
	}
	credentials := []string{}
	inCredentials := false
	for _, raw := range strings.Split(configText, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "selected:") {
			inCredentials = false
			continue
		}
		if line == "credentials:" {
			inCredentials = true
			continue
		}
		if inCredentials && strings.HasPrefix(line, "- ") {
			value := strings.TrimSpace(strings.TrimPrefix(line, "- "))
			value = strings.Trim(value, "'\"")
			if strings.Contains(value, "Token=") {
				credentials = append(credentials, value)
			}
		}
	}
	if selected != "" {
		for _, value := range credentials {
			if strings.Contains(value, "Email="+selected) ||
				strings.Contains(value, "Email="+urlEscape(selected)) {
				return value
			}
		}
	}
	if len(credentials) > 0 {
		return credentials[0]
	}
	return ""
}

// cacheDir is where the gpmc cache lives. It matches the Python v1.2 layout
// (data/gpmc/<email>) so both backends can share the same cache.
func (g *GpmcProvider) cacheDir() string {
	if dir := os.Getenv("GPMC_CACHE_DIR"); dir != "" {
		return dir
	}
	email := g.accountEmail()
	if email == "" {
		email = "default"
	}
	return filepath.Join(g.env.DataDir, "gpmc", email)
}

// accountEmail reads the selected account's email out of the credential file.
func (g *GpmcProvider) accountEmail() string {
	plain, err := g.readAuthData()
	if err != nil || plain == "" {
		return ""
	}
	for _, part := range strings.Split(plain, "&") {
		if strings.HasPrefix(part, "Email=") {
			return urlUnescape(strings.TrimPrefix(part, "Email="))
		}
	}
	return ""
}

// proxy returns the configured proxy.
//
// The proxy is stored encrypted in the settings table and enabled by the
// "proxy_enabled" switch; the PROXY environment variable is only the
// default for a fresh install. Reading the env var alone meant the cloud
// index was pulled without a proxy, which fails on a NAS that cannot reach
// Google directly.
func (g *GpmcProvider) proxy(ctx context.Context) string {
	if g.store != nil {
		all, err := g.store.All(ctx)
		if err == nil {
			value, _ := all["proxy"].(string)
			enabled := true
			if raw, ok := all["proxy_enabled"]; ok {
				switch x := raw.(type) {
				case bool:
					enabled = x
				case string:
					enabled = x == "true" || x == "1"
				}
			}
			if enabled {
				if value = strings.TrimSpace(value); value != "" {
					return value
				}
			}
		}
	}
	return strings.TrimSpace(os.Getenv("PROXY"))
}

// urlEscape escapes a string for use in a query string.
func urlEscape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		default:
			b.WriteString(fmt.Sprintf("%%%02X", c))
		}
	}
	return b.String()
}

// urlUnescape reverses urlEscape.
func urlUnescape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			var v int
			if _, err := fmt.Sscanf(s[i+1:i+3], "%02X", &v); err == nil {
				b.WriteByte(byte(v))
				i += 2
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// FetchURLs resolves download URLs for the given media keys in real time
// (Python gphotos_remote.url_of's gpmc fallback). It does not touch the cache.
// The credential handover follows the same rules as Items.
func (g *GpmcProvider) FetchURLs(ctx context.Context, mediaKeys []string) (map[string]string, error) {
	if len(mediaKeys) == 0 {
		return map[string]string{}, nil
	}
	plain, err := g.readAuthData()
	if err != nil {
		return nil, err
	}
	if plain == "" {
		return nil, errors.New("还没有登录 Google 账号")
	}
	dir, err := os.MkdirTemp("", "gpmc-auth-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	credPath := filepath.Join(dir, "auth.txt")
	if err := os.WriteFile(credPath, []byte(plain), 0o600); err != nil {
		return nil, err
	}
	_ = os.Chmod(credPath, 0o600)

	// The adapter accepts up to 10 keys per call.
	keys := mediaKeys
	if len(keys) > 10 {
		keys = keys[:10]
	}
	args := []string{
		g.script,
		"--auth-data-file", credPath,
		"--cache-dir", g.cacheDir(),
		"--get-url", strings.Join(keys, ","),
	}
	if proxy := g.proxy(ctx); proxy != "" {
		args = append(args, "--proxy", proxy)
	}
	cmd := exec.CommandContext(ctx, g.python, args...)
	cmd.Env = append(os.Environ(), "PYTHONUNBUFFERED=1", "PYTHONIOENCODING=utf-8")
	stdout := &bytes.Buffer{}
	cmd.Stdout = stdout
	stderrBuffer := &strings.Builder{}
	cmd.Stderr = stderrBuffer
	if err := cmd.Run(); err != nil {
		detail := lastErrorLine(stderrBuffer.String())
		if detail == "" {
			detail = err.Error()
		}
		return nil, fmt.Errorf("下载地址获取失败：%s", truncate(detail, 300))
	}
	var result struct {
		OK    bool              `json:"ok"`
		URLs  map[string]string `json:"urls"`
		Error string            `json:"error"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		return nil, fmt.Errorf("下载地址返回格式不对: %w", err)
	}
	if !result.OK {
		return nil, fmt.Errorf("下载地址获取失败：%s", result.Error)
	}
	if result.URLs == nil {
		result.URLs = map[string]string{}
	}
	return result.URLs, nil
}

// FetchThumbnail retrieves JPEG bytes for a Google Photos media key via gpmc.
func (g *GpmcProvider) FetchThumbnail(ctx context.Context, mediaKey, size string) ([]byte, error) {
	if mediaKey == "" {
		return nil, errors.New("缺少云端媒体标识")
	}
	plain, err := g.readAuthData()
	if err != nil {
		return nil, err
	}
	if plain == "" {
		return nil, errors.New("还没有登录 Google 账号")
	}
	dir, err := os.MkdirTemp("", "gpmc-auth-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	credPath := filepath.Join(dir, "auth.txt")
	if err := os.WriteFile(credPath, []byte(plain), 0o600); err != nil {
		return nil, err
	}
	_ = os.Chmod(credPath, 0o600)

	bucket := "sm"
	if size == "xl" {
		bucket = "xl"
	}
	args := []string{
		g.script,
		"--auth-data-file", credPath,
		"--cache-dir", g.cacheDir(),
		"--thumb", mediaKey,
		"--size", bucket,
	}
	if proxy := g.proxy(ctx); proxy != "" {
		args = append(args, "--proxy", proxy)
	}
	cmd := exec.CommandContext(ctx, g.python, args...)
	cmd.Env = append(os.Environ(), "PYTHONUNBUFFERED=1", "PYTHONIOENCODING=utf-8")
	stdout := &bytes.Buffer{}
	stderrBuffer := &strings.Builder{}
	cmd.Stdout = stdout
	cmd.Stderr = stderrBuffer
	if err := cmd.Run(); err != nil {
		detail := lastErrorLine(stderrBuffer.String())
		if detail == "" {
			detail = err.Error()
		}
		return nil, fmt.Errorf("云端预览加载失败：%s", truncate(detail, 240))
	}
	var result struct {
		OK      bool   `json:"ok"`
		DataB64 string `json:"data_b64"`
		Error   string `json:"error"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		return nil, err
	}
	if !result.OK || result.DataB64 == "" {
		if result.Error == "" {
			result.Error = "缩略图为空"
		}
		return nil, errors.New(result.Error)
	}
	return base64.StdEncoding.DecodeString(result.DataB64)
}

// lastErrorLine returns the last line of the adapter output that is not a
// progress line. The adapter prints NDJSON progress to stderr, so the real
// error is whatever line comes after them.
func lastErrorLine(output string) string {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "{") {
			// A JSON line: only keep it when it carries an "error" field.
			var payload struct {
				Event string `json:"event"`
				Error string `json:"error"`
			}
			if err := json.Unmarshal([]byte(line), &payload); err == nil {
				if payload.Error != "" {
					return payload.Error
				}
				continue
			}
		}
		return line
	}
	return ""
}

// truncate shortens a string for an error message.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
