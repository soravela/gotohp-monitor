package transfer

import (
	"context"
	"database/sql"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"gotohp-monitor/internal/config"
	"gotohp-monitor/internal/hub"
	"gotohp-monitor/internal/pipeline"
)

func newTestUploader(t *testing.T) (*Uploader, *sql.DB) {
	t.Helper()
	dir := t.TempDir()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "db.sqlite")+"?mode=rwc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	env := config.Env{
		DataDir: dir, WorkDir: filepath.Join(dir, "work"),
		LibraryRoot:   filepath.Join(dir, "library"),
		GotohpCommand: []string{"gotohp-cli"},
	}
	return NewUploader(env, db, db, hub.New(), make([]byte, 32)), db
}

func TestUploaderRunsWithoutRequestContext(t *testing.T) {
	u, _ := newTestUploader(t)
	units := []pipeline.Unit{
		{Kind: "photo", Rels: []string{"Photos/a.jpg"}, AssetIDs: []int64{1}, PendingIDs: []int64{1}, Size: 10},
		{Kind: "photo", Rels: []string{"Photos/b.jpg"}, AssetIDs: []int64{2}, PendingIDs: []int64{2}, Size: 20},
	}
	// The context is cancelled immediately (as an HTTP request context would be).
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := u.Start(ctx, StartOptions{Mode: "simulate", Units: units}); err != nil {
		t.Fatal(err)
	}
	// The run must still complete all units.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if p := u.hub.Live(); p.Kind == "upload" && !p.Running && p.Done == 2 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("upload did not complete: %+v", u.hub.Live())
}

func TestUploaderAlbumLockIsActiveWhileRunning(t *testing.T) {
	u, _ := newTestUploader(t)
	units := make([]pipeline.Unit, 0, 200)
	for i := 0; i < 200; i++ {
		units = append(units, pipeline.Unit{
			Kind: "photo", Rels: []string{"Photos/x.jpg"},
			AssetIDs: []int64{int64(i + 1)}, PendingIDs: []int64{int64(i + 1)}, Size: 10,
		})
	}
	if err := u.Start(context.Background(), StartOptions{Mode: "simulate", Units: units}); err != nil {
		t.Fatal(err)
	}
	// While running, IsActive must be true so the API rejects album changes.
	active := u.IsActive()
	_ = u.Stop()
	<-time.After(100 * time.Millisecond)
	if !active {
		t.Fatal("uploader should report active while running")
	}
	if u.IsActive() {
		t.Fatal("uploader should not be active after stop")
	}
}

func TestUploaderRejectsSecondStart(t *testing.T) {
	u, _ := newTestUploader(t)
	units := []pipeline.Unit{{Kind: "photo", Rels: []string{"Photos/a.jpg"}, AssetIDs: []int64{1}, PendingIDs: []int64{1}}}
	if err := u.Start(context.Background(), StartOptions{Mode: "simulate", Units: units}); err != nil {
		t.Fatal(err)
	}
	if err := u.Start(context.Background(), StartOptions{Mode: "simulate", Units: units}); err == nil {
		t.Fatal("second start must be rejected")
	}
	_ = u.Stop()
}

func TestUploadBatchSize(t *testing.T) {
	cases := []struct {
		threads int
		want    int
	}{
		{threads: 1, want: 50},
		{threads: 4, want: 64},
		{threads: 6, want: 96},
		{threads: 16, want: 150},
		{threads: 32, want: 150},
	}
	for _, tc := range cases {
		if got := uploadBatchSize(tc.threads); got != tc.want {
			t.Fatalf("uploadBatchSize(%d) = %d, want %d", tc.threads, got, tc.want)
		}
	}
}

