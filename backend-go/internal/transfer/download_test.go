package transfer

import (
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/hex"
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
	u.setProgressSlot("unit:101", "/p/LP.HEIC", "LP.HEIC", "uploading", 50, 500)
	u.setProgressSlot("unit:101", "/p/LP.MOV", "LP.MOV", "uploading", 90, 900)
	u.setProgressSlot("unit:102", "/p/B.JPG", "B.JPG", "uploading", 40, 400)
	u.setProgressSlot("unit:103", "/p/C.JPG", "C.JPG", "uploading", 60, 600)
	// Overflow arrival (4th distinct unit while 3 slots are active) must reuse closest-to-100 slot (unit:101 @ 90%), never 4th slot!
	u.setProgressSlot("unit:104", "/p/D.JPG", "D.JPG", "uploading", 5, 10)
	u.mu.Lock()
	slotLen := len(u.slots)
	inf3 := serializeSlots(u.slots, true)
	u.mu.Unlock()
	if slotLen != 3 || len(inf3) != 3 {
		t.Fatalf("slot cap violated: len(u.slots)=%d len(inf3)=%d, want 3", slotLen, len(inf3))
	}
	if inf3[0]["name"] != "D.JPG" {
		t.Fatalf("expected overflow unit:104 to reuse slot 0 (was 90%%), got slot 0 = %#v", inf3[0])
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
