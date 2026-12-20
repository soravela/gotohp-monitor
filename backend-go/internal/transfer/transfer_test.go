package transfer

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"gotohp-monitor/internal/config"
	"gotohp-monitor/internal/db"
	"gotohp-monitor/internal/hub"
	"gotohp-monitor/internal/pipeline"
	"gotohp-monitor/internal/store"
)

func TestForbiddenArgs(t *testing.T) {
	for _, cmd := range []string{"gotohp -d", "gotohp --delete", "gotohp upload -d /x"} {
		if !forbiddenArgs.MatchString(cmd) {
			t.Fatalf("should reject %q", cmd)
		}
	}
	for _, cmd := range []string{"gotohp upload", "gotohp --album x"} {
		if forbiddenArgs.MatchString(cmd) {
			t.Fatalf("false positive %q", cmd)
		}
	}
}

func TestAlbumLockDuringRun(t *testing.T) {
	dir := t.TempDir()
	writer, _ := sql.Open("sqlite", "file:"+filepath.Join(dir, "db.sqlite")+"?mode=rwc")
	defer writer.Close()
	_, _ = writer.Exec("CREATE TABLE assets (id INTEGER, rel TEXT, size INTEGER, status TEXT, deleted_at TEXT)")
	env := config.Env{LibraryRoot: dir, GotohpCommand: []string{"gotohp-cli"}}
	u := NewUploader(env, writer, writer, hub.New(), make([]byte, 32))
	// Simulate an active run; album changes must be rejected by the API layer (R4).
	u.mu.Lock()
	u.state = Running
	u.mu.Unlock()
	if !u.IsActive() {
		t.Fatal("expected active")
	}
	_ = context.Background()
}

func TestDownloadNonOverwrite(t *testing.T) {
	dir := t.TempDir()
	targetDir := filepath.Join(dir, "target")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Pre-existing file must never be overwritten.
	existing := filepath.Join(targetDir, "photo.jpg")
	if err := os.WriteFile(existing, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("downloaded"))
	}))
	defer srv.Close()
	writer, _ := sql.Open("sqlite", "file:"+filepath.Join(dir, "db.sqlite")+"?mode=rwc")
	defer writer.Close()
	_, _ = writer.Exec("CREATE TABLE remote_assets (media_key TEXT, url TEXT, download_status TEXT, filename TEXT, size INTEGER)")
	_, _ = writer.Exec("CREATE TABLE download_ledger (sha1 TEXT PRIMARY KEY, media_key TEXT, filename TEXT, rel TEXT, size INTEGER, created_at TEXT)")
	_, _ = writer.Exec("INSERT INTO remote_assets VALUES (?,?,?,?,?)", "key1", srv.URL, "pending", "photo.jpg", 10)
	env := config.Env{DownloadDir: targetDir, DownloadEnabled: true}
	d := NewDownloader(env, writer, writer, hub.New())
	dc := d.snapshotSettings()
	dc.window = ""
	if err := d.downloadOne(context.Background(), remoteItem{mediaKey: "key1", filename: "photo.jpg", url: srv.URL}, dc); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(existing)
	if string(data) != "original" {
		t.Fatal("existing file was overwritten")
	}
	entries, _ := os.ReadDir(targetDir)
	if len(entries) < 2 {
		t.Fatal("expected a separate suffixed file")
	}
}

