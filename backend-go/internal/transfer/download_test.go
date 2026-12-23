package transfer

import (
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"gotohp-monitor/internal/config"
	"gotohp-monitor/internal/hub"
	"gotohp-monitor/internal/store"
)

// The download window must accept times inside it, reject times outside it,
// and handle a window that crosses midnight.
func TestInWindow(t *testing.T) {
	mk := func(h, m int) time.Time { return time.Date(2026, 12, 16, h, m, 0, 0, time.Local) }
	if !inWindow("", mk(3, 0)) {
		t.Fatal("空窗口应该总是允许")
	}
	if inWindow("01:00-07:00", mk(0, 30)) {
		t.Fatal("窗口开始前不应该允许")
	}
	if !inWindow("01:00-07:00", mk(3, 0)) {
		t.Fatal("窗口内应该允许")
	}
	if inWindow("01:00-07:00", mk(8, 0)) {
		t.Fatal("窗口结束后不应该允许")
	}
	if !inWindow("22:00-06:00", mk(23, 0)) {
		t.Fatal("跨午夜窗口的晚段应该允许")
	}
	if !inWindow("22:00-06:00", mk(5, 0)) {
		t.Fatal("跨午夜窗口的早段应该允许")
	}
	if inWindow("22:00-06:00", mk(12, 0)) {
		t.Fatal("跨午夜窗口的中午不应该允许")
	}
	if !inWindow("bad", mk(3, 0)) {
		t.Fatal("非法窗口应该退化为允许")
	}
}

// safeName must keep a hostile filename inside a single path segment.
func TestSafeName(t *testing.T) {
	for raw, want := range map[string]string{
		"photo.jpg":        "photo.jpg",
		"":                 "download.bin",
		".":                "download.bin",
		"..":               "download.bin",
		"../../etc/passwd": ".._.._etc_passwd",
		"a/b.jpg":          "a_b.jpg",
		`a\b.jpg`:          "a_b.jpg",
		"  spaced.jpg  ":   "spaced.jpg",
	} {
		if got := safeName(raw); got != want {
			t.Fatalf("safeName(%q) = %q, want %q", raw, got, want)
		}
	}
}

