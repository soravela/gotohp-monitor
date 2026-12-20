package monitor

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gotohp-monitor/internal/config"
	"gotohp-monitor/internal/db"
	"gotohp-monitor/internal/hub"
	"gotohp-monitor/internal/store"
)

func TestWatchPolicyAndSleepWindow(t *testing.T) {
	dir := t.TempDir()
	pool, err := db.Init(filepath.Join(dir, "mon.db"), filepath.Join(dir, "backups"))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	env := config.Env{DataDir: dir, LibraryRoot: filepath.Join(dir, "lib")}
	st := store.New(env, pool.Writer, pool.Reader, make([]byte, 32))
	m := New(env, pool.Writer, pool.Reader, hub.New())
	ctx := context.Background()

	// Default: enabled every 30s.
	en, dur := m.watchPolicyAt(ctx, time.Now())
	if !en || dur != 30*time.Second {
		t.Fatalf("default policy = (%v, %v), want (true, 30s)", en, dur)
	}

	// Manual-only mode: syno_watch_interval_sec = 0 & syno_watch = false.
	_ = st.Set(ctx, "syno_watch", false)
	_ = st.Set(ctx, "syno_watch_interval_sec", 0)
	en, dur = m.watchPolicyAt(ctx, time.Now())
	if en || dur != 0 {
		t.Fatalf("manual-only policy = (%v, %v), want (false, 0)", en, dur)
	}

	// Custom HDD-friendly 30 minute interval.
	_ = st.Set(ctx, "syno_watch", true)
	_ = st.Set(ctx, "syno_watch_interval_sec", 1800)
	en, dur = m.watchPolicyAt(ctx, time.Now())
	if !en || dur != 1800*time.Second {
		t.Fatalf("1800s policy = (%v, %v), want (true, 1800s)", en, dur)
	}

	// auto_upload with manual watch skips DSM polling outside upload_window so disks sleep.
	_ = st.Set(ctx, "syno_watch", false)
	_ = st.Set(ctx, "syno_watch_interval_sec", 0)
	_ = st.Set(ctx, "auto_upload", true)
	_ = st.Set(ctx, "upload_window", "01:00-06:00")

	outside := time.Date(2026, 12, 16, 14, 0, 0, 0, time.Local)
	en, dur = m.watchPolicyAt(ctx, outside)
	if en || dur != 60*time.Second {
		t.Fatalf("outside window policy = (%v, %v), want (false, 60s)", en, dur)
	}

	inside := time.Date(2026, 12, 16, 3, 0, 0, 0, time.Local)
	en, dur = m.watchPolicyAt(ctx, inside)
	if !en || dur != 60*time.Second {
		t.Fatalf("inside window policy = (%v, %v), want (true, 60s)", en, dur)
	}

	// NotifyConfigChanged must remain non-blocking even if called repeatedly.
	m.NotifyConfigChanged()
	m.NotifyConfigChanged()
}

func TestTriggerAndWaitUnblocksOnCancelAndFailure(t *testing.T) {
	dir := t.TempDir()
	pool, err := db.Init(filepath.Join(dir, "mon.db"), filepath.Join(dir, "backups"))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	// Empty / unreadable LibraryRoot doesn't fail ScanWithProgress (returns empty),
	// so point LibraryRoot at a regular file? Actually simulate Cancel() while pending is drained:
	m := New(config.Env{DataDir: dir, LibraryRoot: filepath.Join(dir, "missing-root")}, pool.Writer, pool.Reader, hub.New())

	// Lock loop active without running so Cancel clears pending before loop top branch exits.
	m.mu.Lock()
	ch := make(chan error, 1)
	m.pending = append(m.pending, Trigger{Kind: "manual", Reason: "test"})
	m.waiters = append(m.waiters, ch)
	m.active = true
	m.mu.Unlock()

	m.Cancel()
	go m.loop()

	select {
	case werr := <-ch:
		if werr == nil {
			t.Fatal("expected error when monitor pending queue is canceled before run")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("TriggerAndWait hung after Cancel()")
	}
	if !m.LastCompletedAt().IsZero() {
		t.Fatalf("LastCompletedAt must stay zero when run did not complete successfully")
	}
}

func TestLocalWatchFingerprintAndIntervalClamp(t *testing.T) {
	dir := t.TempDir()
	eaDir := filepath.Join(dir, "album", "@eaDir")
	if err := os.MkdirAll(eaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	photo := filepath.Join(dir, "album", "IMG_0001.JPG")
	if err := os.WriteFile(photo, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Hidden/system entries inside @eaDir must not affect fingerprint.
	if err := os.WriteFile(filepath.Join(eaDir, "thumb.jpg"), []byte("ignored"), 0o644); err != nil {
		t.Fatal(err)
	}
	fp1, err := localWatchFingerprint(context.Background(), dir)
	if err != nil || fp1 == "" {
		t.Fatalf("fp1 = (%q, %v)", fp1, err)
	}
	// Adding another hidden @eaDir file keeps fp identical.
	if err := os.WriteFile(filepath.Join(eaDir, "thumb2.jpg"), []byte("ignored2"), 0o644); err != nil {
		t.Fatal(err)
	}
	fp2, err := localWatchFingerprint(context.Background(), dir)
	if err != nil || fp2 != fp1 {
		t.Fatalf("@eaDir write changed fingerprint: %q vs %q (err=%v)", fp2, fp1, err)
	}
	// Adding a real photo updates fingerprint.
	if err := os.WriteFile(filepath.Join(dir, "album", "IMG_0002.JPG"), []byte("world!!"), 0o644); err != nil {
		t.Fatal(err)
	}
	fp3, err := localWatchFingerprint(context.Background(), dir)
	if err != nil || fp3 == fp1 {
		t.Fatalf("real photo write did not change fingerprint: %q vs %q (err=%v)", fp3, fp1, err)
	}
	// Local fallback clamps 30s intervals up to 5m to protect disks.
	if mode, d := watchModeWait(nil, 30*time.Second); mode != "local" || d != 5*time.Minute {
		t.Fatalf("watchModeWait(nil, 30s) = (%q, %v), want (local, 5m)", mode, d)
	}
}
