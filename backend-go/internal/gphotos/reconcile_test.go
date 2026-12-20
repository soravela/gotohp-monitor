package gphotos

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"

	"gotohp-monitor/internal/config"
	"gotohp-monitor/internal/hub"
)

func newTestClient(t *testing.T) *Client {
	t.Helper()
	dir := t.TempDir()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "t.db")+"?mode=rwc")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	stmts := []string{
		`CREATE TABLE assets (id INTEGER PRIMARY KEY, rel TEXT, dir TEXT, name TEXT, size INTEGER DEFAULT 0, sha1 TEXT,
			media_key TEXT, status TEXT, reason TEXT, source TEXT, deleted_at TEXT, updated_at TEXT, taken_at INTEGER)`,
		`CREATE TABLE remote_assets (media_key TEXT PRIMARY KEY, account TEXT, dedup_key TEXT, sha1 TEXT,
			filename TEXT, size INTEGER, taken_at INTEGER, mime_type TEXT, is_live INTEGER DEFAULT 0,
			live_pair_key TEXT, remote_album TEXT, url TEXT, download_status TEXT DEFAULT 'pending',
			local_asset_id INTEGER, local_rel TEXT, last_error TEXT, synced_at TEXT)`,
		`CREATE TABLE download_ledger (sha1 TEXT PRIMARY KEY, media_key TEXT, filename TEXT, rel TEXT, size INTEGER, created_at TEXT)`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("schema: %v", err)
		}
	}
	return New(config.Env{DataDir: dir}, db, db, hub.New())
}

// A cloud photo that already exists locally must be marked as a duplicate so
// it is not downloaded a second time.
func TestReconcileMarksLocalDuplicates(t *testing.T) {
	c := newTestClient(t)
	ctx := context.Background()
	if _, err := c.writer.ExecContext(ctx,
		`INSERT INTO assets (id, rel, dir, name, sha1, media_key, status, source, deleted_at, updated_at, taken_at)
		 VALUES (1, 'Photos/a.jpg', 'Photos', 'a.jpg', 'sha-a', NULL, 'pending', 'synology', NULL, '2026-01-01', 100)`); err != nil {
		t.Fatalf("insert asset: %v", err)
	}
	if _, err := c.writer.ExecContext(ctx,
		`INSERT INTO remote_assets (media_key, sha1, filename, size, taken_at, download_status, synced_at)
		 VALUES ('mk-a', 'sha-a', 'a.jpg', 10, 100, 'pending', '2026-01-01')`); err != nil {
		t.Fatalf("insert remote: %v", err)
	}
	counts, err := c.Reconcile(ctx)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if counts.Exact != 1 {
		t.Fatalf("exact=%d, want 1 (counts=%+v)", counts.Exact, counts)
	}
	var status, localRel string
	if err := c.writer.QueryRowContext(ctx,
		"SELECT download_status, local_rel FROM remote_assets WHERE media_key='mk-a'").Scan(&status, &localRel); err != nil {
		t.Fatalf("query: %v", err)
	}
	if status != "remote_duplicate" {
		t.Fatalf("download_status=%q, want remote_duplicate", status)
	}
	if localRel != "Photos/a.jpg" {
		t.Fatalf("local_rel=%q, want Photos/a.jpg", localRel)
	}
	if counts.Pending != 0 {
		t.Fatalf("pending=%d, want 0", counts.Pending)
	}
}

