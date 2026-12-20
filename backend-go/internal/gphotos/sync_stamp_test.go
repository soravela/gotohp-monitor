package gphotos

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"gotohp-monitor/internal/hub"
)

// One refresh uses ONE synced_at stamp across all batches. The stale cleanup
// compares against that stamp, so per-batch timestamps would make it delete
// every earlier batch of the same refresh — exactly the regression that wiped
// 17,500 rows on the NAS. This test writes two batches and asserts both
// survive the cleanup.
func TestSyncKeepsAllBatchesAfterCleanup(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "t.db")
	db, err := openFullDB(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// 600 items force two 500-row batches through the JSON index path.
	items := make([]RemoteItem, 600)
	for i := range items {
		items[i] = RemoteItem{MediaKey: mkKey(i), Filename: "f.jpg", Size: 1, TakenAt: 100}
	}
	indexPath := filepath.Join(dir, "remote-index.json")
	raw, _ := json.Marshal(items)
	if err := os.WriteFile(indexPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	// Seed one stale row from a previous refresh that must be purged.
	if _, err := db.Exec(`INSERT INTO remote_assets (media_key, filename, size, taken_at, download_status, synced_at)
		VALUES ('stale-key','old.jpg',1,1,'pending','2026-12-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	env := envForIndex(indexPath, dir)
	c := New(env, db, db, hub.New())
	n, err := c.Sync(context.Background())
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if n != 600 {
		t.Fatalf("written=%d, want 600", n)
	}
	var total int
	if err := db.QueryRow(`SELECT COUNT(*) FROM remote_assets`).Scan(&total); err != nil {
		t.Fatal(err)
	}
	if total != 600 {
		t.Fatalf("清理后剩 %d 行，应为 600（本批全保留 + 过期 1 行删除）", total)
	}
	var stale int
	if err := db.QueryRow(`SELECT COUNT(*) FROM remote_assets WHERE media_key='stale-key'`).Scan(&stale); err != nil {
		t.Fatal(err)
	}
	if stale != 0 {
		t.Fatal("过期行没有被清理")
	}
}

// mkKey renders a stable pseudo media key.
func mkKey(i int) string {
	return "AF1QipTEST" + string(rune('a'+i%26)) + itoa(i)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	digits := ""
	for n > 0 {
		digits = string(rune('0'+n%10)) + digits
		n /= 10
	}
	return digits
}
