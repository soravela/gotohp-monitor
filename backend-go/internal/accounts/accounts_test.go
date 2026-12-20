package accounts

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gotohp-monitor/internal/config"
	"gotohp-monitor/internal/crypto"
)

func TestParseListRealOutput(t *testing.T) {
	// Verbatim output shape of `gotohp-cli creds list`.
	output := "Credentials:\n  * user@example.com\n\n* = active\n\nUse 'gotohp-cli creds set <email>' to change active account (supports partial matching)\n"
	accounts := ParseList(output)
	if len(accounts) != 1 {
		t.Fatalf("accounts = %d, want 1: %+v", len(accounts), accounts)
	}
	if accounts[0].Email != "user@example.com" {
		t.Fatalf("email = %q", accounts[0].Email)
	}
	if !accounts[0].Active {
		t.Fatal("account must be active")
	}
}

func TestParseListMultiple(t *testing.T) {
	output := "Credentials:\n  * a@b.com\n    c@d.com\n\n* = active\n"
	accounts := ParseList(output)
	if len(accounts) != 2 {
		t.Fatalf("accounts = %d: %+v", len(accounts), accounts)
	}
	if !accounts[0].Active || accounts[1].Active {
		t.Fatalf("active flags wrong: %+v", accounts)
	}
}

func TestParseListEmpty(t *testing.T) {
	if got := ParseList("No credentials found\n"); len(got) != 0 {
		t.Fatalf("expected none, got %+v", got)
	}
}

func TestErrorTextTruncates(t *testing.T) {
	err := errorText("line1\nline2\nline3\nline4\nline5", nil)
	if len(err) > 400 {
		t.Fatalf("too long: %d", len(err))
	}
	if err == "" {
		t.Fatal("expected message")
	}
}

func TestLoginLogoutPersistAndStatusCache(t *testing.T) {
	dir := t.TempDir()
	key, err := crypto.LoadKey(filepath.Join(dir, ".secret.key"))
	if err != nil {
		t.Fatalf("load key: %v", err)
	}
	// Mock gotohp script writes/removes credentials in the -c file and counts invocations.
	callsFile := filepath.Join(dir, "calls.txt")
	mockCLI := filepath.Join(dir, "mock-gotohp.sh")
	script := `#!/bin/sh
set -e
echo "$@" >> "` + callsFile + `"
sub="$2"
cfg=""
prev=""
for a in "$@"; do
  if [ "$prev" = "-c" ]; then cfg="$a"; fi
  prev="$a"
done
case "$sub" in
  add)
    read -r token
    printf "account:\n  credentials:\n    - Email=user@example.com&Token=%s\n  selected: user@example.com\n" "$token" > "$cfg"
    ;;
  remove)
    rm -f "$cfg"
    ;;
  list)
    if [ -f "$cfg" ] && grep -q "user@example.com" "$cfg"; then
      echo "Credentials:"
      echo "  * user@example.com"
    else
      echo "No credentials found"
    fi
    ;;
esac
`
	if err := os.WriteFile(mockCLI, []byte(script), 0o755); err != nil {
		t.Fatalf("write mock CLI: %v", err)
	}
	env := config.Env{
		WorkDir:       dir,
		DataDir:       dir,
		GotohpCommand: []string{mockCLI},
		GotohpConfig:  filepath.Join(dir, "gotohp", "gotohp.config"),
	}
	mgr := New(env, key)

	// Clean-start login must persist encrypted gotohp.config on disk.
	res, err := mgr.Login(context.Background(), "oauth2_4/test-token", "")
	if err != nil {
		t.Fatalf("Login failed: %v", err)
	}
	if res["email"] != "user@example.com" {
		t.Fatalf("email = %v, want user@example.com", res["email"])
	}
	raw, err := os.ReadFile(env.GotohpConfig)
	if err != nil {
		t.Fatalf("gotohp.config was not persisted: %v", err)
	}
	if !strings.HasPrefix(string(raw), "enc:v1:") {
		t.Fatalf("gotohp.config must be encrypted, got %q", string(raw))
	}

	// Calling Status() repeatedly without file change must hit cache (only 1 `list` call).
	_ = os.WriteFile(callsFile, nil, 0o600)
	for i := 0; i < 5; i++ {
		st := mgr.Status(context.Background())
		if st.Active != "user@example.com" {
			t.Fatalf("Status #%d active = %q, want user@example.com (err=%s)", i, st.Active, st.Error)
		}
	}
	callsRaw, _ := os.ReadFile(callsFile)
	lines := strings.Split(strings.TrimSpace(string(callsRaw)), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected 1 subprocess call (cached thereafter), got %d:\n%s", len(lines), string(callsRaw))
	}

	// Logout of last account must remove gotohp.config cleanly.
	if _, err := mgr.Logout(context.Background(), "user@example.com"); err != nil {
		t.Fatalf("Logout failed: %v", err)
	}
	if _, err := os.Stat(env.GotohpConfig); !os.IsNotExist(err) {
		t.Fatalf("gotohp.config should be removed after last account logout, err=%v", err)
	}
	if st := mgr.Status(context.Background()); st.Active != "" || len(st.Accounts) != 0 {
		t.Fatalf("expected logged out status, got %+v", st)
	}
}

func TestLoginCancelUnblocksRetry(t *testing.T) {
	dir := t.TempDir()
	key, err := crypto.LoadKey(filepath.Join(dir, ".secret.key"))
	if err != nil {
		t.Fatalf("load key: %v", err)
	}
	mockCLI := filepath.Join(dir, "mock-gotohp.sh")
	script := `#!/bin/sh
set -e
sub="$2"
cfg=""
prev=""
for a in "$@"; do
  if [ "$prev" = "-c" ]; then cfg="$a"; fi
  prev="$a"
done
case "$sub" in
  add)
    read -r token
    if [ "$token" = "hang-token" ]; then
      sleep 10
      exit 1
    fi
    printf "account:\n  credentials:\n    - Email=retry@example.com&Token=%s\n  selected: retry@example.com\n" "$token" > "$cfg"
    ;;
  list)
    if [ -f "$cfg" ] && grep -q "retry@example.com" "$cfg"; then
      echo "Credentials:"
      echo "  * retry@example.com"
    fi
    ;;
esac
`
	if err := os.WriteFile(mockCLI, []byte(script), 0o755); err != nil {
		t.Fatalf("write mock CLI: %v", err)
	}
	mgr := New(config.Env{
		WorkDir:       dir,
		DataDir:       dir,
		GotohpCommand: []string{mockCLI},
		GotohpConfig:  filepath.Join(dir, "gotohp", "gotohp.config"),
	}, key)

	cctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = mgr.Login(cctx, "hang-token", "")
	if err == nil {
		t.Fatal("expected error when canceled")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("canceled login blocked too long: %v", time.Since(start))
	}
	// Immediate second login with valid quoted token must succeed without hanging.
	res, err := mgr.Login(context.Background(), `  "good-token"  `, "")
	if err != nil {
		t.Fatalf("retry Login failed: %v", err)
	}
	if res["email"] != "retry@example.com" {
		t.Fatalf("email = %v, want retry@example.com", res["email"])
	}
}
