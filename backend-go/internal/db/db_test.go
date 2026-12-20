package db

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestInitFreshAndIdempotent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "monitor-v1.db")
	for i := 0; i < 2; i++ {
		p, err := Init(path, filepath.Join(dir, "backups"))
		if err != nil {
			t.Fatalf("init #%d: %v", i, err)
		}
		var n int
		if err := p.Reader.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM settings").Scan(&n); err != nil {
			t.Fatalf("reader query: %v", err)
		}
		if _, err := p.Writer.ExecContext(context.Background(), "INSERT INTO settings (key,value,updated_at) VALUES (?,?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", "k", "v", now()); err != nil {
			t.Fatalf("writer insert: %v", err)
		}
		if err := p.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
}

func TestInitExistingDatabase(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "monitor-v1.db")
	p, err := Init(path, filepath.Join(dir, "backups"))
	if err != nil {
		t.Fatal(err)
	}
	_ = p.Close()
	p, err = Init(path, filepath.Join(dir, "backups"))
	if err != nil {
		t.Fatalf("re-init: %v", err)
	}
	_ = p.Close()
}
