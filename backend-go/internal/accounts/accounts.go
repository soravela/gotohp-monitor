package accounts

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"gotohp-monitor/internal/config"
	"gotohp-monitor/internal/crypto"
	"gotohp-monitor/internal/gotohp"
)

var (
	mu       sync.Mutex
	listLine = regexp.MustCompile(`^\s+(\*\s+)?(\S+@\S+)\s*$`)
	emailRe  = regexp.MustCompile(`^[^\s@/]+@[^\s@/]+$`)
)

// Account is one Google account stored in the gotohp credential file.
type Account struct {
	Email  string `json:"email"`
	Active bool   `json:"active"`
}

// Status is the result of listing the stored accounts.
type Status struct {
	Accounts []Account `json:"accounts"`
	Active   string    `json:"active"`
	Error    string    `json:"error"`
}

// Manager manages the Google credentials through the gotohp CLI.
type Manager struct {
	env config.Env
	key []byte

	cacheMu      sync.Mutex
	cachedValid  bool
	cachedExists bool
	cachedMTime  int64
	cachedSize   int64
	cachedStatus Status
}

func New(env config.Env, key []byte) *Manager {
	return &Manager{env: env, key: key}
}

func (m *Manager) invalidateCache() {
	m.cacheMu.Lock()
	m.cachedValid = false
	m.cacheMu.Unlock()
}

// run executes a gotohp command with a decrypted temporary credential file.
func (m *Manager) run(ctx context.Context, args []string, stdin string, timeout time.Duration, writable bool) (*exec.Cmd, string, string, error) {
	cred, err := gotohp.NewTempCredential(m.env, m.key)
	if err != nil {
		return nil, "", "", err
	}
	defer cred.Close()

	command := append(append([]string{}, m.env.GotohpCommand...), "creds")
	command = append(command, args...)
	command = append(command, "-c", cred.Path)

	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 500 * time.Millisecond
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return nil
	}
	home := m.env.GotohpHome()
	_ = os.MkdirAll(home, 0o755)
	cmd.Env = append(os.Environ(), "HOME="+home)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	done := make(chan error, 1)
	if err := cmd.Start(); err != nil {
		return cmd, stdout.String(), stderr.String(), err
	}
	killGroup := func() {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Process.Kill()
		}
	}
	go func() { done <- cmd.Wait() }()
	select {
	case err = <-done:
	case <-ctx.Done():
		killGroup()
		<-done
		return cmd, stdout.String(), stderr.String(), ctx.Err()
	case <-time.After(timeout):
		killGroup()
		<-done
		return cmd, stdout.String(), stderr.String(), fmt.Errorf("gotohp 超过 %d 秒没有响应", int(timeout.Seconds()))
	}
	if err == nil && writable {
		// Persist the updated temporary credential file (NOT the stale on-disk config),
		// removing the encrypted config if the user logged out the last account.
		var updated string
		if raw, rerr := os.ReadFile(cred.Path); rerr == nil {
			updated = strings.TrimSpace(string(raw))
		}
		if werr := gotohp.WriteConfig(m.env, m.key, updated); werr != nil {
			return cmd, stdout.String(), stderr.String(), werr
		}
	}
	return cmd, stdout.String(), stderr.String(), err
}

// ParseList extracts the accounts from `gotohp creds list` output.
func ParseList(output string) []Account {
	accounts := []Account{}
	for _, line := range strings.Split(output, "\n") {
		if m := listLine.FindStringSubmatch(line); m != nil {
			accounts = append(accounts, Account{Email: m[2], Active: strings.TrimSpace(m[1]) == "*"})
		}
	}
	return accounts
}

// List returns the accounts stored in the credential file.
func (m *Manager) List(ctx context.Context) ([]Account, error) {
	mu.Lock()
	defer mu.Unlock()
	if _, err := os.Stat(m.env.GotohpConfig); err != nil {
		return []Account{}, nil
	}
	_, stdout, stderr, err := m.run(ctx, []string{"list"}, "", 30*time.Second, false)
	if err != nil {
		return nil, fmt.Errorf("%s", errorText(stderr, err))
	}
	return ParseList(stdout), nil
}

