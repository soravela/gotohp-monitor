package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"

	"gotohp-monitor/internal/config"
	"gotohp-monitor/internal/crypto"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	key, err := crypto.LoadKey(filepath.Join(dir, ".secret.key"))
	if err != nil {
		t.Fatalf("load key: %v", err)
	}
	dsn := "file:" + filepath.Join(dir, "t.db") + "?mode=rwc"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT, updated_at TEXT)`); err != nil {
		t.Fatalf("create settings: %v", err)
	}
	if _, err := db.Exec(`CREATE TABLE secrets (key TEXT PRIMARY KEY, value TEXT, updated_at TEXT)`); err != nil {
		t.Fatalf("create secrets: %v", err)
	}
	env := config.Env{DataDir: dir}
	return New(env, db, db, key)
}

// The decrypted secret must never reach the browser: Public() blanks the value
// and reports only whether a secret is configured.
func TestPublicMasksSecrets(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if err := s.Set(ctx, "bark_key", "SUPER-SECRET"); err != nil {
		t.Fatalf("set: %v", err)
	}
	pub, err := s.Public(ctx)
	if err != nil {
		t.Fatalf("public: %v", err)
	}
	if v, _ := pub["bark_key"].(string); v != "" {
		t.Fatalf("secret leaked: bark_key=%q", v)
	}
	if set, _ := pub["bark_key_set"].(bool); !set {
		t.Fatal("bark_key_set should be true when a secret is stored")
	}
}

// A secret that was never configured must report _set=false.
func TestPublicReportsUnsetSecrets(t *testing.T) {
	s := newTestStore(t)
	pub, err := s.Public(context.Background())
	if err != nil {
		t.Fatalf("public: %v", err)
	}
	if set, _ := pub["bark_key_set"].(bool); set {
		t.Fatal("bark_key_set should be false when nothing is stored")
	}
}

// Internal readers still need the plaintext (e.g. sending a Bark push), so
// All() must keep returning it.
func TestAllKeepsPlaintextForInternalUse(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if err := s.Set(ctx, "bark_key", "SUPER-SECRET"); err != nil {
		t.Fatalf("set: %v", err)
	}
	all, err := s.All(ctx)
	if err != nil {
		t.Fatalf("all: %v", err)
	}
	if v, _ := all["bark_key"].(string); v != "SUPER-SECRET" {
		t.Fatalf("All() must keep the plaintext, got %q", v)
	}
}

func TestMaskProxyCoversSchemelessUserinfo(t *testing.T) {
	cases := map[string]string{
		"http://user:secret@10.0.0.1:7890": "http://user:***@10.0.0.1:7890",
		"user:secret@10.0.0.1:7890":        "user:***@10.0.0.1:7890",
		"http://10.0.0.1:7890":             "http://10.0.0.1:7890",
		"":                                 "",
	}
	for in, want := range cases {
		if got := MaskProxy(in); got != want {
			t.Errorf("MaskProxy(%q) = %q, want %q", in, got, want)
		}
	}
}
