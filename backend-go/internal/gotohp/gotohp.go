// Package gotohp is the Go port of Python app/gotohp.py: it builds the upload
// command, keeps credentials in a wiped temp file, and never allows delete args.
package gotohp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"gotohp-monitor/internal/config"
	"gotohp-monitor/internal/crypto"
)

// ForbiddenArgs must never appear in a gotohp command line.
var ForbiddenArgs = map[string]bool{"-d": true, "--delete": true}

var deletePrefix = regexp.MustCompile(`^--delete`)

// TempCredential holds a decrypted credential file for the duration of one
// gotohp invocation; the content is overwritten and removed afterwards.
type TempCredential struct {
	Path string
	dir  string
}

// NewTempCredential decrypts the stored gotohp.config into a 0700 temp dir
// (preferring /dev/shm) and returns a handle whose Close wipes the plaintext.
func NewTempCredential(env config.Env, key []byte) (*TempCredential, error) {
	plain, err := ReadConfig(env, key)
	if err != nil {
		return nil, err
	}
	base := tempBase(env)
	if err := os.MkdirAll(base, 0o700); err != nil {
		base = os.TempDir()
	}
	dir, err := os.MkdirTemp(base, "gotohp-cfg-")
	if err != nil {
		return nil, err
	}
	_ = os.Chmod(dir, 0o700)
	path := filepath.Join(dir, "gotohp.config")
	if plain != "" {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			_ = os.RemoveAll(dir)
			return nil, err
		}
		if _, err := f.WriteString(plain); err != nil {
			_ = f.Close()
			_ = os.RemoveAll(dir)
			return nil, err
		}
		_ = f.Close()
	}
	return &TempCredential{Path: path, dir: dir}, nil
}

// Close overwrites and removes the credential plaintext.
func (t *TempCredential) Close() {
	if t == nil || t.dir == "" {
		return
	}
	entries, err := os.ReadDir(t.dir)
	if err == nil {
		for _, e := range entries {
			p := filepath.Join(t.dir, e.Name())
			info, err := e.Info()
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			if sz := info.Size(); sz > 0 {
				if f, err := os.OpenFile(p, os.O_WRONLY, 0o600); err == nil {
					zeros := make([]byte, sz)
					if sz > 1024*1024 {
						zeros = zeros[:1024*1024]
					}
					_, _ = f.Write(zeros)
					_ = f.Close()
				}
			}
			_ = os.Remove(p)
		}
	}
	_ = os.RemoveAll(t.dir)
	t.dir = ""
}

func tempBase(env config.Env) string {
	if _, err := os.Stat("/dev/shm"); err == nil {
		return "/dev/shm"
	}
	return filepath.Join(env.WorkDir, "tmp")
}

// CleanOrphanTempCreds wipes leftover plaintext gotohp-cfg-* temp dirs from a prior crash/SIGKILL.
func CleanOrphanTempCreds(env config.Env) int {
	dirs := []string{tempBase(env)}
	if sysTmp := os.TempDir(); sysTmp != "" && sysTmp != dirs[0] {
		dirs = append(dirs, sysTmp)
	}
	cleaned := 0
	for _, root := range dirs {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() || !strings.HasPrefix(e.Name(), "gotohp-cfg-") {
				continue
			}
			(&TempCredential{dir: filepath.Join(root, e.Name())}).Close()
			cleaned++
		}
	}
	return cleaned
}

// ReadConfig reads and decrypts gotohp.config (enc:v1 format).
func ReadConfig(env config.Env, key []byte) (string, error) {
	raw, err := os.ReadFile(env.GotohpConfig)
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
		plain, err := crypto.Decrypt(key, text)
		if err != nil {
			return "", fmt.Errorf("gotohp 凭据解密失败: %w", err)
		}
		return plain, nil
	}
	return text, nil
}

