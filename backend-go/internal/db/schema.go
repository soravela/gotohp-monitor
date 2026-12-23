// Package db owns SQLite connections: one WAL writer + N read-only readers, with additive migration.
package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const SchemaVersion = 4

const schemaSQL = `
CREATE TABLE IF NOT EXISTS assets (
  id INTEGER PRIMARY KEY,
  rel TEXT NOT NULL UNIQUE,
  dir TEXT NOT NULL,
  name TEXT NOT NULL,
  ext TEXT NOT NULL,
  kind TEXT NOT NULL,
  size INTEGER NOT NULL,
  mtime_ns INTEGER NOT NULL,
  hash TEXT,
  status TEXT NOT NULL DEFAULT 'pending',
  reason TEXT NOT NULL DEFAULT 'new',
  live_role TEXT,
  live_pair_id INTEGER,
  dup_of INTEGER,
  media_key TEXT,
  last_error TEXT,
  attempts INTEGER NOT NULL DEFAULT 0,
  first_seen_at TEXT NOT NULL,
  updated_at TEXT NOT NULL,
  uploaded_at TEXT,
  deleted_at TEXT,
  syno_item_id INTEGER,
  sha1 TEXT,
  taken_at INTEGER,
  syno_cache_key TEXT,
  source TEXT NOT NULL DEFAULT 'synology'
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_assets_syno_item ON assets(syno_item_id) WHERE syno_item_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_assets_sha1 ON assets(sha1);
CREATE INDEX IF NOT EXISTS idx_assets_media_key ON assets(media_key);
CREATE INDEX IF NOT EXISTS idx_assets_name ON assets(name);
CREATE INDEX IF NOT EXISTS idx_assets_dir ON assets(dir);
CREATE INDEX IF NOT EXISTS idx_assets_status ON assets(status);
CREATE INDEX IF NOT EXISTS idx_assets_size ON assets(size);
CREATE INDEX IF NOT EXISTS idx_assets_hash ON assets(hash);
CREATE INDEX IF NOT EXISTS idx_assets_active_rel ON assets(deleted_at, rel);
CREATE INDEX IF NOT EXISTS idx_assets_active_dir ON assets(deleted_at, dir);
CREATE TABLE IF NOT EXISTS syno_albums (
  id INTEGER PRIMARY KEY, name TEXT NOT NULL, album_type TEXT,
  item_count INTEGER NOT NULL DEFAULT 0,
  upload_enabled INTEGER NOT NULL DEFAULT 1,
  sort_order INTEGER NOT NULL DEFAULT 0, updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS syno_album_items (album_id INTEGER NOT NULL, asset_id INTEGER NOT NULL, PRIMARY KEY (album_id, asset_id));
CREATE INDEX IF NOT EXISTS idx_syno_album_items_asset ON syno_album_items(asset_id);
CREATE TABLE IF NOT EXISTS runs (
  id INTEGER PRIMARY KEY, mode TEXT NOT NULL, status TEXT NOT NULL, threads INTEGER NOT NULL,
  album TEXT, live INTEGER NOT NULL DEFAULT 1, total INTEGER NOT NULL DEFAULT 0,
  processed INTEGER NOT NULL DEFAULT 0, succeeded INTEGER NOT NULL DEFAULT 0,
  skipped INTEGER NOT NULL DEFAULT 0, failed INTEGER NOT NULL DEFAULT 0,
  bytes_total INTEGER NOT NULL DEFAULT 0, bytes_done INTEGER NOT NULL DEFAULT 0,
  stop_reason TEXT, last_error TEXT, started_at TEXT NOT NULL, finished_at TEXT, updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS run_items (
  id INTEGER PRIMARY KEY, run_id INTEGER NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
  kind TEXT NOT NULL, paths TEXT NOT NULL, asset_ids TEXT NOT NULL,
  size INTEGER NOT NULL DEFAULT 0, status TEXT NOT NULL DEFAULT 'queued',
  attempts INTEGER NOT NULL DEFAULT 0, media_key TEXT, error TEXT,
  error_class TEXT, skip_code TEXT, updated_at TEXT NOT NULL, album TEXT
);
CREATE INDEX IF NOT EXISTS idx_items_run ON run_items(run_id, status);
CREATE TABLE IF NOT EXISTS logs (
  id INTEGER PRIMARY KEY, ts TEXT NOT NULL, level TEXT NOT NULL, source TEXT NOT NULL,
  message TEXT NOT NULL, data TEXT, run_id INTEGER, key TEXT
);
CREATE INDEX IF NOT EXISTS idx_logs_ts ON logs(ts);
CREATE INDEX IF NOT EXISTS idx_logs_source ON logs(source, id);
CREATE INDEX IF NOT EXISTS idx_logs_key ON logs(key, ts);
CREATE TABLE IF NOT EXISTS remote_assets (
  media_key TEXT PRIMARY KEY, account TEXT, dedup_key TEXT, sha1 TEXT, filename TEXT,
  size INTEGER, taken_at INTEGER, mime_type TEXT, is_live INTEGER NOT NULL DEFAULT 0,
  live_pair_key TEXT, remote_album TEXT, url TEXT,
  download_status TEXT NOT NULL DEFAULT 'pending', local_asset_id INTEGER,
  local_rel TEXT, last_error TEXT, synced_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_remote_sha1 ON remote_assets(sha1);
CREATE INDEX IF NOT EXISTS idx_remote_filename ON remote_assets(filename);
CREATE INDEX IF NOT EXISTS idx_remote_status ON remote_assets(download_status);
CREATE INDEX IF NOT EXISTS idx_remote_taken ON remote_assets(taken_at);
CREATE TABLE IF NOT EXISTS download_runs (
  id INTEGER PRIMARY KEY, mode TEXT NOT NULL, status TEXT NOT NULL, filter TEXT,
  total INTEGER NOT NULL DEFAULT 0, processed INTEGER NOT NULL DEFAULT 0,
  succeeded INTEGER NOT NULL DEFAULT 0, skipped INTEGER NOT NULL DEFAULT 0,
  failed INTEGER NOT NULL DEFAULT 0, bytes_total INTEGER NOT NULL DEFAULT 0,
  bytes_done INTEGER NOT NULL DEFAULT 0, stop_reason TEXT, last_error TEXT,
  started_at TEXT NOT NULL, finished_at TEXT, updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS download_items (
  id INTEGER PRIMARY KEY, run_id INTEGER NOT NULL REFERENCES download_runs(id) ON DELETE CASCADE,
  media_key TEXT NOT NULL, filename TEXT, size INTEGER NOT NULL DEFAULT 0,
  status TEXT NOT NULL DEFAULT 'queued', attempts INTEGER NOT NULL DEFAULT 0,
  error TEXT, error_class TEXT, target_rel TEXT, updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_download_items_run ON download_items(run_id, status);
CREATE TABLE IF NOT EXISTS download_ledger (sha1 TEXT PRIMARY KEY, media_key TEXT, filename TEXT, rel TEXT, size INTEGER, created_at TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS idx_download_ledger_media_key ON download_ledger(media_key);
CREATE TABLE IF NOT EXISTS download_partials (
  media_key TEXT PRIMARY KEY, target_rel TEXT NOT NULL DEFAULT '',
  expected_size INTEGER NOT NULL DEFAULT 0, downloaded_bytes INTEGER NOT NULL DEFAULT 0,
  etag TEXT NOT NULL DEFAULT '', last_modified TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS settings (key TEXT PRIMARY KEY, value TEXT NOT NULL, updated_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS secrets (key TEXT PRIMARY KEY, value TEXT NOT NULL, updated_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS sessions (token_hash TEXT PRIMARY KEY, client TEXT, created_at TEXT NOT NULL, expires_at TEXT NOT NULL);
-- v2.0 additive: Synology folder-id -> relative path cache (kills 1,806-folder HTTP crawl)
CREATE TABLE IF NOT EXISTS syno_folders (id INTEGER PRIMARY KEY, parent_id INTEGER, rel TEXT, updated_at TEXT);
-- v2.0 additive: Google Photos incremental sync checkpoint
CREATE TABLE IF NOT EXISTS remote_sync_state (key TEXT PRIMARY KEY, value TEXT NOT NULL, updated_at TEXT NOT NULL);
`