// targetPath honours the layout and never collides with an existing file.
func TestTargetPathLayouts(t *testing.T) {
	dir := t.TempDir()
	dc := &downloadContext{layout: "ym"}
	it := remoteItem{filename: "IMG_001.jpg", takenAt: time.Date(2026, 3, 4, 10, 0, 0, 0, time.Local).Unix()}
	rel, target := dc.targetPath(it, "aabbccdd", dir, "FromGoogle")
	if rel != "FromGoogle/2026/03/IMG_001.jpg" {
		t.Fatalf("rel = %q", rel)
	}
	if target != filepath.Join(dir, "2026", "03", "IMG_001.jpg") {
		t.Fatalf("target = %q", target)
	}
	dc2 := &downloadContext{layout: "flat"}
	rel2, target2 := dc2.targetPath(it, "aabbccdd", dir, "FromGoogle")
	if rel2 != "FromGoogle/IMG_001.jpg" || target2 != filepath.Join(dir, "IMG_001.jpg") {
		t.Fatalf("flat: rel=%q target=%q", rel2, target2)
	}
	dc3 := &downloadContext{layout: "album"}
	it3 := it
	it3.album = "Trip 2026"
	rel3, _ := dc3.targetPath(it3, "aabbccdd", dir, "FromGoogle")
	if !strings.HasPrefix(rel3, "FromGoogle/Trip 2026/") {
		t.Fatalf("album: rel=%q", rel3)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	relC, targetC := dc.targetPath(it, "aabbccdd", dir, "FromGoogle")
	if targetC == target {
		t.Fatalf("collision target = existing file %q", targetC)
	}
	if !strings.Contains(relC, "IMG_001_gp_") {
		t.Fatalf("collision rel = %q", relC)
	}
}

// openTestDB opens a throwaway SQLite database.
func openTestDB(path string) (*sql.DB, error) {
	return sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?mode=rwc")
}

func sha1HexOf(b []byte) string {
	sum := sha1.Sum(b)
	return hex.EncodeToString(sum[:])
}

// alreadyDownloaded must consult both ledger keys (media key and content hash).
func TestAlreadyDownloadedLedgerKeys(t *testing.T) {
	dir := t.TempDir()
	db, err := openTestDB(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE download_ledger (sha1 TEXT PRIMARY KEY, media_key TEXT, filename TEXT, rel TEXT, size INTEGER, created_at TEXT)`); err != nil {
		t.Fatal(err)
	}
	env := config.Env{DataDir: dir, DownloadDir: filepath.Join(dir, "target"), DownloadMount: "FromGoogle", DownloadEnabled: true}
	d := NewDownloader(env, db, db, hub.New())
	_, _ = db.Exec(`INSERT INTO download_ledger (sha1, media_key, filename, rel, size, created_at) VALUES ('mk:key1','key1','a.jpg','FromGoogle/a.jpg',10,datetime('now'))`)
	if !d.alreadyDownloaded(context.Background(), remoteItem{mediaKey: "key1"}) {
		t.Fatal("按 media_key 应该命中台账")
	}
	_, _ = db.Exec(`INSERT INTO download_ledger (sha1, media_key, filename, rel, size, created_at) VALUES ('abc','key2','b.jpg','FromGoogle/b.jpg',10,datetime('now'))`)
	if !d.alreadyDownloaded(context.Background(), remoteItem{mediaKey: "key2", sha1: "abc"}) {
		t.Fatal("按 sha1 应该命中台账")
	}
	if d.alreadyDownloaded(context.Background(), remoteItem{mediaKey: "key3"}) {
		t.Fatal("未知条目不应该命中台账")
	}
}

// The download must resolve the address through the URL chain when the index
// row carries none, and verify the content hash when the index knows it.
func TestDownloadOneURLChainAndVerify(t *testing.T) {
	dir := t.TempDir()
	targetDir := filepath.Join(dir, "target")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	payload := []byte("jpeg-bytes")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer srv.Close()
	sha1Hex := sha1HexOf(payload)
	db, err := openTestDB(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, stmt := range []string{
		`CREATE TABLE remote_assets (media_key TEXT PRIMARY KEY, url TEXT, download_status TEXT, filename TEXT, size INTEGER, sha1 TEXT, taken_at INTEGER, remote_album TEXT, local_rel TEXT, last_error TEXT)`,
		`CREATE TABLE download_ledger (sha1 TEXT PRIMARY KEY, media_key TEXT, filename TEXT, rel TEXT, size INTEGER, created_at TEXT)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO remote_assets VALUES ('key1','','pending','c.jpg',?,?,'0','',NULL,NULL)`, len(payload), sha1Hex); err != nil {
		t.Fatal(err)
	}
	env := config.Env{DataDir: dir, DownloadDir: targetDir, DownloadMount: "FromGoogle", DownloadEnabled: true}
	d := NewDownloader(env, db, db, hub.New())
	d.SetGpmcURLResolver(func(ctx context.Context, mediaKey string) (string, error) {
		return srv.URL, nil
	})
	dc := d.snapshotSettings()
	// The index URL is empty; the resolver must be consulted.
	if err := d.downloadOne(context.Background(), remoteItem{mediaKey: "key1", filename: "c.jpg", size: int64(len(payload)), sha1: sha1Hex, url: ""}, dc); err != nil {
		t.Fatalf("downloadOne: %v", err)
	}
	// The ledger must carry the real content hash, not a fabricated key.
	var ledgerKey string
	if err := db.QueryRow(`SELECT sha1 FROM download_ledger WHERE media_key='key1'`).Scan(&ledgerKey); err != nil {
		t.Fatal(err)
	}
	if ledgerKey != sha1Hex {
		t.Fatalf("台账键 = %q, want 内容哈希 %q", ledgerKey, sha1Hex)
	}
	var status, localRel string
	if err := db.QueryRow(`SELECT download_status, local_rel FROM remote_assets WHERE media_key='key1'`).Scan(&status, &localRel); err != nil {
		t.Fatal(err)
	}
	if status != "done" {
		t.Fatalf("download_status = %q", status)
	}
	if !strings.HasPrefix(localRel, "FromGoogle/") {
		t.Fatalf("local_rel = %q", localRel)
	}
	// A Storage-Saver / re-muxed download with valid HTTP length succeeds and stores the actual content SHA1.
	_, _ = db.Exec(`DELETE FROM download_ledger`)
	_, _ = db.Exec(`UPDATE remote_assets SET download_status='pending' WHERE media_key='key1'`)
	reencoded := []byte("storage-saver-reencoded-bytes")
	reSum := sha1.Sum(reencoded)
	reHex := hex.EncodeToString(reSum[:])
	ssSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(reencoded)
	}))
	defer ssSrv.Close()
	d.SetGpmcURLResolver(func(ctx context.Context, mediaKey string) (string, error) {
		return ssSrv.URL, nil
	})
	if err := d.downloadOne(context.Background(), remoteItem{mediaKey: "key1", filename: "c2.jpg", size: int64(len(payload)), sha1: sha1Hex, url: ""}, dc); err != nil {
		t.Fatalf("storage-saver download should succeed: %v", err)
	}
	var ledgerSS string
	_ = db.QueryRow(`SELECT sha1 FROM download_ledger WHERE media_key='key1'`).Scan(&ledgerSS)
	if ledgerSS != reHex {
		t.Fatalf("storage-saver ledger sha1 = %q, want actual sha1 %q", ledgerSS, reHex)
	}

	// A truncated HTTP transfer (Content-Length mismatch) or empty body must fail and never be marked done.
	_, _ = db.Exec(`DELETE FROM download_ledger`)
	_, _ = db.Exec(`UPDATE remote_assets SET download_status='pending' WHERE media_key='key1'`)
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000")
		_, _ = w.Write([]byte("short"))
	}))
	defer bad.Close()
	d.SetGpmcURLResolver(func(ctx context.Context, mediaKey string) (string, error) {
		return bad.URL, nil
	})
	if err := d.downloadOne(context.Background(), remoteItem{mediaKey: "key1", filename: "c3.jpg", size: 1000, sha1: sha1Hex, url: ""}, dc); err == nil {
		t.Fatal("truncated HTTP transfer should fail")
	}
	var status2 string
	_ = db.QueryRow(`SELECT download_status FROM remote_assets WHERE media_key='key1'`).Scan(&status2)
	if status2 == "done" {
		t.Fatal("truncated transfer must not be marked done")
	}
}

func TestInWindowAsiaShanghaiAndLiveStatusOverlay(t *testing.T) {
	shanghai := time.FixedZone("CST", 8*3600)
	if !inWindow("01:00-07:00", time.Date(2026, 12, 16, 3, 30, 0, 0, shanghai)) {
		t.Fatal("expected 03:30 Asia/Shanghai to be in 01:00-07:00")
	}
	if inWindow("01:00-07:00", time.Date(2026, 12, 16, 17, 23, 0, 0, shanghai)) {
		t.Fatal("expected 17:23 Asia/Shanghai to be outside 01:00-07:00")
	}
	if !inWindow("23:00-06:00", time.Date(2026, 12, 16, 0, 15, 0, 0, shanghai)) {
		t.Fatal("expected 00:15 Asia/Shanghai to be inside cross-midnight 23:00-06:00")
	}

	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE runs (
		id INTEGER PRIMARY KEY AUTOINCREMENT, mode TEXT, status TEXT, threads INTEGER, album TEXT,
		live INTEGER, total INTEGER, processed INTEGER DEFAULT 0, succeeded INTEGER DEFAULT 0,
		skipped INTEGER DEFAULT 0, failed INTEGER DEFAULT 0, bytes_total INTEGER DEFAULT 0,
		bytes_done INTEGER DEFAULT 0, stop_reason TEXT, started_at TEXT, finished_at TEXT, updated_at TEXT
	)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO runs (mode, status, threads, album, live, total, bytes_total, started_at, updated_at) VALUES ('real','running',4,'',1,100,1000,'2026-12-16T00:00:00Z','2026-12-16T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}

	u := NewUploader(config.Env{}, db, db, hub.New(), make([]byte, 32))
	u.mu.Lock()
	u.state = Running
	u.runID = 1
	u.startedAt = time.Now().Add(-10 * time.Second)
	u.total = 100
	u.processed = 17
	u.succeeded = 15
	u.skipped = 1
	u.failed = 1
	u.bytesDone = 512
	u.bytesTotal = 1000
	u.mu.Unlock()

	st := u.StatusPayload(context.Background())
	runMap, ok := st["run"].(map[string]any)
	if !ok {
		t.Fatalf("missing run in StatusPayload: %#v", st)
	}
	if runMap["processed"] != int64(17) || runMap["succeeded"] != int64(15) || runMap["skipped"] != int64(1) || runMap["failed"] != int64(1) {
		t.Fatalf("active run overlay = %#v, want processed=17, succeeded=15, skipped=1, failed=1", runMap)
	}
}

func TestFixedSlotsPreservePositions(t *testing.T) {
	u := NewUploader(config.Env{}, nil, nil, hub.New(), make([]byte, 32))
	u.mu.Lock()
	u.threads = 3
	u.slots = make([]inflightSlot, 3)
	u.mu.Unlock()

	u.setProgressSlot("/p/a.jpg", "/p/a.jpg", "a.jpg", "uploading", 10, 100)
	u.setProgressSlot("/p/b.jpg", "/p/b.jpg", "b.jpg", "uploading", 20, 200)
	u.setProgressSlot("/p/c.jpg", "/p/c.jpg", "c.jpg", "uploading", 30, 300)

	// Finishing slot 0 (/p/a.jpg) must leave /p/b.jpg at index 1 and /p/c.jpg at index 2.
	u.clearProgressSlots("/p/a.jpg", []string{"/p/a.jpg"})
	u.mu.Lock()
	inf := serializeSlots(u.slots, true)
	infIdle := serializeSlots(make([]inflightSlot, 3), false)
	u.mu.Unlock()
	if len(inf) != 3 || inf[0]["empty"] != true || inf[1]["name"] != "b.jpg" || inf[2]["name"] != "c.jpg" {
		t.Fatalf("after clearing slot 0, got %#v", inf)
	}
	if len(infIdle) != 0 {
		t.Fatalf("idle serializeSlots(..., false) = %#v, want empty slice", infIdle)
	}
	// Empty slots remain visible while active when keepEmpty=true (prevents UI flicker between items/batches).
	if emptyActive := serializeSlots(make([]inflightSlot, 4), true); len(emptyActive) != 4 {
		t.Fatalf("active empty serializeSlots(..., true) len = %d, want 4", len(emptyActive))
	}

	// Next file /p/d.jpg reuses free slot 0 without disturbing slots 1 and 2.
	u.setProgressSlot("/p/d.jpg", "/p/d.jpg", "d.jpg", "uploading", 5, 50)
	u.mu.Lock()
	inf2 := serializeSlots(u.slots, true)
	u.mu.Unlock()
	if inf2[0]["name"] != "d.jpg" || inf2[1]["name"] != "b.jpg" || inf2[2]["name"] != "c.jpg" {
		t.Fatalf("after reusing slot 0, got %#v", inf2)
	}

	// Live Photo pair sharing slotKey must share the same slot and never expand beyond threads.
	u.resetAllProgressSlots()
	u.setProgressSlot("unit:101", "/p/LP.HEIC", "LP.HEIC", "uploading", 0, 0)
	time.Sleep(2 * time.Millisecond)
	u.setProgressSlot("unit:101", "/p/LP.MOV", "LP.MOV", "uploading", 0, 0)
	time.Sleep(2 * time.Millisecond)
	u.setProgressSlot("unit:102", "/p/B.JPG", "B.JPG", "uploading", 40, 400)
	time.Sleep(2 * time.Millisecond)
	u.setProgressSlot("unit:103", "/p/C.JPG", "C.JPG", "uploading", 85, 600)
	// Overflow arrival (4th distinct unit while 3 slots are active) must evict the stalest (LRU) slot
	// (unit:101 @ 0%) instead of starving actively uploading unit:103 @ 85%, and never expand past 3 slots!
	u.setProgressSlot("unit:104", "/p/D.JPG", "D.JPG", "uploading", 5, 10)
	u.mu.Lock()
	slotLen := len(u.slots)
	inf3 := serializeSlots(u.slots, true)
	u.mu.Unlock()
	if slotLen != 3 || len(inf3) != 3 {
		t.Fatalf("slot cap violated: len(u.slots)=%d len(inf3)=%d, want 3", slotLen, len(inf3))
	}
	if inf3[0]["name"] != "D.JPG" {
		t.Fatalf("expected overflow unit:104 to evict oldest slot 0, got slot 0 = %#v", inf3[0])
	}
	if inf3[2]["name"] != "C.JPG" {
		t.Fatalf("expected active slot 2 (C.JPG @ 85%%) to be preserved, got %#v", inf3[2])
	}

	// StatusPayload while active adds in-flight bytesDone without touching DB.
	u.mu.Lock()
	u.state = Running
	u.phase = "uploading"
	u.runID = 9
	u.total = 10
	u.processed = 1
	u.bytesDone = 1000
	u.bytesTotal = 5000
	u.startedAt = time.Now().Add(-5 * time.Second)
	u.mu.Unlock()
	st := u.StatusPayload(context.Background())
	rm := st["run"].(map[string]any)
	// Active slots have bytesDone 10 + 400 + 600 = 1010 -> 1000 + 1010 = 2010
	if rm["bytes_done"] != int64(2010) {
		t.Fatalf("in-memory run bytes_done = %v, want 2010", rm["bytes_done"])
	}
}

func TestDownloaderIncludesFailedPicksAndAutoRetries(t *testing.T) {
	dir := t.TempDir()
	targetDir := filepath.Join(dir, "FromGoogle")
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()

	for _, stmt := range []string{
		`CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT)`,
		`CREATE TABLE remote_assets (media_key TEXT PRIMARY KEY, url TEXT, download_status TEXT, filename TEXT, size INTEGER, sha1 TEXT, taken_at INTEGER, remote_album TEXT, local_rel TEXT, last_error TEXT)`,
		`CREATE TABLE download_ledger (sha1 TEXT PRIMARY KEY, media_key TEXT, filename TEXT, rel TEXT, size INTEGER, created_at TEXT)`,
		`CREATE TABLE download_runs (id INTEGER PRIMARY KEY AUTOINCREMENT, mode TEXT, status TEXT, filter TEXT, total INTEGER DEFAULT 0, processed INTEGER DEFAULT 0, succeeded INTEGER DEFAULT 0, skipped INTEGER DEFAULT 0, failed INTEGER DEFAULT 0, bytes_total INTEGER DEFAULT 0, bytes_done INTEGER DEFAULT 0, stop_reason TEXT, started_at TEXT, finished_at TEXT, updated_at TEXT)`,
		`CREATE TABLE download_items (id INTEGER PRIMARY KEY AUTOINCREMENT, run_id INTEGER, media_key TEXT, filename TEXT, status TEXT, attempts INTEGER DEFAULT 0, error TEXT, error_class TEXT, target_rel TEXT, updated_at TEXT)`,
		`CREATE TABLE assets (id INTEGER PRIMARY KEY AUTOINCREMENT, rel TEXT UNIQUE, dir TEXT, name TEXT, ext TEXT, kind TEXT, size INTEGER, mtime_ns INTEGER, sha1 TEXT, hash TEXT, status TEXT, reason TEXT, media_key TEXT, source TEXT, first_seen_at TEXT, updated_at TEXT)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}

	payload := []byte("retry-ok-bytes")
	sum := sha1.Sum(payload)
	sha1Hex := hex.EncodeToString(sum[:])

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	// Seed as 'failed' to confirm Start picks up failed items automatically without a separate retry button.
	if _, err := db.Exec(`INSERT INTO settings (key, value) VALUES ('download_min_free_gb', '0')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO remote_assets VALUES ('k-retry',?,'failed','retry.jpg',?,?,0,'',NULL,NULL)`, srv.URL, len(payload), sha1Hex); err != nil {
		t.Fatal(err)
	}
	env := config.Env{
		DataDir: dir, DownloadDir: targetDir, DownloadMount: "FromGoogle",
		DownloadEnabled: true, TransferMaxRetries: 3,
	}
	d := NewDownloader(env, db, db, hub.New())
	d.SetStore(store.New(env, db, db, nil))
	if err := d.Start(context.Background(), "real", 0); err != nil {
		t.Fatalf("d.Start: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for d.IsActive() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if d.IsActive() {
		t.Fatal("downloader still active after 5s")
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("HTTP hits = %d, want 2 (1 initial 500 + 1 auto-retry 200)", got)
	}
	var st string
	_ = db.QueryRow(`SELECT download_status FROM remote_assets WHERE media_key='k-retry'`).Scan(&st)
	if st != "done" {
		t.Fatalf("download_status = %q, want done", st)
	}
}

func TestDownloadTargetPathAlbumTraversalGuard(t *testing.T) {
	dir := t.TempDir()
	dc := downloadContext{layout: "album"}
	for _, album := range []string{"..", ".", "../escape", `..\escape`, "/abs"} {
		rel, target := dc.targetPath(remoteItem{mediaKey: "k1", filename: "a.jpg", album: album}, "abcdef123456", dir, "FromGoogle")
		cleanRoot := filepath.Clean(dir)
		cleanTarget := filepath.Clean(target)
		if !strings.HasPrefix(cleanTarget, cleanRoot+string(filepath.Separator)) {
			t.Fatalf("album %q escaped download dir: target=%q root=%q", album, target, dir)
		}
		for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
			if seg == ".." || seg == "." {
				t.Fatalf("album %q left dot segment %q in rel %q", album, seg, rel)
			}
		}
	}
}