func TestRetryUploadThreadsAndBackoff(t *testing.T) {
	if got := retryUploadThreads(16, 0, false); got != 16 {
		t.Fatalf("attempt 0 threads = %d, want 16", got)
	}
	if got := retryUploadThreads(16, 1, true); got != 3 {
		t.Fatalf("attempt 1 conflict threads = %d, want 3", got)
	}
	if got := retryUploadThreads(16, 1, false); got != 8 {
		t.Fatalf("attempt 1 non-conflict threads = %d, want 8", got)
	}
	if got := retryUploadThreads(16, 2, true); got != 2 {
		t.Fatalf("attempt 2 threads = %d, want 2", got)
	}
	if got := retryUploadThreads(16, 3, true); got != 1 {
		t.Fatalf("attempt 3 threads = %d, want 1", got)
	}
	if got := retryUploadThreads(2, 1, true); got != 2 {
		t.Fatalf("retry threads must never exceed baseThreads: got %d, want 2", got)
	}
	if got := retryUploadBackoff(1, true); got != 3*time.Second {
		t.Fatalf("conflict backoff(1) = %v, want 3s", got)
	}
	if got := retryUploadBackoff(2, true); got != 6*time.Second {
		t.Fatalf("conflict backoff(2) = %v, want 6s", got)
	}
	if got := retryUploadBackoff(3, true); got != 10*time.Second {
		t.Fatalf("conflict backoff(3) = %v, want 10s", got)
	}
}

func TestProgressSlotWorkerIDAndNoProgressLabel(t *testing.T) {
	u, _ := newTestUploader(t)
	u.mu.Lock()
	u.threads = 3
	u.slots = make([]inflightSlot, 3)
	u.mu.Unlock()

	// Worker 1 starts file A in non-byte stage (e.g., checking): progress must be omitted in serialized output.
	u.setProgressSlotWithWorker(1, "unit:1", "/p/a.png", "a.png", "查重中", 0, false, 0)
	u.mu.Lock()
	inf := serializeSlots(u.slots, true)
	u.mu.Unlock()
	if inf[1]["name"] != "a.png" || inf[1]["status"] != "查重中" {
		t.Fatalf("slot 1 = %#v, want a.png 查重中", inf[1])
	}
	if _, hasProg := inf[1]["progress"]; hasProg {
		t.Fatalf("non-byte stage must omit progress so UI renders status label, got %#v", inf[1])
	}

	// Worker 1 moves on to file B: must cleanly overwrite slot 1 without leaving a.png behind.
	u.setProgressSlotWithWorker(1, "unit:2", "/p/b.png", "b.png", "上传中", 42, true, 420)
	u.mu.Lock()
	inf2 := serializeSlots(u.slots, true)
	u.mu.Unlock()
	if inf2[1]["name"] != "b.png" || inf2[1]["progress"] != float64(42) {
		t.Fatalf("slot 1 after worker reuse = %#v, want b.png 42%%", inf2[1])
	}
	if inf2[0]["empty"] != true || inf2[2]["empty"] != true {
		t.Fatalf("unrelated slots must stay empty, got %#v", inf2)
	}
}

func TestUploaderPausedZeroesSpeedAndETA(t *testing.T) {
	u, _ := newTestUploader(t)
	m := newSpeedMeter(10 * time.Second)
	m.Add(512 * 1024)
	if m.Rate() <= 0 {
		t.Fatalf("expected positive speedMeter rate after Add, got %v", m.Rate())
	}

	u.mu.Lock()
	u.state = Running
	u.mode = "real"
	u.runID = 1
	u.total = 10
	u.processed = 2
	u.bytesDone = 1024 * 1024
	u.bytesTotal = 10 * 1024 * 1024
	u.startedAt = time.Now().Add(-10 * time.Second)
	u.speedWin = m
	u.slots = make([]inflightSlot, 2)
	u.mu.Unlock()

	stRun := u.StatusPayload(context.Background())
	if spd, _ := stRun["speed_bps"].(float64); spd <= 0 {
		t.Fatalf("running speed_bps = %v, want > 0", stRun["speed_bps"])
	}

	if err := u.Pause(); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	stPaused := u.StatusPayload(context.Background())
	if spd, _ := stPaused["speed_bps"].(float64); spd != 0 {
		t.Fatalf("paused speed_bps = %v, want 0", spd)
	}
	if _, hasETA := stPaused["eta_seconds"]; hasETA {
		t.Fatalf("paused payload must omit eta_seconds, got %v", stPaused["eta_seconds"])
	}
	if m.Rate() != 0 {
		t.Fatalf("speedMeter must reset on Pause, got %v", m.Rate())
	}
}