// A local asset that already exists in the cloud must be marked as a remote
// duplicate so it is not uploaded again.
func TestReconcileMarksLocalAssets(t *testing.T) {
	c := newTestClient(t)
	ctx := context.Background()
	if _, err := c.writer.ExecContext(ctx,
		`INSERT INTO assets (id, rel, dir, name, sha1, media_key, status, source, deleted_at, updated_at, taken_at)
		 VALUES (2, 'Photos/b.jpg', 'Photos', 'b.jpg', 'sha-b', NULL, 'pending', 'synology', NULL, '2026-01-01', 200)`); err != nil {
		t.Fatalf("insert asset: %v", err)
	}
	if _, err := c.writer.ExecContext(ctx,
		`INSERT INTO remote_assets (media_key, sha1, filename, size, taken_at, download_status, synced_at)
		 VALUES ('mk-b', 'sha-b', 'b.jpg', 10, 200, 'pending', '2026-01-01')`); err != nil {
		t.Fatalf("insert remote: %v", err)
	}
	counts, err := c.Reconcile(ctx)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if counts.LocalMarked != 1 {
		t.Fatalf("local_marked=%d, want 1 (counts=%+v)", counts.LocalMarked, counts)
	}
	var status string
	if err := c.writer.QueryRowContext(ctx, "SELECT status FROM assets WHERE id=2").Scan(&status); err != nil {
		t.Fatalf("query: %v", err)
	}
	if status != "remote_duplicate" {
		t.Fatalf("asset status=%q, want remote_duplicate", status)
	}
}

// A photo that was downloaded before (ledger entry) must not be downloaded again.
func TestReconcileUsesDownloadLedger(t *testing.T) {
	c := newTestClient(t)
	ctx := context.Background()
	if _, err := c.writer.ExecContext(ctx,
		`INSERT INTO download_ledger (sha1, media_key, filename, rel, size, created_at)
		 VALUES ('sha-c', 'mk-c', 'c.jpg', 'c.jpg', 10, '2026-01-01')`); err != nil {
		t.Fatalf("insert ledger: %v", err)
	}
	if _, err := c.writer.ExecContext(ctx,
		`INSERT INTO remote_assets (media_key, sha1, filename, size, taken_at, download_status, synced_at)
		 VALUES ('mk-c', 'sha-c', 'c.jpg', 10, 300, 'pending', '2026-01-01')`); err != nil {
		t.Fatalf("insert remote: %v", err)
	}
	counts, err := c.Reconcile(ctx)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if counts.Exact != 1 {
		t.Fatalf("exact=%d, want 1 (counts=%+v)", counts.Exact, counts)
	}
	var status string
	if err := c.writer.QueryRowContext(ctx,
		"SELECT download_status FROM remote_assets WHERE media_key='mk-c'").Scan(&status); err != nil {
		t.Fatalf("query: %v", err)
	}
	if status != "remote_duplicate" {
		t.Fatalf("download_status=%q, want remote_duplicate", status)
	}
}

// A cloud photo with the same name and a close capture time must be flagged
// as a probable duplicate. The local asset has no hash yet: two different
// hashes mean the files differ, so that case is NOT a duplicate.
func TestReconcileFlagsProbableDuplicates(t *testing.T) {
	c := newTestClient(t)
	ctx := context.Background()
	if _, err := c.writer.ExecContext(ctx,
		`INSERT INTO assets (id, rel, dir, name, sha1, media_key, status, source, deleted_at, updated_at, taken_at)
		 VALUES (3, 'Photos/d.jpg', 'Photos', 'd.jpg', NULL, NULL, 'pending', 'synology', NULL, '2026-01-01', 500)`); err != nil {
		t.Fatalf("insert asset: %v", err)
	}
	if _, err := c.writer.ExecContext(ctx,
		`INSERT INTO remote_assets (media_key, sha1, filename, size, taken_at, download_status, synced_at)
		 VALUES ('mk-d', 'sha-other', 'd.jpg', 10, 501, 'pending', '2026-01-01')`); err != nil {
		t.Fatalf("insert remote: %v", err)
	}
	counts, err := c.Reconcile(ctx)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if counts.Probable != 1 {
		t.Fatalf("probable=%d, want 1 (counts=%+v)", counts.Probable, counts)
	}
	var status string
	if err := c.writer.QueryRowContext(ctx,
		"SELECT download_status FROM remote_assets WHERE media_key='mk-d'").Scan(&status); err != nil {
		t.Fatalf("query: %v", err)
	}
	if status != "probable_dup" {
		t.Fatalf("download_status=%q, want probable_dup", status)
	}
}