func newResumeTestDB(t *testing.T, dir string) *sql.DB {
	t.Helper()
	db, err := openTestDB(filepath.Join(dir, "resume.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, stmt := range []string{
		`CREATE TABLE remote_assets (media_key TEXT PRIMARY KEY, url TEXT, download_status TEXT, filename TEXT, size INTEGER, sha1 TEXT, taken_at INTEGER, remote_album TEXT, local_rel TEXT, last_error TEXT)`,
		`CREATE TABLE download_ledger (sha1 TEXT PRIMARY KEY, media_key TEXT, filename TEXT, rel TEXT, size INTEGER, created_at TEXT)`,
		`CREATE TABLE download_partials (media_key TEXT PRIMARY KEY, target_rel TEXT NOT NULL DEFAULT '', expected_size INTEGER NOT NULL DEFAULT 0, downloaded_bytes INTEGER NOT NULL DEFAULT 0, etag TEXT NOT NULL DEFAULT '', last_modified TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL)`,
		`CREATE TABLE assets (id INTEGER PRIMARY KEY AUTOINCREMENT, rel TEXT UNIQUE, dir TEXT, name TEXT, ext TEXT, kind TEXT, size INTEGER, mtime_ns INTEGER, sha1 TEXT, hash TEXT, status TEXT, reason TEXT, media_key TEXT, source TEXT, first_seen_at TEXT, updated_at TEXT)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func TestParseContentRange(t *testing.T) {
	start, total, ok := parseContentRange("bytes 100-199/200")
	if !ok || start != 100 || total != 200 {
		t.Fatalf("parseContentRange = (%d,%d,%v), want (100,200,true)", start, total, ok)
	}
	if _, _, ok := parseContentRange("bytes */200"); ok {
		t.Fatal("bytes */200 should not parse as a content range start")
	}
	if _, _, ok := parseContentRange("garbage"); ok {
		t.Fatal("garbage should not parse")
	}
}

func TestDownloadByteRangeResumeAfterInterruptedTransfer(t *testing.T) {
	dir := t.TempDir()
	db := newResumeTestDB(t, dir)
	targetDir := filepath.Join(dir, "FromGoogle")
	payload := make([]byte, 256*1024)
	for i := range payload {
		payload[i] = byte((i*31 + 7) % 251)
	}
	sha1Hex := sha1HexOf(payload)
	split := 100 * 1024
	var calls atomic.Int32
	var sawRange atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
			_, _ = w.Write(payload[:split])
			return
		}
		rng := r.Header.Get("Range")
		if rng != fmt.Sprintf("bytes=%d-", split) {
			t.Errorf("unexpected resume Range header: %q", rng)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		sawRange.Store(true)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", split, len(payload)-1, len(payload)))
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)-split))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(payload[split:])
	}))
	defer srv.Close()
	env := config.Env{DataDir: dir, DownloadDir: targetDir, DownloadMount: "FromGoogle", DownloadEnabled: true}
	d := NewDownloader(env, db, db, hub.New())
	d.SetGpmcURLResolver(func(ctx context.Context, mediaKey string) (string, error) { return srv.URL, nil })
	dc := d.snapshotSettings()
	it := remoteItem{mediaKey: "mk-resume", filename: "resume.jpg", size: int64(len(payload)), sha1: sha1Hex}
	_, targetPath := dc.targetPath(it, it.contentDigest(), targetDir, "FromGoogle")
	if err := d.downloadOne(context.Background(), it, dc); err == nil {
		t.Fatal("first interrupted download should fail")
	}
	staging := d.stagingPathFor(it, dc)
	st, err := os.Stat(staging)
	if err != nil || st.Size() != int64(split) {
		t.Fatalf("partial staging after interruption: err=%v size=%v want %d", err, st, split)
	}
	var downloaded int64
	var partialCount int
	_ = db.QueryRow(`SELECT downloaded_bytes FROM download_partials WHERE media_key=?`, it.mediaKey).Scan(&downloaded)
	_ = db.QueryRow(`SELECT COUNT(*) FROM download_partials WHERE media_key=?`, it.mediaKey).Scan(&partialCount)
	if partialCount != 1 || downloaded != int64(split) {
		t.Fatalf("partial row count=%d downloaded=%d, want 1/%d", partialCount, downloaded, split)
	}
	dc2 := d.snapshotSettings()
	if err := d.downloadOne(context.Background(), it, dc2); err != nil {
		t.Fatalf("resumed download failed: %v", err)
	}
	if !sawRange.Load() {
		t.Fatal("second attempt did not send Range header")
	}
	if _, err := os.Stat(staging); !os.IsNotExist(err) {
		t.Fatalf("staging should be removed after completion, err=%v", err)
	}
	gotBytes, err := os.ReadFile(targetPath)
	if err != nil {
		t.Fatalf("target file missing: %v", err)
	}
	if string(gotBytes) != string(payload) {
		t.Fatalf("target size=%d want %d or content mismatch", len(gotBytes), len(payload))
	}
	var ledgerCount, partialLeft int
	_ = db.QueryRow(`SELECT COUNT(*) FROM download_ledger WHERE media_key=?`, it.mediaKey).Scan(&ledgerCount)
	_ = db.QueryRow(`SELECT COUNT(*) FROM download_partials WHERE media_key=?`, it.mediaKey).Scan(&partialLeft)
	if ledgerCount != 1 || partialLeft != 0 {
		t.Fatalf("ledger=%d partialLeft=%d, want 1/0", ledgerCount, partialLeft)
	}
}

func TestDownloadResumeServerIgnoresRangeReturns200(t *testing.T) {
	dir := t.TempDir()
	db := newResumeTestDB(t, dir)
	targetDir := filepath.Join(dir, "FromGoogle")
	payload := []byte(strings.Repeat("0123456789abcdef", 128)) // 2048 bytes
	split := 1000
	env := config.Env{DataDir: dir, DownloadDir: targetDir, DownloadMount: "FromGoogle", DownloadEnabled: true}
	d := NewDownloader(env, db, db, hub.New())
	dc := d.snapshotSettings()
	it := remoteItem{mediaKey: "mk-200", filename: "fallback.jpg", size: int64(len(payload)), sha1: sha1HexOf(payload)}
	_, targetPath200 := dc.targetPath(it, it.contentDigest(), targetDir, "FromGoogle")
	staging := d.stagingPathFor(it, dc)
	if err := os.MkdirAll(filepath.Dir(staging), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staging, payload[:split], 0o600); err != nil {
		t.Fatal(err)
	}
	d.upsertDownloadPartial(context.Background(), downloadPartial{mediaKey: it.mediaKey, expectedSize: int64(len(payload)), downloaded: int64(split)})
	var rngHeader atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rngHeader.Store(r.Header.Get("Range"))
		_, _ = w.Write(payload) // 200 OK ignoring Range
	}))
	defer srv.Close()
	d.SetGpmcURLResolver(func(ctx context.Context, mediaKey string) (string, error) { return srv.URL, nil })
	if err := d.downloadOne(context.Background(), it, dc); err != nil {
		t.Fatalf("download fallback to 200 failed: %v", err)
	}
	if got, _ := rngHeader.Load().(string); got != fmt.Sprintf("bytes=%d-", split) {
		t.Fatalf("Range header = %q, want bytes=%d-", got, split)
	}
	gotBytes, err := os.ReadFile(targetPath200)
	if err != nil || string(gotBytes) != string(payload) {
		t.Fatalf("fallback target mismatch: err=%v len=%d want %d", err, len(gotBytes), len(payload))
	}
}

func TestDownloadResume403KeepsPartialThenRefreshesURL(t *testing.T) {
	dir := t.TempDir()
	db := newResumeTestDB(t, dir)
	targetDir := filepath.Join(dir, "FromGoogle")
	payload := make([]byte, 8192)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	split := 3000
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("expired") == "1" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		rng := r.Header.Get("Range")
		if rng != fmt.Sprintf("bytes=%d-", split) {
			t.Errorf("unexpected Range after URL refresh: %q", rng)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", split, len(payload)-1, len(payload)))
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)-split))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(payload[split:])
	}))
	defer srv.Close()
	env := config.Env{DataDir: dir, DownloadDir: targetDir, DownloadMount: "FromGoogle", DownloadEnabled: true}
	d := NewDownloader(env, db, db, hub.New())
	resolverCalls := 0
	d.SetGpmcURLResolver(func(ctx context.Context, mediaKey string) (string, error) {
		resolverCalls++
		if resolverCalls == 1 {
			return srv.URL + "?expired=1", nil
		}
		return srv.URL, nil
	})
	dc := d.snapshotSettings()
	it := remoteItem{mediaKey: "mk-403", filename: "expired.jpg", size: int64(len(payload)), sha1: sha1HexOf(payload)}
	_, targetPath403 := dc.targetPath(it, it.contentDigest(), targetDir, "FromGoogle")
	staging := d.stagingPathFor(it, dc)
	if err := os.MkdirAll(filepath.Dir(staging), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staging, payload[:split], 0o600); err != nil {
		t.Fatal(err)
	}
	d.upsertDownloadPartial(context.Background(), downloadPartial{mediaKey: it.mediaKey, expectedSize: int64(len(payload)), downloaded: int64(split)})
	// First attempt hits expired URL (403) and must preserve the partial.
	if err := d.downloadOneWithOptions(context.Background(), it, dc, false, nil); err == nil {
		t.Fatal("403 expired URL should fail")
	}
	if st, err := os.Stat(staging); err != nil || st.Size() != int64(split) {
		t.Fatalf("403 must preserve partial, err=%v st=%v want %d", err, st, split)
	}
	// Second attempt refreshes the URL and resumes from the same offset.
	if err := d.downloadOneWithOptions(context.Background(), it, dc, true, nil); err != nil {
		t.Fatalf("resumed download after URL refresh failed: %v", err)
	}
	if resolverCalls < 2 {
		t.Fatalf("URL resolver calls = %d, want >= 2", resolverCalls)
	}
	gotBytes, err := os.ReadFile(targetPath403)
	if err != nil || string(gotBytes) != string(payload) {
		t.Fatalf("resumed target mismatch: err=%v len=%d want %d", err, len(gotBytes), len(payload))
	}
}

func TestDownloadResume416HandlesCompletePartial(t *testing.T) {
	dir := t.TempDir()
	db := newResumeTestDB(t, dir)
	targetDir := filepath.Join(dir, "FromGoogle")
	payload := []byte(strings.Repeat("resume-416-", 256))
	env := config.Env{DataDir: dir, DownloadDir: targetDir, DownloadMount: "FromGoogle", DownloadEnabled: true}
	d := NewDownloader(env, db, db, hub.New())
	dc := d.snapshotSettings()
	it := remoteItem{mediaKey: "mk-416", filename: "complete.jpg", size: int64(len(payload)), sha1: sha1HexOf(payload)}
	_, targetPath416 := dc.targetPath(it, it.contentDigest(), targetDir, "FromGoogle")
	staging := d.stagingPathFor(it, dc)
	if err := os.MkdirAll(filepath.Dir(staging), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staging, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
	}))
	defer srv.Close()
	d.SetGpmcURLResolver(func(ctx context.Context, mediaKey string) (string, error) { return srv.URL, nil })
	if err := d.downloadOne(context.Background(), it, dc); err == nil {
		t.Fatal("416 with complete partial must reset instead of finalizing unverified bytes")
	}
	if _, err := os.Stat(targetPath416); !os.IsNotExist(err) {
		t.Fatalf("416 should not publish final file: %v", err)
	}
	if _, err := os.Stat(staging); !os.IsNotExist(err) {
		t.Fatalf("416 should reset staging: %v", err)
	}
}

func TestCleanupStalePartialsPreservesValid(t *testing.T) {
	dir := t.TempDir()
	db := newResumeTestDB(t, dir)
	dlDir := filepath.Join(dir, "dl")
	if err := os.MkdirAll(dlDir, 0o755); err != nil {
		t.Fatal(err)
	}
	valid := filepath.Join(dlDir, PartialFileName("mk-valid"))
	orphan := filepath.Join(dlDir, PartialFileName("mk-orphan"))
	oversized := filepath.Join(dlDir, PartialFileName("mk-big"))
	stale := filepath.Join(dlDir, PartialFileName("mk-stale"))
	if err := os.WriteFile(valid, make([]byte, 100), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(orphan, make([]byte, 50), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oversized, make([]byte, 300), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stale, make([]byte, 50), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(stale, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		mk  string
		exp int64
		dl  int64
	}{
		{"mk-valid", 200, 100}, {"mk-big", 200, 300}, {"mk-stale", 200, 50},
	} {
		if _, err := db.Exec(`INSERT INTO download_partials (media_key, expected_size, downloaded_bytes, updated_at) VALUES (?,?,?,'2026-12-22T00:00:00Z')`, row.mk, row.exp, row.dl); err != nil {
			t.Fatal(err)
		}
	}
	kept, removed := CleanupStalePartials(context.Background(), db, db, dlDir)
	if kept != 1 || removed != 3 {
		t.Fatalf("CleanupStalePartials kept=%d removed=%d, want 1/3", kept, removed)
	}
	if _, err := os.Stat(valid); err != nil {
		t.Fatalf("valid partial should be kept: %v", err)
	}
	for _, p := range []string{orphan, oversized, stale} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("invalid partial %s should be removed, err=%v", filepath.Base(p), err)
		}
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM download_partials`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("download_partials rows = %d, want 1", count)
	}
}

func TestParseContentRangeRejectsInvalidEnd(t *testing.T) {
	if _, _, ok := parseContentRange("bytes 100-50/200"); ok {
		t.Fatal("bytes 100-50/200 should be rejected")
	}
	if start, total, ok := parseContentRange("bytes 0-99/200"); !ok || start != 0 || total != 200 {
		t.Fatalf("parseContentRange valid = (%d,%d,%v)", start, total, ok)
	}
}

func TestPrepareDownloadPartialResetsWhenTargetRelChanges(t *testing.T) {
	dir := t.TempDir()
	db := newResumeTestDB(t, dir)
	targetDir := filepath.Join(dir, "FromGoogle")
	staging := filepath.Join(targetDir, PartialFileName("mk-layout"))
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staging, []byte("old-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO download_partials (media_key, target_rel, expected_size, downloaded_bytes, updated_at) VALUES ('mk-layout','FromGoogle/old/name.jpg',100,9,'2026-12-22T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	d := NewDownloader(config.Env{DataDir: dir, DownloadDir: targetDir, DownloadMount: "FromGoogle"}, db, db, hub.New())
	offset, knownTotal := d.prepareDownloadPartial(context.Background(), remoteItem{mediaKey: "mk-layout"}, staging, "FromGoogle/new/name.jpg")
	if offset != 0 || knownTotal != 0 {
		t.Fatalf("layout change offset=%d total=%d, want 0/0", offset, knownTotal)
	}
	if _, err := os.Stat(staging); !os.IsNotExist(err) {
		t.Fatalf("stale staging should be removed: %v", err)
	}
}

func TestFetchRemoteResumeRejectsUnsolicited206(t *testing.T) {
	dir := t.TempDir()
	db := newResumeTestDB(t, dir)
	d := NewDownloader(config.Env{DataDir: dir, DownloadDir: dir}, db, db, hub.New())
	staging := filepath.Join(dir, PartialFileName("mk-206"))
	payload := []byte("0123456789" + strings.Repeat("x", 90))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", "bytes 0-99/200")
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(payload)
	}))
	defer srv.Close()
	_, err := d.fetchRemoteResume(context.Background(), srv.URL, staging, 200, 0, srv.Client(), nil, nil, nil)
	if err == nil {
		t.Fatal("unsolicited 206 should be rejected")
	}
}

