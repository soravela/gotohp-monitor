package gphotos

import (
	"context"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// newStaleDB reuses the reconcile test client (same schema).
func newStaleDB(t *testing.T) *Client {
	t.Helper()
	return newTestClient(t)
}

// cleanupStaleAndRestore must delete the remote rows the newest refresh did
// not see (Google deleted them) and restore their local assets to pending.
func TestCleanupStaleAndRestore(t *testing.T) {
	c := newStaleDB(t)
	ctx := context.Background()
	// A fresh row (seen in this refresh) and a stale one (deleted upstream).
	if _, err := c.writer.ExecContext(ctx,
		`INSERT INTO remote_assets (media_key, sha1, filename, size, taken_at, download_status, synced_at)
		 VALUES ('live','sha-live','a.jpg',1,1,'pending','2026-12-16T12:00:00Z'),
		        ('gone','sha-gone','b.jpg',1,1,'pending','2026-12-01T12:00:00Z')`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if _, err := c.writer.ExecContext(ctx,
		`INSERT INTO assets (id, rel, dir, name, sha1, media_key, status, source, deleted_at, updated_at, taken_at)
		 VALUES (1,'Photos/b.jpg','Photos','b.jpg','sha-gone','gone','remote_duplicate','synology',NULL,'2026-12-01','')`); err != nil {
		t.Fatalf("asset: %v", err)
	}
	deleted, restored, err := c.cleanupStaleAndRestore(ctx, "2026-12-16T12:00:00Z")
	if err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("stale_deleted=%d, want 1", deleted)
	}
	if restored != 1 {
		t.Fatalf("local_restored=%d, want 1", restored)
	}
	var n int
	if err := c.writer.QueryRowContext(ctx, "SELECT COUNT(*) FROM remote_assets WHERE media_key='gone'").Scan(&n); err != nil || n != 0 {
		t.Fatalf("过期行仍在: n=%d err=%v", n, err)
	}
	var status string
	if err := c.writer.QueryRowContext(ctx, "SELECT status FROM assets WHERE id=1").Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "pending" {
		t.Fatalf("本地资产应恢复 pending, got %q", status)
	}
}

// A local asset whose hash still exists upstream must NOT be restored: the
// stale row deletion must not unlock a file Google still has.
func TestCleanupStaleKeepsMatchingHash(t *testing.T) {
	c := newStaleDB(t)
	ctx := context.Background()
	if _, err := c.writer.ExecContext(ctx,
		`INSERT INTO remote_assets (media_key, sha1, filename, size, taken_at, download_status, synced_at)
		 VALUES ('live','sha-x','a.jpg',1,1,'pending','2026-12-16T12:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := c.writer.ExecContext(ctx,
		`INSERT INTO assets (id, rel, dir, name, sha1, media_key, status, source, deleted_at, updated_at, taken_at)
		 VALUES (2,'Photos/a.jpg','Photos','a.jpg','sha-x',NULL,'remote_duplicate','synology',NULL,'2026-12-16','')`); err != nil {
		t.Fatal(err)
	}
	_, restored, err := c.cleanupStaleAndRestore(ctx, "2026-12-16T12:00:00Z")
	if err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	if restored != 0 {
		t.Fatalf("哈希仍在上游的资产不应恢复: restored=%d", restored)
	}
	var status string
	_ = c.writer.QueryRowContext(ctx, "SELECT status FROM assets WHERE id=2").Scan(&status)
	if status != "remote_duplicate" {
		t.Fatalf("状态不应改变: %q", status)
	}
}

// TestSyncSerialisesConcurrentCalls asserts the sync mutex exists and
// serialises callers: two Python gpmc processes writing the same cache db
// concurrently would corrupt it.
func TestSyncSerialisesConcurrentCalls(t *testing.T) {
	c := newTestClient(t)
	locked := make(chan struct{})
	c.syncMu.Lock()
	go func() {
		c.syncMu.Lock()
		close(locked)
		c.syncMu.Unlock()
	}()
	select {
	case <-locked:
		t.Fatal("Sync 没有互斥：第二个调用没有排队")
	case <-time.After(150 * time.Millisecond):
		// good: the second caller is still waiting
	}
	c.syncMu.Unlock()
	<-locked
}