// Two files with the same name but different hashes are genuinely different
// files and must not be flagged as duplicates.
func TestReconcileDoesNotFlagDifferentHashes(t *testing.T) {
	c := newTestClient(t)
	ctx := context.Background()
	if _, err := c.writer.ExecContext(ctx,
		`INSERT INTO assets (id, rel, dir, name, sha1, media_key, status, source, deleted_at, updated_at, taken_at)
		 VALUES (4, 'Photos/e.jpg', 'Photos', 'e.jpg', 'sha-local', NULL, 'pending', 'synology', NULL, '2026-01-01', 600)`); err != nil {
		t.Fatalf("insert asset: %v", err)
	}
	if _, err := c.writer.ExecContext(ctx,
		`INSERT INTO remote_assets (media_key, sha1, filename, size, taken_at, download_status, synced_at)
		 VALUES ('mk-e', 'sha-other', 'e.jpg', 10, 601, 'pending', '2026-01-01')`); err != nil {
		t.Fatalf("insert remote: %v", err)
	}
	counts, err := c.Reconcile(ctx)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if counts.Probable != 0 {
		t.Fatalf("probable=%d, want 0 (counts=%+v)", counts.Probable, counts)
	}
	var status string
	if err := c.writer.QueryRowContext(ctx,
		"SELECT download_status FROM remote_assets WHERE media_key='mk-e'").Scan(&status); err != nil {
		t.Fatalf("query: %v", err)
	}
	if status != "pending" {
		t.Fatalf("download_status=%q, want pending", status)
	}
}

// Re-encoded or EXIF-rewritten Google photos with a different SHA1 but exact
// filename and non-zero byte size must reconcile to remote_duplicate both ways.
func TestReconcileMatchesByFilenameAndExactSize(t *testing.T) {
	c := newTestClient(t)
	ctx := context.Background()
	if _, err := c.writer.ExecContext(ctx,
		`INSERT INTO assets (id, rel, dir, name, size, sha1, media_key, status, source, deleted_at, updated_at, taken_at)
		 VALUES
		   (10, 'FromGoogle/same.jpg', 'FromGoogle', 'same.jpg', 95926, 'sha-local-10', NULL, 'pending', 'synology', NULL, '2026-01-01', NULL),
		   (11, 'Moments/diffsize.jpg', 'Moments', 'diffsize.jpg', 5000, 'sha-local-11', NULL, 'pending', 'synology', NULL, '2026-01-01', NULL)`); err != nil {
		t.Fatalf("insert assets: %v", err)
	}
	if _, err := c.writer.ExecContext(ctx,
		`INSERT INTO remote_assets (media_key, sha1, filename, size, taken_at, download_status, synced_at)
		 VALUES
		   ('mk-same', 'sha-cloud-10', 'same.jpg', 95926, NULL, 'pending', '2026-01-01'),
		   ('mk-diff', 'sha-cloud-11', 'diffsize.jpg', 9000, NULL, 'pending', '2026-01-01')`); err != nil {
		t.Fatalf("insert remote: %v", err)
	}
	counts, err := c.Reconcile(ctx)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if counts.Exact != 1 || counts.Pending != 1 || counts.LocalMarked != 1 {
		t.Fatalf("unexpected counts: %+v", counts)
	}
	var dlStatus, assetStatus, mediaKey string
	if err := c.writer.QueryRowContext(ctx,
		"SELECT download_status FROM remote_assets WHERE media_key='mk-same'").Scan(&dlStatus); err != nil {
		t.Fatalf("query remote same: %v", err)
	}
	if dlStatus != "remote_duplicate" {
		t.Fatalf("remote same download_status=%q, want remote_duplicate", dlStatus)
	}
	if err := c.writer.QueryRowContext(ctx,
		"SELECT status, COALESCE(media_key,'') FROM assets WHERE id=10").Scan(&assetStatus, &mediaKey); err != nil {
		t.Fatalf("query asset 10: %v", err)
	}
	if assetStatus != "remote_duplicate" || mediaKey != "mk-same" {
		t.Fatalf("asset 10 status=%q mediaKey=%q, want remote_duplicate / mk-same", assetStatus, mediaKey)
	}
	var diffStatus string
	if err := c.writer.QueryRowContext(ctx,
		"SELECT status FROM assets WHERE id=11").Scan(&diffStatus); err != nil {
		t.Fatalf("query asset 11: %v", err)
	}
	if diffStatus != "pending" {
		t.Fatalf("asset 11 status=%q, want pending", diffStatus)
	}
}