func TestAdaptiveUploadThreadsAndBatchThreads(t *testing.T) {
	if got := adaptiveUploadThreads(16, 16, true); got != 8 {
		t.Fatalf("adaptive(16->conflict) = %d, want 8", got)
	}
	if got := adaptiveUploadThreads(8, 16, true); got != 4 {
		t.Fatalf("adaptive(8->conflict) = %d, want 4", got)
	}
	if got := adaptiveUploadThreads(1, 16, true); got != 1 {
		t.Fatalf("adaptive(1->conflict) = %d, want 1", got)
	}
	if got := adaptiveUploadThreads(8, 16, false); got != 9 {
		t.Fatalf("adaptive(8->clean) = %d, want 9", got)
	}
	if got := adaptiveUploadThreads(16, 16, false); got != 16 {
		t.Fatalf("adaptive(16->clean) = %d, want 16", got)
	}
	if got := batchUploadThreads(16, 16, 0, false, true); got != 2 {
		t.Fatalf("live fresh threads = %d, want 2", got)
	}
	if got := batchUploadThreads(16, 16, 1, true, true); got != 1 {
		t.Fatalf("live conflict retry threads = %d, want 1", got)
	}
	if got := batchUploadThreads(16, 16, 1, true, false); got != 3 {
		t.Fatalf("non-live conflict retry threads = %d, want 3", got)
	}
	if got := batchUploadThreads(16, 8, 0, false, false); got != 8 {
		t.Fatalf("adaptive non-live threads = %d, want 8", got)
	}
	if got := batchUploadThreads(16, 8, 3, true, true); got != 1 {
		t.Fatalf("live deep retry threads = %d, want 1", got)
	}
}

func TestRetryUploadWaitJitterBounds(t *testing.T) {
	if d := retryUploadWait(0, true); d != 0 {
		t.Fatalf("attempt 0 wait = %v, want 0", d)
	}
	for i := 0; i < 50; i++ {
		d := retryUploadWait(1, true)
		if d < 2400*time.Millisecond || d > 3600*time.Millisecond {
			t.Fatalf("conflict attempt 1 wait %v outside [2.4s, 3.6s]", d)
		}
	}
	for i := 0; i < 50; i++ {
		d := retryUploadWait(3, true)
		if d < 8*time.Second || d > 12*time.Second {
			t.Fatalf("conflict attempt 3 wait %v outside [8s, 12s]", d)
		}
	}
}

