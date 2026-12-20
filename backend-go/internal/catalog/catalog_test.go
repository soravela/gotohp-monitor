package catalog

import (
	"context"
	"crypto/sha1"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"gotohp-monitor/internal/config"

	_ "modernc.org/sqlite"
)

func TestHashAssetsAndBatchUpsert(t *testing.T) {
	dir := t.TempDir()
	lib := filepath.Join(dir, "library", "photos")
	if err := os.MkdirAll(lib, 0o755); err != nil {
		t.Fatal(err)
	}
	payload := []byte("hello gotohp v2")
	want := fmt.Sprintf("%x", sha1.Sum(payload))
	name := "test.jpg"
	if err := os.WriteFile(filepath.Join(lib, name), payload, 0o600); err != nil {
		t.Fatal(err)
	}
	a := Asset{Rel: "photos/" + name, Dir: "photos", Name: name, Ext: ".jpg", Kind: "photo", Size: int64(len(payload)), Source: "synology"}
	assetMap := map[string]Asset{a.Rel: a}
	dbPath := filepath.Join(dir, "test.db")
	writer, err := sql.Open("sqlite", "file:"+dbPath+"?mode=rwc&_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if _, err := writer.Exec(`CREATE TABLE assets (rel TEXT PRIMARY KEY, dir TEXT, name TEXT, ext TEXT, kind TEXT, size INTEGER, mtime_ns INTEGER, sha1 TEXT, hash TEXT, status TEXT, reason TEXT, source TEXT, first_seen_at TEXT, updated_at TEXT)`); err != nil {
		t.Fatal(err)
	}
	results2 := HashAssets(context.Background(), filepath.Join(dir, "library"), []Asset{a}, 1)
	n, err := BatchUpsert(writer, results2, 10, assetMap, nil)
	if err != nil || n != 1 {
		t.Fatalf("batch upsert n=%d err=%v", n, err)
	}
	var stored string
	if err := writer.QueryRow("SELECT sha1 FROM assets WHERE rel = ?", a.Rel).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != want {
		t.Fatalf("sha1 = %s, want %s", stored, want)
	}
}