func TestReconcileEmptyStringSha1DoesNotDisableProbableDupOrFalseMatch(t *testing.T) {
	c := newTestClient(t)
	ctx := context.Background()
	// Local asset has SHA1; remote has empty string "" SHA1 and same name + taken_at -> must still probable_dup.
	// Another local asset with empty "" SHA1 must NOT match remote_duplicate on "" = "".
	if _, err := c.writer.ExecContext(ctx,
		`INSERT INTO assets (id, rel, dir, name, size, sha1, media_key, status, source, deleted_at, updated_at, taken_at)
		 VALUES
		   (20, 'Moments/p.jpg', 'Moments', 'p.jpg', 100, 'sha-local-20', NULL, 'pending', 'synology', NULL, '2026-01-01', 1000),
		   (21, 'Moments/empty.jpg', 'Moments', 'empty.jpg', 200, '', NULL, 'pending', 'synology', NULL, '2026-01-01', 2000)`); err != nil {
		t.Fatalf("insert assets: %v", err)
	}
	if _, err := c.writer.ExecContext(ctx,
		`INSERT INTO remote_assets (media_key, sha1, filename, size, taken_at, download_status, synced_at)
		 VALUES
		   ('mk-empty-remote', '', 'p.jpg', 150, 1001, 'pending', '2026-01-01'),
		   ('mk-other', '', 'other.jpg', 300, 3000, 'pending', '2026-01-01')`); err != nil {
		t.Fatalf("insert remote: %v", err)
	}
	counts, err := c.Reconcile(ctx)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if counts.Probable != 1 {
		t.Fatalf("probable = %d, want 1", counts.Probable)
	}
	var stRemote, stLocal string
	_ = c.writer.QueryRowContext(ctx, "SELECT download_status FROM remote_assets WHERE media_key='mk-empty-remote'").Scan(&stRemote)
	_ = c.writer.QueryRowContext(ctx, "SELECT status FROM assets WHERE id=21").Scan(&stLocal)
	if stRemote != "probable_dup" {
		t.Fatalf("mk-empty-remote download_status = %q, want probable_dup", stRemote)
	}
	if stLocal != "pending" {
		t.Fatalf("empty-sha1 asset status = %q, want pending (must not false-match empty sha1)", stLocal)
	}
}