func TestVerifyConflictUnitsResolvesCloudDone(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "conflict.db")+"?mode=rwc")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, stmt := range []string{
		`CREATE TABLE assets (id INTEGER PRIMARY KEY, size INTEGER DEFAULT 0, sha1 TEXT DEFAULT '', status TEXT, reason TEXT, media_key TEXT, last_error TEXT, attempts INTEGER DEFAULT 0, uploaded_at TEXT, updated_at TEXT)`,
		`CREATE TABLE remote_assets (media_key TEXT PRIMARY KEY, sha1 TEXT DEFAULT '')`,
		`CREATE TABLE run_items (run_id INTEGER, paths TEXT, status TEXT, attempts INTEGER DEFAULT 0, media_key TEXT, error TEXT, error_class TEXT, updated_at TEXT)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO assets (id, size, sha1, status, attempts) VALUES (1, 100, 'sha1-a', 'pending', 1), (2, 100, 'sha1-b', 'pending', 1), (3, 100, 'sha1-loose', 'remote_duplicate', 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO remote_assets (media_key, sha1) VALUES ('mk-1', 'sha1-a')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO run_items (run_id, paths, status) VALUES (7, '["a.jpg"]', 'failed')`); err != nil {
		t.Fatal(err)
	}
	// Simulate remote reconcile marking asset 1 as already in Google.
	if _, err := db.Exec(`UPDATE assets SET status='remote_duplicate', media_key='mk-1' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	env := config.Env{DataDir: dir, WorkDir: filepath.Join(dir, "work")}
	u := NewUploader(env, db, db, hub.New(), make([]byte, 32))
	u.mu.Lock()
	u.startedAt = time.Now().Add(-2 * time.Second)
	u.total = 3
	u.bytesTotal = 300
	u.mu.Unlock()

	units := []pipeline.Unit{
		{Kind: "photo", Rels: []string{"a.jpg"}, AssetIDs: []int64{1}, PendingIDs: []int64{1}, Size: 100},
		{Kind: "photo", Rels: []string{"b.jpg"}, AssetIDs: []int64{2}, PendingIDs: []int64{2}, Size: 100},
		// Loose remote_duplicate without an exact row in remote_assets must NOT resolve.
		{Kind: "photo", Rels: []string{"c.jpg"}, AssetIDs: []int64{3}, PendingIDs: []int64{3}, Size: 100},
	}
	resolved := u.verifyConflictUnits(context.Background(), 7, units, time.Now().UTC().Format(time.RFC3339), map[int64]bool{1: false})
	if !resolved[1] {
		t.Fatalf("expected asset 1 resolved, got %v", resolved)
	}
	if resolved[2] {
		t.Fatalf("asset 2 is still pending and must not resolve, got %v", resolved)
	}
	if resolved[3] {
		t.Fatalf("asset 3 lacks exact match in remote_assets and must not resolve, got %v", resolved)
	}
	var status, mk string
	if err := db.QueryRow(`SELECT status, COALESCE(media_key,'') FROM assets WHERE id=1`).Scan(&status, &mk); err != nil {
		t.Fatal(err)
	}
	if status != "uploaded" || mk != "mk-1" {
		t.Fatalf("asset 1 after verify = (%q,%q), want (uploaded,mk-1)", status, mk)
	}
	var riStatus string
	if err := db.QueryRow(`SELECT status FROM run_items WHERE run_id=7 AND paths='["a.jpg"]'`).Scan(&riStatus); err != nil {
		t.Fatal(err)
	}
	if riStatus != "uploaded" {
		t.Fatalf("run_items status = %q, want uploaded", riStatus)
	}
	if u.processed != 1 || u.succeeded != 1 || u.bytesDone != 100 {
		t.Fatalf("counters processed=%d succeeded=%d bytesDone=%d, want 1/1/100", u.processed, u.succeeded, u.bytesDone)
	}
}

func TestBuildUploadBatchesIsolatesLivePhotos(t *testing.T) {
	chunk := []pipeline.Unit{}
	for i := 0; i < 20; i++ {
		chunk = append(chunk, pipeline.Unit{Kind: "live", Rels: []string{"l.heic", "l.mov"}, AssetIDs: []int64{int64(i*2 + 1), int64(i*2 + 2)}})
	}
	for i := 0; i < 5; i++ {
		chunk = append(chunk, pipeline.Unit{Kind: "photo", Rels: []string{"p.jpg"}, AssetIDs: []int64{1000 + int64(i)}})
	}
	for _, mode := range []string{"root", "all", "albums"} {
		batches := buildUploadBatches(chunk, mode, "Other")
		liveBatches, normalUnits := 0, 0
		for _, b := range batches {
			if b.album != "Other" {
				t.Fatalf("mode=%s batch album = %q, want Other", mode, b.album)
			}
			if b.live {
				liveBatches++
				if len(b.units) > 16 {
					t.Fatalf("mode=%s live batch size = %d, want <= 16", mode, len(b.units))
				}
				for _, unit := range b.units {
					if unit.Kind != "live" {
						t.Fatalf("mode=%s non-live unit %q leaked into live batch", mode, unit.Kind)
					}
				}
			} else {
				normalUnits += len(b.units)
				for _, unit := range b.units {
					if unit.Kind == "live" {
						t.Fatalf("mode=%s live unit leaked into normal batch", mode)
					}
				}
			}
		}
		if liveBatches != 2 || normalUnits != 5 {
			t.Fatalf("mode=%s batches liveBatches=%d normalUnits=%d, want 2/5", mode, liveBatches, normalUnits)
		}
	}
}

func TestVerifyConflictUnitsOnlyCreditsPendingMembers(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "conflict-live.db")+"?mode=rwc")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, stmt := range []string{
		`CREATE TABLE assets (id INTEGER PRIMARY KEY, size INTEGER, sha1 TEXT DEFAULT '', status TEXT, media_key TEXT)`,
		`CREATE TABLE remote_assets (media_key TEXT PRIMARY KEY, sha1 TEXT DEFAULT '')`,
		`CREATE TABLE run_items (run_id INTEGER, paths TEXT, status TEXT, attempts INTEGER DEFAULT 0, media_key TEXT, error TEXT, error_class TEXT, updated_at TEXT)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	_, _ = db.Exec(`INSERT INTO assets VALUES (1,100,'s1','uploaded','still-key'),(2,200,'s2','remote_duplicate','video-key')`)
	_, _ = db.Exec(`INSERT INTO remote_assets VALUES ('video-key','s2')`)
	_, _ = db.Exec(`INSERT INTO run_items (run_id, paths, status) VALUES (9,'["a.HEIC","a.MOV"]','failed')`)
	u := NewUploader(config.Env{DataDir: dir, WorkDir: filepath.Join(dir, "work")}, db, db, hub.New(), make([]byte, 32))
	u.mu.Lock()
	u.startedAt = time.Now().Add(-2 * time.Second)
	u.mu.Unlock()
	unit := pipeline.Unit{Kind: "live", Rels: []string{"a.HEIC", "a.MOV"}, AssetIDs: []int64{1, 2}, PendingIDs: []int64{2}, Size: 200}
	resolved := u.verifyConflictUnits(context.Background(), 9, []pipeline.Unit{unit}, time.Now().UTC().Format(time.RFC3339), map[int64]bool{})
	if !resolved[2] {
		t.Fatalf("expected pending video id 2 resolved, got %v", resolved)
	}
	if u.processed != 1 || u.succeeded != 1 || u.bytesDone != 200 {
		t.Fatalf("counters processed=%d succeeded=%d bytes=%d, want 1/1/200", u.processed, u.succeeded, u.bytesDone)
	}
}