func TestDownloaderPauseResumeStop(t *testing.T) {
	dir := t.TempDir()
	db, err := openTestDB(filepath.Join(dir, "dl.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`CREATE TABLE remote_assets (media_key TEXT PRIMARY KEY, filename TEXT, size INTEGER, url TEXT, sha1 TEXT, taken_at INTEGER, remote_album TEXT, download_status TEXT, last_error TEXT)`)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = db.Exec(`CREATE TABLE download_ledger (sha1 TEXT PRIMARY KEY, media_key TEXT, filename TEXT, rel TEXT, size INTEGER, created_at TEXT)`)
	for i := 0; i < 10; i++ {
		_, _ = db.Exec(`INSERT INTO remote_assets (media_key, filename, download_status) VALUES (?,?,?)`,
			"mk-"+string(rune('a'+i)), "a.jpg", "pending")
	}
	d := NewDownloader(config.Env{DownloadDir: filepath.Join(dir, "dl"), SimulateDelay: 0.05}, db, db, hub.New())
	if err := d.Start(context.Background(), "simulate", 0); err != nil {
		t.Fatal(err)
	}
	if err := d.Pause(); err != nil {
		t.Fatalf("Pause failed: %v", err)
	}
	if d.State() != Paused {
		t.Fatalf("state = %s, want paused", d.State())
	}
	_ = d.Stop()
}

func TestDownloadBatchPrefetchAndRetryInvalidatesCache(t *testing.T) {
	dir := t.TempDir()
	pool, err := db.Init(filepath.Join(dir, "dl.sqlite"), filepath.Join(dir, "backups"))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	var staleHit atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stale" {
			staleHit.Add(1)
			http.Error(w, "expired", http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte("photo-payload-bytes"))
	}))
	defer srv.Close()

	for i := 0; i < 15; i++ {
		mk := fmt.Sprintf("mk-%02d", i)
		fn := fmt.Sprintf("IMG_%02d.jpg", i)
		_, err := pool.Writer.Exec(
			`INSERT INTO remote_assets (media_key, filename, size, url, sha1, taken_at, remote_album, download_status, synced_at) VALUES (?,?,?,?,?,?,?,?,?)`,
			mk, fn, len("photo-payload-bytes"), "", "", int64(1700000000+i), "Trips", "pending", "2026-12-16T00:00:00Z")
		if err != nil {
			t.Fatal(err)
		}
	}

	var batchMu sync.Mutex
	var batchSizes []int
	var singleCalls atomic.Int32

	env := config.Env{
		DownloadDir:        filepath.Join(dir, "FromGoogle"),
		DownloadMount:      "FromGoogle",
		DownloadEnabled:    true,
		TransferMaxRetries: 1,
	}
	d := NewDownloader(env, pool.Writer, pool.Reader, hub.New())
	if _, err := pool.Writer.Exec(`INSERT INTO settings (key, value, updated_at) VALUES ('download_min_free_gb', '0', '2026-12-16T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	d.SetStore(store.New(env, pool.Writer, pool.Reader, nil))
	d.SetGpmcBatchURLResolver(func(ctx context.Context, mediaKeys []string) (map[string]string, error) {
		batchMu.Lock()
		batchSizes = append(batchSizes, len(mediaKeys))
		batchMu.Unlock()
		out := make(map[string]string, len(mediaKeys))
		for _, k := range mediaKeys {
			if k == "mk-00" {
				out[k] = srv.URL + "/stale"
			} else {
				out[k] = srv.URL + "/ok/" + k
			}
		}
		return out, nil
	})
	d.SetGpmcURLResolver(func(ctx context.Context, mediaKey string) (string, error) {
		singleCalls.Add(1)
		return srv.URL + "/fresh/" + mediaKey, nil
	})

	if err := d.Start(context.Background(), "real", 0); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if !d.IsActive() {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if d.IsActive() {
		t.Fatal("downloader did not finish within timeout")
	}

	batchMu.Lock()
	sizesCopy := append([]int(nil), batchSizes...)
	batchMu.Unlock()
	if len(sizesCopy) != 2 || sizesCopy[0] != 10 || sizesCopy[1] != 5 {
		t.Fatalf("expected 2 batch calls [10, 5], got %v", sizesCopy)
	}
	if staleHit.Load() != 1 || singleCalls.Load() != 1 {
		t.Fatalf("expected 1 stale hit + 1 single refresh call, got stale=%d single=%d", staleHit.Load(), singleCalls.Load())
	}

	var doneCount int
	if err := pool.Reader.QueryRow(`SELECT COUNT(*) FROM remote_assets WHERE download_status='done'`).Scan(&doneCount); err != nil {
		t.Fatal(err)
	}
	if doneCount != 15 {
		t.Fatalf("doneCount = %d, want 15", doneCount)
	}
}

func TestUploaderAppendUnitsDuringRun(t *testing.T) {
	dir := t.TempDir()
	pool, err := db.Init(filepath.Join(dir, "up.sqlite"), filepath.Join(dir, "backups"))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	u := NewUploader(config.Env{LibraryRoot: dir, SimulateDelay: 0.05}, pool.Writer, pool.Reader, hub.New(), make([]byte, 32))

	u1 := pipeline.Unit{Kind: "single", Rels: []string{"a.jpg"}, AssetIDs: []int64{1}, PendingIDs: []int64{1}, Size: 100}
	u2 := pipeline.Unit{Kind: "single", Rels: []string{"b.jpg"}, AssetIDs: []int64{2}, PendingIDs: []int64{2}, Size: 200}
	u3 := pipeline.Unit{Kind: "single", Rels: []string{"c.jpg"}, AssetIDs: []int64{3}, PendingIDs: []int64{3}, Size: 300}

	// Idle uploader ignores appends.
	if got := u.AppendUnits([]pipeline.Unit{u1}); got != 0 {
		t.Fatalf("idle AppendUnits = %d, want 0", got)
	}

	if err := u.Start(context.Background(), StartOptions{
		Mode: "simulate", Threads: 2, Units: []pipeline.Unit{u1, u2},
	}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := u.Pause(); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	// Overlapping (u2) + new (u3) while paused: only u3 should be appended.
	if got := u.AppendUnits([]pipeline.Unit{u2, u3}); got != 1 {
		t.Fatalf("paused AppendUnits = %d, want 1", got)
	}
	st := u.StatusPayload(context.Background())
	runObj, _ := st["run"].(map[string]any)
	if tot, _ := runObj["total"].(int64); tot != 3 {
		t.Fatalf("run.total = %v, want 3", runObj["total"])
	}
	if bt, _ := runObj["bytes_total"].(int64); bt != 600 {
		t.Fatalf("run.bytes_total = %v, want 600", runObj["bytes_total"])
	}
	if err := u.Resume(); err != nil {
		t.Fatalf("Resume: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && u.IsActive() {
		time.Sleep(20 * time.Millisecond)
	}
	if u.IsActive() {
		t.Fatal("uploader did not finish within timeout")
	}
	runs := u.Runs(context.Background(), 1)
	if len(runs) != 1 || runs[0]["processed"] != int64(3) || runs[0]["total"] != int64(3) || runs[0]["bytes_total"] != int64(600) {
		t.Fatalf("unexpected finished run summary: %+v", runs)
	}

	// Limited run rejects dynamic appends.
	if err := u.Start(context.Background(), StartOptions{
		Mode: "simulate", Limit: 1, Threads: 1, Units: []pipeline.Unit{u1, u2},
	}); err != nil {
		t.Fatalf("Start limited: %v", err)
	}
	if got := u.AppendUnits([]pipeline.Unit{u3}); got != 0 {
		t.Fatalf("limited AppendUnits = %d, want 0", got)
	}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && u.IsActive() {
		time.Sleep(20 * time.Millisecond)
	}
}