// Re-encoded downloads under DownloadMount (e.g. FromGoogle/) have different
// local SHA1 and byte sizes than remote_assets. After a clean DB rebuild they
// must still reconcile bidirectionally via _gp_<prefix> or YYYY/MM filename
// match, without falsely matching unrelated folders like Moments/.
func TestReconcileDownloadMountReencoded(t *testing.T) {
	c := newTestClient(t)
	c.env.DownloadMount = "FromGoogle"
	ctx := context.Background()

	// Remote items: foo.JPG (2016-10) and IMG_0081.JPG (2016-11).
	stmts := []string{
		`INSERT INTO remote_assets (media_key, sha1, filename, size, taken_at, download_status, synced_at) VALUES
		 ('mk-foo', 'e8569885f172664cb973a234b817f15527c64e38', 'foo.JPG', 15736101, 1476489600, 'pending', '2026-12-20'),
		 ('mk-img', 'd3e53484e4a2257159d76ab3fa340bec10474bd7', 'IMG_0081.JPG', 3274506, 1479168000, 'pending', '2026-12-20')`,
		`INSERT INTO assets (id, rel, dir, name, size, sha1, media_key, status, source, deleted_at, updated_at, taken_at) VALUES
		 (1, 'FromGoogle/2016/10/foo_gp_e85698.JPG', 'FromGoogle/2016/10', 'foo_gp_e85698.JPG', 59635, '43b03892d10b', NULL, 'pending', 'synology', NULL, '2026-12-20', 0),
		 (2, 'FromGoogle/2016/10/foo_gp_e85698-2.JPG', 'FromGoogle/2016/10', 'foo_gp_e85698-2.JPG', 59635, '43b03892d10b', NULL, 'pending', 'synology', NULL, '2026-12-20', 0),
		 (3, 'FromGoogle/2016/11/IMG_0081.JPG', 'FromGoogle/2016/11', 'IMG_0081.JPG', 714996, 'beefd429a28a', NULL, 'pending', 'synology', NULL, '2026-12-20', 0),
		 (4, 'Moments/IMG_0081.JPG', 'Moments', 'IMG_0081.JPG', 999999, 'aaaaaaaaaaaa', NULL, 'pending', 'synology', NULL, '2026-12-20', 1479168000)`,
	}
	for _, s := range stmts {
		if _, err := c.writer.ExecContext(ctx, s); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	counts, err := c.Reconcile(ctx)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if counts.LocalMarked != 3 {
		t.Fatalf("LocalMarked = %d, want 3 (counts=%+v)", counts.LocalMarked, counts)
	}
	if counts.Exact != 2 || counts.Pending != 0 {
		t.Fatalf("Exact=%d Pending=%d, want 2/0 (counts=%+v)", counts.Exact, counts.Pending, counts)
	}
	for _, id := range []int{1, 2, 3} {
		var st, mk string
		_ = c.writer.QueryRowContext(ctx, "SELECT status, COALESCE(media_key,'') FROM assets WHERE id=?", id).Scan(&st, &mk)
		if st != "remote_duplicate" || mk == "" {
			t.Fatalf("asset %d status=%q media_key=%q, want remote_duplicate with media_key", id, st, mk)
		}
	}
	var momentsSt string
	_ = c.writer.QueryRowContext(ctx, "SELECT status FROM assets WHERE id=4").Scan(&momentsSt)
	if momentsSt != "pending" {
		t.Fatalf("Moments asset falsely matched: status=%q, want pending", momentsSt)
	}
	var ledgerCnt int
	_ = c.writer.QueryRowContext(ctx, "SELECT COUNT(*) FROM download_ledger").Scan(&ledgerCnt)
	if ledgerCnt != 4 {
		t.Fatalf("download_ledger count=%d, want 4 (both remote and local SHA1 for mk-foo and mk-img)", ledgerCnt)
	}
}

// Any remaining pending asset inside DownloadMount is still a Google download
// even when the cloud index no longer has a matching filename. It must be
// treated as a remote duplicate and recorded in the ledger so a clean DB
// rebuild does not re-upload it.
func TestReconcileDownloadMountFallbackUnmatched(t *testing.T) {
	c := newTestClient(t)
	c.env.DownloadMount = "FromGoogle"
	ctx := context.Background()
	if _, err := c.writer.ExecContext(ctx,
		`INSERT INTO assets (id, rel, dir, name, size, sha1, media_key, status, source, deleted_at, updated_at, taken_at)
		 VALUES (30, 'FromGoogle/2017/03/IMG_1819-COLLAGE.jpg', 'FromGoogle/2017/03', 'IMG_1819-COLLAGE.jpg', 712427, 'd067faf74559', NULL, 'pending', 'synology', NULL, '2026-12-20', 0)`); err != nil {
		t.Fatalf("insert asset: %v", err)
	}
	counts, err := c.Reconcile(ctx)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if counts.LocalMarked != 1 {
		t.Fatalf("LocalMarked=%d, want 1", counts.LocalMarked)
	}
	var st, reason string
	_ = c.writer.QueryRowContext(ctx, "SELECT status, COALESCE(reason,'') FROM assets WHERE id=30").Scan(&st, &reason)
	if st != "remote_duplicate" || reason != "google_download" {
		t.Fatalf("asset status=%q reason=%q, want remote_duplicate / google_download", st, reason)
	}
	var ledgerCnt int
	_ = c.writer.QueryRowContext(ctx, "SELECT COUNT(*) FROM download_ledger WHERE sha1='d067faf74559'").Scan(&ledgerCnt)
	if ledgerCnt != 1 {
		t.Fatalf("ledger entry for unmatched download missing")
	}
}