// Status lists the accounts and resolves the active one.
// Results are cached by credential file metadata so 1-second UI/hub polling
// never spawns repeated gotohp subprocesses when the file has not changed.
func (m *Manager) Status(ctx context.Context) Status {
	result := Status{Accounts: []Account{}}
	if !gotohp.Binary(m.env)["available"].(bool) {
		result.Error = "镜像里的 gotohp 不可用"
		return result
	}
	var exists bool
	var mtime, sz int64
	if info, err := os.Stat(m.env.GotohpConfig); err == nil {
		exists = true
		mtime = info.ModTime().UnixNano()
		sz = info.Size()
	}
	m.cacheMu.Lock()
	if m.cachedValid && m.cachedExists == exists && m.cachedMTime == mtime && m.cachedSize == sz {
		cached := m.cachedStatus
		cached.Accounts = append([]Account(nil), cached.Accounts...)
		m.cacheMu.Unlock()
		return cached
	}
	m.cacheMu.Unlock()

	accounts, err := m.List(ctx)
	if err != nil {
		result.Error = err.Error()
		return result
	}
	result.Accounts = accounts
	for _, a := range accounts {
		if a.Active {
			result.Active = a.Email
			break
		}
	}
	if info, err := os.Stat(m.env.GotohpConfig); err == nil {
		exists, mtime, sz = true, info.ModTime().UnixNano(), info.Size()
	} else {
		exists, mtime, sz = false, 0, 0
	}
	m.cacheMu.Lock()
	m.cachedValid = true
	m.cachedExists = exists
	m.cachedMTime = mtime
	m.cachedSize = sz
	m.cachedStatus = Status{
		Accounts: append([]Account(nil), result.Accounts...),
		Active:   result.Active,
		Error:    result.Error,
	}
	m.cacheMu.Unlock()
	return result
}

// Login adds a credential (the login value is piped to stdin, never on the command line).
func (m *Manager) Login(ctx context.Context, value, proxy string) (map[string]any, error) {
	mu.Lock()
	defer mu.Unlock()
	value = strings.Trim(strings.TrimSpace(value), "\"'")
	if value == "" || strings.ContainsAny(value, "\r\n") || len(value) > 8192 {
		return nil, errors.New("登录值为空或格式不对")
	}
	if err := os.MkdirAll(filepath.Dir(m.env.GotohpConfig), 0o700); err != nil {
		return nil, err
	}
	args := []string{"add", "-"}
	if proxy != "" {
		args = append(args, "--proxy", proxy)
	}
	before := map[string]bool{}
	if list, err := m.listLocked(ctx); err == nil {
		for _, a := range list {
			before[a.Email] = true
		}
	}
	_, _, stderr, err := m.run(ctx, args, value+"\n", 35*time.Second, true)
	if err != nil {
		return nil, fmt.Errorf("登录失败：%s", errorText(stderr, err))
	}
	m.invalidateCache()
	accounts, _ := m.listLocked(ctx)
	added := ""
	active := ""
	for _, a := range accounts {
		if a.Active && active == "" {
			active = a.Email
		}
		if !before[a.Email] && added == "" {
			added = a.Email
		}
	}
	if added == "" {
		added = active
	}
	if added == "" {
		return nil, errors.New("登录失败：未识别到有效账号，请检查凭据或代理设置")
	}
	return map[string]any{"email": added, "accounts": accounts}, nil
}

// Logout removes an account from the credential file.
func (m *Manager) Logout(ctx context.Context, email string) (map[string]any, error) {
	return m.simple(ctx, "remove", email)
}

// Switch marks another account as active.
func (m *Manager) Switch(ctx context.Context, email string) (map[string]any, error) {
	return m.simple(ctx, "set", email)
}

func (m *Manager) simple(ctx context.Context, verb, email string) (map[string]any, error) {
	mu.Lock()
	defer mu.Unlock()
	email = strings.TrimSpace(email)
	if !emailRe.MatchString(email) {
		return nil, errors.New("邮箱格式不对")
	}
	accounts, err := m.listLocked(ctx)
	if err != nil {
		return nil, err
	}
	found := false
	for _, a := range accounts {
		if a.Email == email {
			found = true
			break
		}
	}
	if !found {
		return nil, errors.New("没有这个账号")
	}
	_, _, stderr, err := m.run(ctx, []string{verb, email}, "", 60*time.Second, true)
	if err != nil {
		return nil, fmt.Errorf("%s", errorText(stderr, err))
	}
	m.invalidateCache()
	after, _ := m.listLocked(ctx)
	return map[string]any{"accounts": after}, nil
}

func (m *Manager) listLocked(ctx context.Context) ([]Account, error) {
	if _, err := os.Stat(m.env.GotohpConfig); err != nil {
		return []Account{}, nil
	}
	_, stdout, stderr, err := m.run(ctx, []string{"list"}, "", 30*time.Second, false)
	if err != nil {
		return nil, fmt.Errorf("%s", errorText(stderr, err))
	}
	return ParseList(stdout), nil
}

// errorText renders the last lines of gotohp's stderr (credentials are never echoed back).
func errorText(stderr string, err error) string {
	lines := []string{}
	for _, line := range strings.Split(stderr, "\n") {
		if strings.TrimSpace(line) != "" {
			lines = append(lines, strings.TrimSpace(line))
		}
	}
	if len(lines) == 0 {
		if err != nil {
			return err.Error()
		}
		return "gotohp 执行失败"
	}
	if len(lines) > 3 {
		lines = lines[len(lines)-3:]
	}
	out := strings.Join(lines, "；")
	if len(out) > 400 {
		out = out[:400]
	}
	return out
}

// HasCredential reports whether a credential file exists.
func (m *Manager) HasCredential() bool {
	_, err := os.Stat(m.env.GotohpConfig)
	return err == nil
}

var _ = bufio.NewScanner
var _ = crypto.IsEncrypted