var colAdditions = map[string][][2]string{
	"assets": {
		{"syno_item_id", "INTEGER"}, {"sha1", "TEXT"}, {"taken_at", "INTEGER"},
		{"syno_cache_key", "TEXT"}, {"source", "TEXT NOT NULL DEFAULT 'synology'"},
	},
	"run_items":     {{"album", "TEXT"}},
	"remote_assets": {{"url", "TEXT"}},
}

type Pool struct {
	Writer *sql.DB
	Reader *sql.DB
	Path   string
}

func now() string { return time.Now().UTC().Format("2006-01-02T15:04:05.000Z07:00") }

func connect(path string, readOnly bool) (*sql.DB, error) {
	dsn := "file:" + filepath.ToSlash(path)
	if readOnly {
		dsn += "?mode=ro"
	} else {
		dsn += "?mode=rwc"
	}
	dsn += "&_pragma=busy_timeout(10000)&_pragma=foreign_keys(1)"
	if !readOnly {
		dsn += "&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=temp_store(MEMORY)&_pragma=mmap_size(268435456)&_pragma=cache_size(-65536)"
	} else {
		dsn += "&_pragma=query_only(1)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	return db, nil
}

func tableColumns(tx *sql.Tx, table string) (map[string]bool, error) {
	rows, err := tx.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var cid, notnull, pk int
		var name, typ string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		out[name] = true
	}
	return out, rows.Err()
}