func TestSpeedMeterDoesNotResetDuringSustainedTransfer(t *testing.T) {
	m := newSpeedMeter(1 * time.Second)
	m.Add(1000)
	// Simulate sustained traffic spanning past the window without idle gap.
	m.mu.Lock()
	m.firstAt = time.Now().Add(-1500 * time.Millisecond)
	m.lastAt = time.Now().Add(-100 * time.Millisecond)
	m.mu.Unlock()
	m.Add(1000)
	if rate := m.Rate(); rate < 1500 {
		t.Fatalf("sustained speedMeter wiped buckets: rate=%v, want >= 1500", rate)
	}
	// After an idle gap >= window, buckets reset cleanly on next Add.
	m.mu.Lock()
	m.lastAt = time.Now().Add(-2 * time.Second)
	m.mu.Unlock()
	m.Add(500)
	if rate := m.Rate(); rate > 600 || rate <= 0 {
		t.Fatalf("idle reset speedMeter rate=%v, want ~500", rate)
	}
}

func TestEffectiveElapsedNoDoubleCountAndWindowReset(t *testing.T) {
	now := time.Now()
	started := now.Add(-60 * time.Second)
	pausedAt := now.Add(-30 * time.Second)
	windowPausedAt := now.Add(-20 * time.Second)
	// Both manual pause (-30s) and window pause (-20s) active: active span is 30s -> elapsed = 30s.
	got := effectiveElapsed(started, pausedAt, windowPausedAt, 0, true)
	if got < 29*time.Second || got > 31*time.Second {
		t.Fatalf("overlapping pause elapsed = %v, want ~30s", got)
	}
	// Window pause started earlier (-40s) than manual pause (-20s): elapsed = 20s.
	got2 := effectiveElapsed(started, now.Add(-20*time.Second), now.Add(-40*time.Second), 0, true)
	if got2 < 19*time.Second || got2 > 21*time.Second {
		t.Fatalf("window-first overlap elapsed = %v, want ~20s", got2)
	}
	// Verify Resume does not double count when pausedByWindow is true.
	u, _ := newTestUploader(t)
	u.mu.Lock()
	u.state = Paused
	u.pausedByWindow = true
	u.windowPausedAt = now.Add(-20 * time.Second)
	u.pausedAt = now.Add(-30 * time.Second)
	u.pausedTotal = 0
	u.mu.Unlock()
	if err := u.Resume(); err != nil {
		t.Fatal(err)
	}
	u.mu.Lock()
	pt := u.pausedTotal
	u.mu.Unlock()
	if pt < 9*time.Second || pt > 11*time.Second {
		t.Fatalf("Resume pausedTotal with overlap = %v, want ~10s", pt)
	}
}