func TestFetchRemoteResumeHandlesZeroByteStagingAndWildcard206(t *testing.T) {
	dir := t.TempDir()
	db := newResumeTestDB(t, dir)
	targetDir := filepath.Join(dir, "FromGoogle")
	workDir := filepath.Join(dir, "work")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	payload := []byte(strings.Repeat("wildcard-206-resume-", 200))
	// 1) Stale 0-byte staging file must not loop on O_EXCL EEXIST.
	d := NewDownloader(config.Env{DataDir: dir, WorkDir: workDir, DownloadDir: targetDir, DownloadMount: "FromGoogle", DownloadEnabled: true}, db, db, hub.New())
	dc := d.snapshotSettings()
	itZero := remoteItem{mediaKey: "mk-zero", filename: "zero.jpg", size: int64(len(payload)), sha1: sha1HexOf(payload)}
	stagingZero := d.stagingPathFor(itZero, dc)
	if err := os.MkdirAll(filepath.Dir(stagingZero), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stagingZero, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	srv200 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
		_, _ = w.Write(payload)
	}))
	defer srv200.Close()
	d.SetGpmcURLResolver(func(ctx context.Context, mediaKey string) (string, error) { return srv200.URL, nil })
	if err := d.downloadOne(context.Background(), itZero, dc); err != nil {
		t.Fatalf("downloadOne with 0-byte staging failed: %v", err)
	}
	// Verify no .lock file was created inside targetDir.
	_ = filepath.WalkDir(targetDir, func(p string, entry os.DirEntry, walkErr error) error {
		if walkErr == nil && !entry.IsDir() && strings.HasSuffix(entry.Name(), ".lock") {
			t.Fatalf("unexpected lock file in download target dir: %s", p)
		}
		return nil
	})

	// 2) 206 Content-Range: bytes N-M/* with Content-Length = remaining must succeed.
	split := 1000
	itStar := remoteItem{mediaKey: "mk-star", filename: "star.jpg", size: int64(len(payload)), sha1: sha1HexOf(payload)}
	stagingStar := d.stagingPathFor(itStar, dc)
	if err := os.MkdirAll(filepath.Dir(stagingStar), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stagingStar, payload[:split], 0o600); err != nil {
		t.Fatal(err)
	}
	srvStar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/*", split, len(payload)-1))
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)-split))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(payload[split:])
	}))
	defer srvStar.Close()
	written, err := d.fetchRemoteResume(context.Background(), srvStar.URL, stagingStar, int64(len(payload)), 0, srvStar.Client(), nil, nil, nil)
	if err != nil {
		t.Fatalf("wildcard 206 resume failed: %v", err)
	}
	if written != int64(len(payload)) {
		t.Fatalf("wildcard 206 written = %d, want %d", written, len(payload))
	}
	got, err := os.ReadFile(stagingStar)
	if err != nil || string(got) != string(payload) {
		t.Fatalf("wildcard 206 content mismatch: err=%v len=%d want %d", err, len(got), len(payload))
	}
}
