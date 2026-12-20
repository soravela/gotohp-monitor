package gphotos

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"

	"gotohp-monitor/internal/config"
	"gotohp-monitor/internal/hub"
)

func TestSyncFromJSONIndex(t *testing.T) {
	dir := t.TempDir()
	indexPath := filepath.Join(dir, "remote-index.json")
	data := `[{"media_key":"k1","sha1":"abc","filename":"a.jpg","size":10,"taken_at":1,"mime_type":"image/jpeg","url":"http://x"},{"media_key":"k2","filename":"b.jpg","size":20}]`
	if err := os.WriteFile(indexPath, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	writer, _ := sql.Open("sqlite", "file:"+filepath.Join(dir, "db.sqlite")+"?mode=rwc")
	defer writer.Close()
	for _, stmt := range []string{
		"CREATE TABLE remote_assets (media_key TEXT PRIMARY KEY, account TEXT, sha1 TEXT, filename TEXT, size INTEGER, taken_at INTEGER, mime_type TEXT, is_live INTEGER, live_pair_key TEXT, remote_album TEXT, url TEXT, download_status TEXT, local_asset_id INTEGER, local_rel TEXT, last_error TEXT, synced_at TEXT)",
		"CREATE TABLE remote_sync_state (key TEXT PRIMARY KEY, value TEXT, updated_at TEXT)",
		// The reconcile step compares the cloud index against the local library.
		"CREATE TABLE assets (id INTEGER PRIMARY KEY, rel TEXT, dir TEXT, name TEXT, size INTEGER DEFAULT 0, sha1 TEXT, media_key TEXT, status TEXT, source TEXT, deleted_at TEXT, updated_at TEXT, taken_at INTEGER)",
		"CREATE TABLE download_ledger (sha1 TEXT PRIMARY KEY, media_key TEXT, filename TEXT, rel TEXT, size INTEGER, created_at TEXT)",
	} {
		if _, err := writer.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	env := config.Env{RemoteIndexFile: indexPath}
	c := New(env, writer, writer, hub.New())
	n, err := c.Sync(context.Background())
	if err != nil || n != 2 {
		t.Fatalf("sync n=%d err=%v", n, err)
	}
	if got := c.Count(context.Background()); got != 2 {
		t.Fatalf("count=%d", got)
	}
	// Idempotent re-sync (ON CONFLICT).
	n, err = c.Sync(context.Background())
	if err != nil || n != 2 {
		t.Fatalf("resync n=%d err=%v", n, err)
	}
}

func TestSyncClearsRunningOnDBFailure(t *testing.T) {
	dir := t.TempDir()
	indexPath := filepath.Join(dir, "remote-index.json")
	if err := os.WriteFile(indexPath, []byte(`[{"media_key":"k1","filename":"a.jpg","size":10}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Missing tables force PrepareContext to fail mid-Sync.
	writer, _ := sql.Open("sqlite", "file:"+filepath.Join(dir, "empty.sqlite")+"?mode=rwc")
	defer writer.Close()
	_, _ = writer.Exec("CREATE TABLE remote_sync_state (key TEXT PRIMARY KEY, value TEXT, updated_at TEXT)")
	_, _ = writer.Exec("CREATE TABLE remote_assets (wrong_col TEXT)")

	h := hub.New()
	c := New(config.Env{RemoteIndexFile: indexPath}, writer, writer, h)
	if _, err := c.Sync(context.Background()); err == nil {
		t.Fatal("expected Sync to fail on broken schema")
	}
	prog := h.ProgressOf("remote")
	if prog.Running || prog.Phase != "error" {
		t.Fatalf("expected hub remote progress Running=false Phase=error after failure, got %+v", prog)
	}
}

func TestSyncStopsCleanlyOnCancel(t *testing.T) {
	dir := t.TempDir()
	indexPath := filepath.Join(dir, "remote-index.json")
	if err := os.WriteFile(indexPath, []byte(`[{"media_key":"k1","filename":"a.jpg","size":10}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	writer, _ := sql.Open("sqlite", "file:"+filepath.Join(dir, "db.sqlite")+"?mode=rwc")
	defer writer.Close()
	for _, stmt := range []string{
		"CREATE TABLE remote_assets (media_key TEXT PRIMARY KEY, account TEXT, sha1 TEXT, filename TEXT, size INTEGER, taken_at INTEGER, mime_type TEXT, is_live INTEGER, live_pair_key TEXT, remote_album TEXT, url TEXT, download_status TEXT, local_asset_id INTEGER, local_rel TEXT, last_error TEXT, synced_at TEXT)",
		"CREATE TABLE remote_sync_state (key TEXT PRIMARY KEY, value TEXT, updated_at TEXT)",
		"CREATE TABLE assets (id INTEGER PRIMARY KEY, rel TEXT, dir TEXT, name TEXT, size INTEGER DEFAULT 0, sha1 TEXT, media_key TEXT, status TEXT, source TEXT, deleted_at TEXT, updated_at TEXT, taken_at INTEGER)",
		"CREATE TABLE download_ledger (sha1 TEXT PRIMARY KEY, media_key TEXT, filename TEXT, rel TEXT, size INTEGER, created_at TEXT)",
	} {
		if _, err := writer.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	h := hub.New()
	c := New(config.Env{RemoteIndexFile: indexPath}, writer, writer, h)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	n, err := c.Sync(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Sync(canceled) err = %v, want context.Canceled", err)
	}
	if n != 0 || c.Count(context.Background()) != 0 {
		t.Fatalf("Sync(canceled) wrote n=%d count=%d, want 0", n, c.Count(context.Background()))
	}
	prog := h.ProgressOf("remote")
	if prog.Running || prog.Phase != "idle" {
		t.Fatalf("expected hub remote progress Running=false Phase=idle after cancel, got %+v", prog)
	}
}

func TestSafeIndexPathStaysInsideDataDir(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "import"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "import", "idx.json"), []byte("[]"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Relative names resolve under <data>/import.
	if got, ok := SafeIndexPath(root, "idx.json"); !ok || got != filepath.Join(root, "import", "idx.json") {
		t.Fatalf("relative path: got %q ok=%v", got, ok)
	}
	// A path inside the data directory is accepted.
	if _, ok := SafeIndexPath(root, filepath.Join(root, "import", "idx.json")); !ok {
		t.Fatal("absolute path inside data dir rejected")
	}
	// Escapes are rejected.
	for _, bad := range []string{"../../etc/passwd", "/etc/passwd", "/data/../etc/passwd"} {
		if _, ok := SafeIndexPath(root, bad); ok {
			t.Fatalf("escape %q accepted", bad)
		}
	}
	if _, ok := SafeIndexPath("", "x"); ok {
		t.Fatal("empty root accepted")
	}
	// A symlink inside the data directory pointing outside must be rejected.
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.json"), []byte("[]"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "import", "escape")); err != nil {
		t.Fatal(err)
	}
	if _, ok := SafeIndexPath(root, "escape/secret.json"); ok {
		t.Fatal("symlink escape accepted")
	}
}