func TestScanSkipsSynoSystemDirsAndPairsAndDedupes(t *testing.T) {
	dir := t.TempDir()
	lib := filepath.Join(dir, "library")
	mount := filepath.Join(lib, "Photos")
	eaDir := filepath.Join(mount, "@eaDir", "IMG_0001.HEIC")
	recycle := filepath.Join(mount, "#recycle")
	if err := os.MkdirAll(eaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(recycle, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(eaDir, "SYNOPHOTO_THUMB_M.jpg"), []byte("thumb"), 0o600)
	_ = os.WriteFile(filepath.Join(recycle, "deleted.jpg"), []byte("del"), 0o600)
	_ = os.WriteFile(filepath.Join(mount, "IMG_0001.HEIC"), []byte("still-data"), 0o600)
	_ = os.WriteFile(filepath.Join(mount, "IMG_0001.MOV"), []byte("video-data"), 0o600)
	_ = os.WriteFile(filepath.Join(mount, "IMG_0001_copy.HEIC"), []byte("still-data"), 0o600)

	scanned, err := Scan(context.Background(), lib, "FromGoogle", true)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(scanned) != 3 {
		t.Fatalf("scanned = %d (%+v), want 3 (must skip @eaDir and #recycle)", len(scanned), scanned)
	}

	dbPath := filepath.Join(dir, "test.db")
	db, err := sql.Open("sqlite", "file:"+dbPath+"?mode=rwc&_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`CREATE TABLE assets (
		id INTEGER PRIMARY KEY, rel TEXT NOT NULL UNIQUE, dir TEXT NOT NULL, name TEXT NOT NULL,
		ext TEXT NOT NULL, kind TEXT NOT NULL, size INTEGER NOT NULL, mtime_ns INTEGER NOT NULL,
		hash TEXT, sha1 TEXT, status TEXT NOT NULL DEFAULT 'pending', reason TEXT NOT NULL DEFAULT 'new',
		live_role TEXT, live_pair_id INTEGER, dup_of INTEGER, source TEXT NOT NULL DEFAULT 'synology',
		first_seen_at TEXT NOT NULL, updated_at TEXT NOT NULL, deleted_at TEXT
	)`)
	if err != nil {
		t.Fatal(err)
	}

	needHash, deleted, err := SyncScannedRows(context.Background(), db, db, scanned, "FromGoogle")
	if err != nil || deleted != 0 || len(needHash) != 3 {
		t.Fatalf("SyncScannedRows = (%d, %d, %v), want (3, 0, nil)", len(needHash), deleted, err)
	}
	assetMap := map[string]Asset{}
	for _, a := range scanned {
		assetMap[a.Rel] = a
	}
	results := HashAssets(context.Background(), lib, needHash, 1)
	if _, err := BatchUpsert(db, results, 10, assetMap, nil); err != nil {
		t.Fatalf("BatchUpsert: %v", err)
	}
	pairs, err := PairLivePhotos(context.Background(), db)
	if err != nil || pairs != 1 {
		t.Fatalf("PairLivePhotos = (%d, %v), want (1, nil)", pairs, err)
	}
	dups, err := DedupeLocal(context.Background(), db)
	if err != nil || dups != 1 {
		t.Fatalf("DedupeLocal = (%d, %v), want (1, nil)", dups, err)
	}
	var dupStatus string
	if err := db.QueryRow("SELECT status FROM assets WHERE name='IMG_0001_copy.HEIC'").Scan(&dupStatus); err != nil {
		t.Fatal(err)
	}
	if dupStatus != "duplicate" {
		t.Fatalf("copy status = %q, want duplicate", dupStatus)
	}

	// Python-migrated row with second-granular mtime_ns (*000000000) and matching size + SHA1
	// must NOT be marked modified or scheduled for re-hash when sub-second disk mtime differs by <1s.
	_, err = db.Exec(`UPDATE assets SET status='remote_duplicate', reason='done', mtime_ns=(mtime_ns/1000000000)*1000000000 WHERE name='IMG_0001.HEIC'`)
	if err != nil {
		t.Fatal(err)
	}
	needHash2, _, err := SyncScannedRows(context.Background(), db, db, scanned, "FromGoogle")
	if err != nil {
		t.Fatal(err)
	}
	if len(needHash2) != 0 {
		t.Fatalf("migrated rows triggered re-hash unexpectedly: %+v", needHash2)
	}
	var keptStatus string
	_ = db.QueryRow("SELECT status FROM assets WHERE name='IMG_0001.HEIC'").Scan(&keptStatus)
	if keptStatus != "remote_duplicate" {
		t.Fatalf("status overwritten on mtime migration: got %q, want remote_duplicate", keptStatus)
	}
}

func TestScanWithProgressReturnsCanceled(t *testing.T) {
	dir := t.TempDir()
	lib := filepath.Join(dir, "photos")
	if err := os.MkdirAll(lib, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lib, "IMG_0001.JPG"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	assets, err := ScanWithProgress(ctx, dir, "", true, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ScanWithProgress(canceled) err = %v, want context.Canceled (assets=%d)", err, len(assets))
	}
}

func TestHashAssetsStopsOnCancel(t *testing.T) {
	dir := t.TempDir()
	lib := filepath.Join(dir, "photos")
	if err := os.MkdirAll(lib, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lib, "IMG_0001.JPG"), []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ch := HashAssets(ctx, dir, []Asset{{Rel: "photos/IMG_0001.JPG"}}, 2)
	var count int
	for range ch {
		count++
	}
	if count != 0 {
		t.Fatalf("HashAssets(canceled) emitted %d results, want 0", count)
	}
}

// TestConfigureAppliesIgnoreDirsAndExts pins the two env knobs: IGNORE_DIRS
// extends the built-in Synology list, and the MEDIA_*_EXTS sets replace the
// defaults. It restores the defaults afterwards so other tests are unaffected.
func TestConfigureAppliesIgnoreDirsAndExts(t *testing.T) {
	// Configure mutates package-level sets that other tests read while
	// scanning, so this test must not overlap them.
	t.Cleanup(func() { Configure(config.Env{}) })

	Configure(config.Env{
		IgnoreDirs: []string{"MyPrivateAlbum", "@eaDir"},
		MediaExts: config.MediaExtSets{
			Photo: []string{"jpg", "JXL"},
			RAW:   []string{"dng"},
			Video: []string{"mp4"},
		},
	})
	if !skipDir("MyPrivateAlbum") {
		t.Fatal("custom ignored directory not skipped")
	}
	if !skipDir("@eaDir") {
		t.Fatal("built-in @eaDir must still be skipped")
	}
	if skipDir("Moments") {
		t.Fatal("ordinary directory wrongly skipped")
	}
	if KindOf("a.JXL") != "photo" {
		t.Fatalf("custom photo ext not recognised: %s", KindOf("a.JXL"))
	}
	if KindOf("a.heic") != "other" {
		t.Fatalf("replaced default should no longer match: %s", KindOf("a.heic"))
	}
	if KindOf("a.mp4") != "video" || KindOf("a.dng") != "raw" || KindOf("a.mov") != "other" {
		t.Fatalf("custom raw/video sets not applied")
	}
}