func TestDiagnoseRejectedUnitAndMarkSkippedReason(t *testing.T) {
	dir := t.TempDir()
	// 1) Empty file
	emptyPath := filepath.Join(dir, "empty.png")
	if err := os.WriteFile(emptyPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := diagnoseRejectedUnit(dir, []string{"empty.png"}); !strings.Contains(got, "空文件") {
		t.Fatalf("empty file diagnosis = %q", got)
	}
	// 2) Corrupted PNG
	badPath := filepath.Join(dir, "bad.png")
	if err := os.WriteFile(badPath, []byte("\x89PNG\r\n\x1a\ncorrupted"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := diagnoseRejectedUnit(dir, []string{"bad.png"}); !strings.Contains(got, "疑似文件损坏") {
		t.Fatalf("corrupt PNG diagnosis = %q", got)
	}
	// 3) Valid PNG -> generic Google rejection message
	goodPath := filepath.Join(dir, "good.png")
	f, err := os.Create(goodPath)
	if err != nil {
		t.Fatal(err)
	}
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{255, 0, 0, 255})
	if err := png.Encode(f, img); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()
	if got := diagnoseRejectedUnit(dir, []string{"good.png"}); !strings.Contains(got, "Google 拒收（文件可能已损坏或格式不支持）") {
		t.Fatalf("valid PNG rejection diagnosis = %q", got)
	}

	// 4) markUnit skipped persists reason='rejected'
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "skip.db")+"?mode=rwc")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, _ = db.Exec(`CREATE TABLE assets (id INTEGER PRIMARY KEY, status TEXT, reason TEXT, media_key TEXT, last_error TEXT, attempts INTEGER DEFAULT 0, uploaded_at TEXT, updated_at TEXT)`)
	_, _ = db.Exec(`CREATE TABLE run_items (run_id INTEGER, paths TEXT, status TEXT, attempts INTEGER DEFAULT 0, media_key TEXT, error TEXT, error_class TEXT, updated_at TEXT)`)
	_, _ = db.Exec(`INSERT INTO assets (id, status, reason) VALUES (1, 'pending', 'new')`)
	_, _ = db.Exec(`INSERT INTO run_items (run_id, paths, status) VALUES (3, '["bad.png"]', 'queued')`)
	u := NewUploader(config.Env{LibraryRoot: dir}, db, db, hub.New(), make([]byte, 32))
	u.markUnit(3, pipeline.Unit{Rels: []string{"bad.png"}, AssetIDs: []int64{1}, PendingIDs: []int64{1}}, "skipped", "", "疑似文件损坏（Google 拒收），已自动跳过", "rejected")
	var st, reason, lastErr string
	if err := db.QueryRow(`SELECT status, reason, last_error FROM assets WHERE id=1`).Scan(&st, &reason, &lastErr); err != nil {
		t.Fatal(err)
	}
	if st != "skipped" || reason != "rejected" || !strings.Contains(lastErr, "疑似文件损坏") {
		t.Fatalf("skipped asset = (%q, %q, %q), want (skipped, rejected, 疑似文件损坏...)", st, reason, lastErr)
	}
}