func backup(path, dir string) {
	if _, err := os.Stat(path); err != nil {
		return
	}
	_ = os.MkdirAll(dir, 0o755)
	stamp := time.Now().UTC().Format("20060102-150405")
	target := filepath.Join(dir, "monitor-"+stamp+".db")
	data, err := os.ReadFile(path)
	if err == nil {
		_ = os.WriteFile(target, data, 0o600)
	}
}

// Init migrates and returns a dual-pool. Safe to call on an existing v1.2 database.
func Init(path, backupDir string) (*Pool, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	upgrading := false
	if _, err := os.Stat(path); err == nil {
		probe, err := connect(path, false)
		if err != nil {
			return nil, err
		}
		var version int
		if err := probe.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
			upgrading = true
		} else {
			upgrading = version < SchemaVersion
		}
		_ = probe.Close()
	}
	if upgrading {
		backup(path, backupDir)
	}

	// Migration via the writer connection (schema DDL runs on a dedicated conn).
	writer, err := connect(path, false)
	if err != nil {
		return nil, err
	}
	writer.SetMaxOpenConns(1)
	conn, err := writer.Conn(context.Background())
	if err == nil {
		tx, txErr := conn.BeginTx(context.Background(), nil)
		if txErr == nil {
			for table, additions := range colAdditions {
				cols, colErr := tableColumns(tx, table)
				if colErr != nil {
					txErr = colErr
					break
				}
				if len(cols) == 0 { // new DB: schema.sql will create all columns
					continue
				}
				for _, add := range additions {
					if !cols[add[0]] {
						if _, e := tx.Exec("ALTER TABLE " + table + " ADD COLUMN " + add[0] + " " + add[1]); e != nil && !strings.Contains(e.Error(), "duplicate column") {
							txErr = e
							break
						}
					}
				}
				if txErr != nil {
					break
				}
			}
			if txErr == nil {
				for _, stmt := range strings.Split(schemaSQL, ";") {
					if strings.TrimSpace(stmt) == "" {
						continue
					}
					if _, e := tx.Exec(stmt); e != nil {
						txErr = fmt.Errorf("schema: %w", e)
						break
					}
				}
			}
			if _, e := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", SchemaVersion)); e != nil && txErr == nil {
				txErr = e
			}
			if txErr != nil {
				_ = tx.Rollback()
				_ = conn.Close()
				_ = writer.Close()
				return nil, txErr
			}
			_ = tx.Commit()
		} else {
			_ = conn.Close()
			_ = writer.Close()
			return nil, txErr
		}
		_ = conn.Close()
	}

	reader, err := connect(path, true)
	if err != nil {
		_ = writer.Close()
		return nil, err
	}
	reader.SetMaxOpenConns(8)
	// probe that reader sees schema
	if err = reader.Ping(); err != nil {
		_ = writer.Close()
		_ = reader.Close()
		return nil, err
	}
	// Recover/checkpoint any unmerged WAL frames left by a hard kill, and verify integrity.
	_, _ = writer.Exec("PRAGMA wal_checkpoint(PASSIVE)")
	var integrity string
	if qerr := writer.QueryRow("PRAGMA quick_check").Scan(&integrity); qerr != nil {
		log.Printf("db quick_check warning: %v", qerr)
	} else if !strings.EqualFold(integrity, "ok") {
		log.Printf("db quick_check result: %s", integrity)
	}
	return &Pool{Writer: writer, Reader: reader, Path: path}, nil
}

func (p *Pool) Close() error {
	r := p.Reader.Close()
	// Checkpoint and truncate the WAL cleanly so restart opens a compacted database.
	_, _ = p.Writer.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	w := p.Writer.Close()
	if w != nil {
		return w
	}
	return r
}

// ErrNotFound re-export for callers that don't import database/sql.
var ErrNotFound = errors.New("not found")