// WriteConfig encrypts and atomically writes gotohp.config (0600).
func WriteConfig(env config.Env, key []byte, plain string) error {
	if err := os.MkdirAll(filepath.Dir(env.GotohpConfig), 0o700); err != nil {
		return err
	}
	if plain == "" {
		if err := os.Remove(env.GotohpConfig); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	token, err := crypto.Encrypt(key, plain)
	if err != nil {
		return err
	}
	tmp := env.GotohpConfig + ".tmp"
	if err := os.WriteFile(tmp, []byte(token), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, env.GotohpConfig)
}

// UploadCommand builds the gotohp upload command, mirroring Python exactly:
// original quality (no --saver), root album by default, live-photo pairing on.
func UploadCommand(env config.Env, files []string, threads int, proxy, album string, live bool, configPath string) ([]string, error) {
	if len(env.GotohpCommand) == 0 {
		return nil, errors.New("未配置 gotohp 命令")
	}
	if configPath == "" {
		configPath = env.GotohpConfig
	}
	command := append([]string{}, env.GotohpCommand...)
	command = append(command, "upload")
	command = append(command, files...)
	command = append(command, "--events-jsonl", "--no-tui",
		"--threads", fmt.Sprintf("%d", clamp(threads, 1, 16)),
		"--config", configPath)
	if live {
		command = append(command, "--pair-live-photos", "--ignore-apple-metadata", "--update-existing-photos-to-live", "--upload-incomplete-live-photos")
	}
	if proxy != "" {
		command = append(command, "--proxy", proxy)
	}
	if album != "" {
		command = append(command, "--album", album)
	}
	for _, arg := range command {
		if ForbiddenArgs[arg] || deletePrefix.MatchString(arg) {
			return nil, fmt.Errorf("禁止的 gotohp 参数：%s", arg)
		}
	}
	return command, nil
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// Event is one NDJSON progress/result/warning event emitted by gotohp-cli --events-jsonl.
type Event struct {
	Type string         `json:"type"`
	Data map[string]any `json:"data"`
}

// ParseEventLine parses one NDJSON line emitted by gotohp-cli.
func ParseEventLine(line string) (*Event, bool) {
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "{") {
		return nil, false
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		return nil, false
	}
	typ, _ := raw["type"].(string)
	if typ == "" {
		return nil, false
	}
	data, ok := raw["data"].(map[string]any)
	if !ok || data == nil {
		data = map[string]any{}
		if v, exists := raw["data"]; exists {
			data["value"] = v
		}
		for _, k := range []string{"file", "path", "FilePath", "paths", "error", "message", "BytesTotal", "BytesUploaded", "Status", "WorkerID", "mediaKey", "skipped", "skipCode", "skipReason", "success"} {
			if v, exists := raw[k]; exists {
				data[k] = v
			}
		}
	}
	return &Event{Type: typ, Data: data}, true
}

// EventPaths extracts file paths associated with a gotohp result/progress event.
func EventPaths(data map[string]any) []string {
	if arr, ok := data["paths"].([]any); ok && len(arr) > 0 {
		out := make([]string, 0, len(arr))
		for _, v := range arr {
			if s, ok := v.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	for _, key := range []string{"path", "FilePath", "file"} {
		if s, ok := data[key].(string); ok && s != "" {
			return []string{s}
		}
	}
	return nil
}

// EventWorkerID extracts the zero-based worker index from a gotohp progress event.
func EventWorkerID(data map[string]any) (int, bool) {
	if data == nil {
		return -1, false
	}
	v, ok := data["WorkerID"]
	if !ok || v == nil {
		return -1, false
	}
	switch n := v.(type) {
	case float64:
		if n >= 0 {
			return int(n), true
		}
	case int:
		if n >= 0 {
			return n, true
		}
	case int64:
		if n >= 0 {
			return int(n), true
		}
	}
	return -1, false
}

// NormalizeProgressStatus maps gotohp ThreadStatus strings into concise UI labels
// and reports whether the status marks a finished/idle worker that should clear its slot.
func NormalizeProgressStatus(status string) (string, bool) {
	raw := strings.TrimSpace(status)
	lower := strings.ToLower(raw)
	switch {
	case lower == "":
		return "准备中", false
	case lower == "done" || lower == "completed" || lower == "finished" || lower == "skipped" || lower == "failed" || lower == "error" || lower == "idle" || strings.HasPrefix(lower, "upload error"):
		return "", true
	case strings.Contains(lower, "hash"):
		return "计算哈希", false
	case strings.Contains(lower, "check") || strings.Contains(lower, "dedup"):
		return "查重中", false
	case strings.Contains(lower, "commit") || strings.Contains(lower, "finaliz"):
		return "提交中", false
	case strings.Contains(lower, "album"):
		return "加入相册", false
	case strings.Contains(lower, "pair"):
		return "配对中", false
	case strings.Contains(lower, "upload"):
		return "上传中", false
	default:
		return raw, false
	}
}

// ResultStatus classifies a gotohp result event identically to Python app/gotohp.py.
func ResultStatus(data map[string]any) string {
	skipCode, _ := data["skipCode"].(string)
	if skipped, _ := data["skipped"].(bool); skipped || skipCode != "" {
		switch skipCode {
		case "remote-duplicate", "already-exists", "duplicate":
			return "remote_duplicate"
		default:
			return "skipped"
		}
	}
	if ok, _ := data["success"].(bool); ok {
		return "uploaded"
	}
	if _, hasErr := data["error"]; hasErr {
		return "failed"
	}
	if s, exists := data["success"]; exists && s == false {
		return "failed"
	}
	return "unknown"
}

// ErrorClass buckets an error string for retry/alert decisions.
func ErrorClass(text string) string {
	if text == "" {
		return ""
	}
	lowered := strings.ToLower(text)
	for _, tok := range []string{"429", "rate limit", "too many requests", "quota"} {
		if strings.Contains(lowered, tok) {
			return "rate_limited"
		}
	}
	for _, tok := range []string{"status 409", " 409:", "operation was aborted"} {
		if strings.Contains(lowered, tok) {
			return "conflict"
		}
	}
	for _, tok := range []string{"401", "403", "unauthenticated", "invalid_grant", "permission denied", "forbidden"} {
		if strings.Contains(lowered, tok) {
			return "auth"
		}
	}
	for _, tok := range []string{" 500", " 502", " 503", " 504", "eof", "timeout", "timed out", "connection reset", "connection refused", "tls", "network", "proxy"} {
		if strings.Contains(lowered, tok) {
			return "network"
		}
	}
	if strings.Contains(lowered, "no such file") || strings.Contains(lowered, "not found") {
		return "missing"
	}
	for _, tok := range []string{
		"media key is empty or missing",
		"media key not received",
		"upload rejected by api",
		"unsupported media",
		"unsupported format",
		"invalid image",
		"corrupt image",
		"corrupt file",
		"corrupted",
	} {
		if strings.Contains(lowered, tok) {
			return "rejected"
		}
	}
	return "other"
}

// IsRetryable reports whether the error class warrants automatic retries.
func IsRetryable(cls string) bool {
	return cls == "network" || cls == "rate_limited" || cls == "conflict" || cls == "other" || cls == "no_result"
}

// RunUpload executes gotohp and streams NDJSON progress/result/warning events to onEvent.
// It merges stdout+stderr because gotohp-cli can emit events/logs on either stream.
func RunUpload(ctx context.Context, env config.Env, command []string, onEvent func(Event)) error {
	if len(command) == 0 {
		return errors.New("空的上传命令")
	}
	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	home := env.GotohpHome()
	_ = os.MkdirAll(home, 0o755)
	cmd.Env = append(os.Environ(), "HOME="+home)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return err
	}
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if ev, ok := ParseEventLine(line); ok {
			if onEvent != nil {
				onEvent(*ev)
			}
		} else if trimmed := strings.TrimSpace(line); trimmed != "" && onEvent != nil {
			onEvent(Event{Type: "log", Data: map[string]any{"message": trimmed}})
		}
	}
	waitErr := cmd.Wait()
	if waitErr != nil {
		return fmt.Errorf("gotohp 上传失败: %w", waitErr)
	}
	return nil
}

// Binary reports availability of the gotohp executable.
func Binary(env config.Env) map[string]any {
	executable := ""
	if len(env.GotohpCommand) > 0 {
		executable = env.GotohpCommand[0]
	}
	resolved := executable
	if !filepath.IsAbs(executable) {
		if p, err := exec.LookPath(executable); err == nil {
			resolved = p
		} else {
			resolved = ""
		}
	}
	available := false
	if resolved != "" {
		if info, err := os.Stat(resolved); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			available = true
		}
	}
	_, statErr := os.Stat(env.GotohpConfig)
	return map[string]any{
		"path": resolved, "available": available, "version": nil,
		"config_present": statErr == nil,
	}
}
