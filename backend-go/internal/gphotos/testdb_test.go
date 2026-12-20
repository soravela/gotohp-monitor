package gphotos

import (
	"database/sql"
	"path/filepath"

	_ "modernc.org/sqlite"

	"gotohp-monitor/internal/config"
)

// openFullDB opens a client-backed test database with the production schema
// (including the reason column the stale-restore writes).
func openFullDB(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?mode=rwc")
	if err != nil {
		return nil, err
	}
	stmts := []string{
		`CREATE TABLE assets (id INTEGER PRIMARY KEY, rel TEXT, dir TEXT, name TEXT, size INTEGER DEFAULT 0, sha1 TEXT,
			media_key TEXT, status TEXT, reason TEXT, source TEXT, deleted_at TEXT, updated_at TEXT, taken_at INTEGER)`,
		`CREATE TABLE remote_assets (media_key TEXT PRIMARY KEY, account TEXT, dedup_key TEXT, sha1 TEXT,
			filename TEXT, size INTEGER, taken_at INTEGER, mime_type TEXT, is_live INTEGER DEFAULT 0,
			live_pair_key TEXT, remote_album TEXT, url TEXT, download_status TEXT DEFAULT 'pending',
			local_asset_id INTEGER, local_rel TEXT, last_error TEXT, synced_at TEXT)`,
		`CREATE TABLE download_ledger (sha1 TEXT PRIMARY KEY, media_key TEXT, filename TEXT, rel TEXT, size INTEGER, created_at TEXT)`,
		`CREATE TABLE remote_sync_state (key TEXT PRIMARY KEY, value TEXT, updated_at TEXT)`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			db.Close()
			return nil, err
		}
	}
	return db, nil
}

// envForIndex builds an env that reads the remote index from a JSON file.
func envForIndex(indexPath, dir string) config.Env {
	return config.Env{DataDir: dir, RemoteIndexFile: indexPath}
}
