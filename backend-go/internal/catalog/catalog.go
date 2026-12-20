// Package catalog scans /library mounts and computes SHA1 of local assets at disk saturation.
package catalog

import (
	"context"
	"crypto/sha1"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gotohp-monitor/internal/config"
	"gotohp-monitor/internal/paths"
)

type Asset struct {
	ID         int64
	Rel        string
	Dir        string
	Name       string
	Ext        string
	Kind       string
	Size       int64
	MTimeNS    int64
	Hash       sql.NullString
	SHA1       sql.NullString
	MediaKey   sql.NullString
	Status     string
	Reason     string
	SynoItemID sql.NullInt64
	Source     string
}

// Media extension sets mirrored from Python app/media.py.
// NOTE: Python stores extensions WITHOUT a leading dot.
// The extension sets and ignored directories are configurable (IGNORE_DIRS,
// MEDIA_*_EXTS). Configure() replaces the maps once at startup; until then the
// compiled-in defaults are in effect so tests and library users need no setup.
var (
	photoExts     = extSet(config.DefaultMediaExts.Photo)
	rawExts       = extSet(config.DefaultMediaExts.RAW)
	videoExts     = extSet(config.DefaultMediaExts.Video)
	liveStillExts = map[string]bool{"heic": true, "heif": true, "jpg": true, "jpeg": true}
	liveVideoExts = map[string]bool{"mov": true, "mp4": true}

	ignoreDirs  = nameSet(config.DefaultIgnoreDirs)
	ignoreNames = map[string]bool{"Thumbs.db": true, "desktop.ini": true}
)

// extSet lowercases its items: extensions are matched case-insensitively.
func extSet(items []string) map[string]bool {
	out := make(map[string]bool, len(items))
	for _, v := range items {
		if v = strings.ToLower(strings.TrimSpace(v)); v != "" {
			out[v] = true
		}
	}
	return out
}

// nameSet keeps the original case: directory names such as "@eaDir" are
// case-sensitive on Linux, and lowercasing them silently disabled the skip.
func nameSet(items []string) map[string]bool {
	out := make(map[string]bool, len(items))
	for _, v := range items {
		if v = strings.TrimSpace(v); v != "" {
			out[v] = true
		}
	}
	return out
}

// Configure applies the environment's ignored directories and media extension
// sets. Extra ignored directories extend the built-in Synology list; the
// extension sets replace the defaults, so every format the user wants must be
// listed. It is called once at startup, before any scan.
func Configure(env config.Env) {
	extra := nameSet(env.IgnoreDirs)
	ignoreDirs = nameSet(config.DefaultIgnoreDirs)
	for name := range extra {
		ignoreDirs[name] = true
	}
	if len(env.MediaExts.Photo) > 0 {
		photoExts = extSet(env.MediaExts.Photo)
	}
	if len(env.MediaExts.RAW) > 0 {
		rawExts = extSet(env.MediaExts.RAW)
	}
	if len(env.MediaExts.Video) > 0 {
		videoExts = extSet(env.MediaExts.Video)
	}
}

// Exts returns the active extension sets (for callers that must agree with
// the scanner, such as the upload filter).
func Exts() (photo, raw, video map[string]bool) {
	return photoExts, rawExts, videoExts
}

func skipDir(name string) bool {
	return ignoreDirs[name] || strings.HasPrefix(name, ".")
}

// SkipDir reports whether a directory is excluded from the library. It is the
// single rule the scanner uses, exported so directory listings shown in the UI
// (upload folder picker, mounts) hide the same folders the scan ignores.
func SkipDir(name string) bool {
	return skipDir(name)
}

func skipFile(name string) bool {
	return ignoreNames[name] || strings.HasPrefix(name, ".")
}

// ExtOf returns the lowercase extension without a leading dot (media.ext_of).
func ExtOf(name string) string {
	return strings.ToLower(strings.TrimPrefix(filepath.Ext(name), "."))
}

// KindOf maps an extension to photo / raw / video / other (media.kind_of).
func KindOf(name string) string {
	ext := ExtOf(name)
	switch {
	case videoExts[ext]:
		return "video"
	case rawExts[ext]:
		return "raw"
	case photoExts[ext]:
		return "photo"
	default:
		return "other"
	}
}

// Scan walks libraryRoot read-only, skipping the download mount to avoid loops.
// It returns all in-scope assets sorted by (mount, dir, name) for I/O locality.
func Scan(ctx context.Context, libraryRoot, skipMount string, includeVideo bool) ([]Asset, error) {
	return ScanWithProgress(ctx, libraryRoot, skipMount, includeVideo, nil)
}

// ScanWithProgress walks libraryRoot read-only and streams discovered file counts via onFound.
func ScanWithProgress(ctx context.Context, libraryRoot, skipMount string, includeVideo bool, onFound func(int64)) ([]Asset, error) {
	entries, err := os.ReadDir(libraryRoot)
	if err != nil {
		return nil, fmt.Errorf("读取图库根目录: %w", err)
	}
	var mounts []string
	for _, entry := range entries {
		if !entry.IsDir() || skipDir(entry.Name()) {
			continue
		}
		if skipMount != "" && filepath.Clean(entry.Name()) == filepath.Clean(skipMount) {
			continue
		}
		mounts = append(mounts, entry.Name())
	}
	if len(mounts) == 0 {
		if onFound != nil {
			onFound(0)
		}
		return []Asset{}, nil
	}

	perMount := make([][]Asset, len(mounts))
	errs := make([]error, len(mounts))
	var found atomic.Int64
	var emitMu sync.Mutex

	workers := len(mounts)
	if workers > 4 {
		workers = 4
	}
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for idx, mount := range mounts {
		wg.Add(1)
		go func(i int, m string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				errs[i] = ctx.Err()
				return
			}
			defer func() { <-sem }()
			mountRoot := filepath.Join(libraryRoot, m)
			local := make([]Asset, 0, 4096)
			walkErr := filepath.WalkDir(mountRoot, func(path string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					return nil // unreadable subtree: skip, never modify
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if d.IsDir() {
					if skipDir(d.Name()) && path != mountRoot {
						return filepath.SkipDir
					}
					return nil
				}
				if skipFile(d.Name()) {
					return nil
				}
				kind := KindOf(d.Name())
				if kind == "other" || (kind == "video" && !includeVideo) {
					return nil
				}
				info, err := d.Info()
				if err != nil || !info.Mode().IsRegular() {
					return nil
				}
				rel, err := filepath.Rel(libraryRoot, path)
				if err != nil {
					return nil
				}
				dir := filepath.Dir(rel)
				if dir == "." {
					dir = ""
				}
				local = append(local, Asset{
					Rel: filepath.ToSlash(rel), Dir: filepath.ToSlash(dir), Name: d.Name(),
					Ext: ExtOf(d.Name()), Kind: kind,
					Size: info.Size(), MTimeNS: info.ModTime().UnixNano(),
					Status: "pending", Reason: "new", Source: "synology",
				})
				if onFound != nil {
					if n := found.Add(1); n%50 == 0 {
						emitMu.Lock()
						onFound(n)
						emitMu.Unlock()
					}
				}
				return nil
			})
			perMount[i] = local
			if walkErr != nil {
				errs[i] = walkErr
			}
		}(idx, mount)
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, werr := range errs {
		if werr != nil {
			return nil, werr
		}
	}

	totalLen := 0
	for _, list := range perMount {
		totalLen += len(list)
	}
	out := make([]Asset, 0, totalLen)
	for _, list := range perMount {
		out = append(out, list...)
	}
	if onFound != nil {
		onFound(int64(len(out)))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Dir != out[j].Dir {
			return out[i].Dir < out[j].Dir
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// HashResult is emitted for every file that needs (re)hashing.
type HashResult struct {
	Rel  string
	SHA1 string
	Size int64
	Err  error
}

var bufferPool = sync.Pool{New: func() any {
	b := make([]byte, 4*1024*1024)
	return &b
}}

func hashFile(ctx context.Context, path string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	fadviseSequential(f)
	bp := bufferPool.Get().(*[]byte)
	defer bufferPool.Put(bp)
	buf := *bp
	h := sha1.New()
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, rerr := f.Read(buf)
		if n > 0 {
			_, _ = h.Write(buf[:n])
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return "", rerr
		}
	}
	fadviseDontNeed(f)
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

// Hash computes SHA1 for the given paths with a worker pool, signaling disk saturation.
func Hash(ctx context.Context, paths []string, workers int) <-chan HashResult {
	if workers <= 0 {
		workers = runtime.NumCPU()
		if workers > 4 {
			workers = 4
		}
	}
	out := make(chan HashResult, workers*4)
	jobs := make(chan string, workers*4)
	var wg sync.WaitGroup
	worker := func() {
		defer wg.Done()
		for path := range jobs {
			if ctx.Err() != nil {
				return
			}
			sum, err := hashFile(ctx, path)
			if errors.Is(err, context.Canceled) || ctx.Err() != nil {
				return
			}
			select {
			case out <- HashResult{Rel: path, SHA1: sum, Err: err}:
			case <-ctx.Done():
				return
			}
		}
	}
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go worker()
	}
	go func() {
		defer close(jobs)
		for _, p := range paths {
			select {
			case jobs <- p:
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() {
		wg.Wait()
		close(out)
	}()
	return out
}

// HashAssets hashes files under libraryRoot with 4 default workers (friendly to NAS HDDs).
func HashAssets(ctx context.Context, libraryRoot string, assets []Asset, workers int) <-chan HashResult {
	type job struct{ rel, path string }
	if workers <= 0 {
		workers = runtime.NumCPU()
		if workers > 4 {
			workers = 4
		}
	}
	out := make(chan HashResult, workers*4)
	jobs := make(chan job, workers*4)
	var wg sync.WaitGroup
	worker := func() {
		defer wg.Done()
		for j := range jobs {
			if ctx.Err() != nil {
				return
			}
			sum, err := hashFile(ctx, j.path)
			if errors.Is(err, context.Canceled) || ctx.Err() != nil {
				return
			}
			select {
			case out <- HashResult{Rel: j.rel, SHA1: sum, Err: err}:
			case <-ctx.Done():
				return
			}
		}
	}
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go worker()
	}
	go func() {
		defer close(jobs)
		for _, a := range assets {
			select {
			case jobs <- job{rel: a.Rel, path: filepath.Join(libraryRoot, filepath.FromSlash(a.Rel))}:
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() {
		wg.Wait()
		close(out)
	}()
	return out
}

// BatchUpsert collects hash results in memory first and only opens a SQLite
// write transaction to commit each completed batch, so slow disk I/O NEVER
// holds the single writer connection open and blocks web requests.
func BatchUpsert(writer *sql.DB, results <-chan HashResult, batchSize int, assets map[string]Asset, onProgress func(HashResult)) (int, error) {
	if batchSize <= 0 {
		batchSize = 200
	}
	total := 0
	buf := make([]HashResult, 0, batchSize)
	flush := func() error {
		if len(buf) == 0 {
			return nil
		}
		tx, err := writer.Begin()
		if err != nil {
			return err
		}
		stmt, err := tx.Prepare("INSERT INTO assets (rel, dir, name, ext, kind, size, mtime_ns, sha1, hash, status, reason, source, first_seen_at, updated_at) " +
			"VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(rel) DO UPDATE SET sha1=excluded.sha1, hash=excluded.hash, size=excluded.size, mtime_ns=excluded.mtime_ns, updated_at=excluded.updated_at")
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		stamp := time.Now().UTC().Format(time.RFC3339)
		for _, r := range buf {
			a := assets[r.Rel]
			if _, err := stmt.Exec(a.Rel, a.Dir, a.Name, a.Ext, a.Kind, a.Size, a.MTimeNS, r.SHA1, r.SHA1, "pending", "new", "synology", stamp, stamp); err != nil {
				_ = stmt.Close()
				_ = tx.Rollback()
				return err
			}
		}
		_ = stmt.Close()
		if err := tx.Commit(); err != nil {
			return err
		}
		total += len(buf)
		buf = buf[:0]
		return nil
	}

	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case r, ok := <-results:
			if !ok {
				return total, flush()
			}
			if r.Err != nil {
				continue
			}
			if onProgress != nil {
				onProgress(r)
			}
			buf = append(buf, r)
			if len(buf) >= batchSize {
				if err := flush(); err != nil {
					return total, err
				}
			}
		case <-ticker.C:
			if len(buf) > 0 {
				if err := flush(); err != nil {
					return total, err
				}
			}
		}
	}
}

// ExistingMeta holds lightweight state read from assets before hashing.
type ExistingMeta struct {
	Size      int64
	MTimeNS   int64
	HasSHA1   bool
	DeletedAt string
	Source    string
}

// LoadExistingMeta loads rel -> metadata from assets for change detection.
func LoadExistingMeta(ctx context.Context, reader *sql.DB) (map[string]ExistingMeta, error) {
	rows, err := reader.QueryContext(ctx,
		"SELECT rel, size, mtime_ns, COALESCE(sha1,''), COALESCE(deleted_at,''), COALESCE(source,'synology') FROM assets")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]ExistingMeta{}
	for rows.Next() {
		var rel, sha1Val, delAt, src string
		var m ExistingMeta
		if err := rows.Scan(&rel, &m.Size, &m.MTimeNS, &sha1Val, &delAt, &src); err == nil {
			m.HasSHA1 = sha1Val != ""
			m.DeletedAt = delAt
			m.Source = src
			out[rel] = m
		}
	}
	return out, rows.Err()
}

// SyncStats summarizes row mutations applied by SyncScannedRowsDetailed.
type SyncStats struct {
	New      int
	Modified int
	Restored int
	Deleted  int
}

// SyncScannedRows ensures every scanned disk file exists in assets and detects
// modified files (resetting sha1/status when size or mtime changes), while
// soft-deleting assets missing from non-empty mounts. It returns the list of
// assets that need SHA1 computation and the count of soft-deleted assets.
func SyncScannedRows(ctx context.Context, writer, reader *sql.DB, scanned []Asset, downloadMount string) ([]Asset, int, error) {
	needHash, stats, err := SyncScannedRowsDetailed(ctx, writer, reader, scanned, downloadMount)
	return needHash, stats.Deleted, err
}

// SyncScannedRowsDetailed performs SyncScannedRows and returns detailed change counts.
func SyncScannedRowsDetailed(ctx context.Context, writer, reader *sql.DB, scanned []Asset, downloadMount string) ([]Asset, SyncStats, error) {
	var zero SyncStats
	existing, err := LoadExistingMeta(ctx, reader)
	if err != nil {
		return nil, zero, err
	}
	stamp := time.Now().UTC().Format(time.RFC3339)
	scannedMap := make(map[string]bool, len(scanned))
	mountsWithFiles := map[string]bool{}
	var needHash []Asset
	var newRows, modifiedRows, syncMTimeRows, restoreRows []Asset

	for _, a := range scanned {
		scannedMap[a.Rel] = true
		mount := a.Rel
		if idx := strings.Index(mount, "/"); idx > 0 {
			mount = mount[:idx]
		}
		mountsWithFiles[mount] = true

		cur, ok := existing[a.Rel]
		if !ok {
			newRows = append(newRows, a)
			needHash = append(needHash, a)
			continue
		}
		if cur.Source == "google_download" {
			continue
		}
		if cur.Size != a.Size {
			modifiedRows = append(modifiedRows, a)
			needHash = append(needHash, a)
			continue
		}
		if cur.MTimeNS != a.MTimeNS {
			diff := cur.MTimeNS - a.MTimeNS
			if diff < 0 {
				diff = -diff
			}
			// Python/DSM wrote second-granular mtime_ns (*000000000) or 0. When size
			// and existing SHA1 match within second precision, sync disk mtime_ns
			// without clearing SHA1 or re-hashing tens of thousands of files.
			if cur.HasSHA1 && (cur.MTimeNS == 0 || cur.MTimeNS%1_000_000_000 == 0 || diff <= 2_000_000_000) {
				syncMTimeRows = append(syncMTimeRows, a)
			} else {
				modifiedRows = append(modifiedRows, a)
				needHash = append(needHash, a)
				continue
			}
		}
		if cur.DeletedAt != "" {
			restoreRows = append(restoreRows, a)
		}
		if !cur.HasSHA1 {
			needHash = append(needHash, a)
		}
	}

	// Count missing files before opening write tx so no-op incremental scans skip BeginTx.
	var missing []string
	if len(mountsWithFiles) > 0 {
		for rel, cur := range existing {
			if cur.DeletedAt != "" || cur.Source == "google_download" || scannedMap[rel] {
				continue
			}
			mount := rel
			if idx := strings.Index(mount, "/"); idx > 0 {
				mount = mount[:idx]
			}
			if downloadMount != "" && mount == filepath.Clean(downloadMount) {
				continue
			}
			if mountsWithFiles[mount] {
				missing = append(missing, rel)
			}
		}
	}

	stats := SyncStats{
		New:      len(newRows),
		Modified: len(modifiedRows),
		Restored: len(restoreRows),
	}
	if len(newRows) == 0 && len(syncMTimeRows) == 0 && len(modifiedRows) == 0 && len(restoreRows) == 0 && len(missing) == 0 {
		return needHash, stats, nil
	}

	// Write inserts, modified resets, mtime syncs, restores, and soft-deletes in one tx.
	tx, err := writer.BeginTx(ctx, nil)
	if err != nil {
		return nil, zero, err
	}
	if len(newRows) > 0 {
		stmt, err := tx.PrepareContext(ctx,
			"INSERT INTO assets (rel, dir, name, ext, kind, size, mtime_ns, status, reason, source, first_seen_at, updated_at) "+
				"VALUES (?,?,?,?,?,?,?,'pending','new','synology',?,?) "+
				"ON CONFLICT(rel) DO UPDATE SET size=excluded.size, mtime_ns=excluded.mtime_ns, deleted_at=NULL, updated_at=excluded.updated_at")
		if err != nil {
			_ = tx.Rollback()
			return nil, zero, err
		}
		for _, a := range newRows {
			if _, err := stmt.ExecContext(ctx, a.Rel, a.Dir, a.Name, a.Ext, a.Kind, a.Size, a.MTimeNS, stamp, stamp); err != nil {
				_ = stmt.Close()
				_ = tx.Rollback()
				return nil, zero, err
			}
		}
		_ = stmt.Close()
	}
	if len(syncMTimeRows) > 0 {
		stmt, err := tx.PrepareContext(ctx, "UPDATE assets SET mtime_ns=?, deleted_at=NULL, updated_at=? WHERE rel=?")
		if err != nil {
			_ = tx.Rollback()
			return nil, zero, err
		}
		for _, a := range syncMTimeRows {
			if _, err := stmt.ExecContext(ctx, a.MTimeNS, stamp, a.Rel); err != nil {
				_ = stmt.Close()
				_ = tx.Rollback()
				return nil, zero, err
			}
		}
		_ = stmt.Close()
	}
	if len(modifiedRows) > 0 {
		stmt, err := tx.PrepareContext(ctx,
			"UPDATE assets SET size=?, mtime_ns=?, sha1=NULL, hash=NULL, status='pending', reason='modified', deleted_at=NULL, updated_at=? WHERE rel=?")
		if err != nil {
			_ = tx.Rollback()
			return nil, zero, err
		}
		for _, a := range modifiedRows {
			if _, err := stmt.ExecContext(ctx, a.Size, a.MTimeNS, stamp, a.Rel); err != nil {
				_ = stmt.Close()
				_ = tx.Rollback()
				return nil, zero, err
			}
		}
		_ = stmt.Close()
	}
	if len(restoreRows) > 0 {
		stmt, err := tx.PrepareContext(ctx, "UPDATE assets SET deleted_at=NULL, updated_at=? WHERE rel=?")
		if err != nil {
			_ = tx.Rollback()
			return nil, zero, err
		}
		for _, a := range restoreRows {
			if _, err := stmt.ExecContext(ctx, stamp, a.Rel); err != nil {
				_ = stmt.Close()
				_ = tx.Rollback()
				return nil, zero, err
			}
		}
		_ = stmt.Close()
	}
	if len(missing) > 0 {
		stmt, err := tx.PrepareContext(ctx, "UPDATE assets SET deleted_at=?, updated_at=? WHERE rel=?")
		if err != nil {
			_ = tx.Rollback()
			return nil, zero, err
		}
		for _, rel := range missing {
			if _, err := stmt.ExecContext(ctx, stamp, stamp, rel); err == nil {
				stats.Deleted++
			}
		}
		_ = stmt.Close()
	}
	if err := tx.Commit(); err != nil {
		return nil, zero, err
	}
	return needHash, stats, nil
}

// PairLivePhotos pairs same-directory same-stem still photo and short video files.
func PairLivePhotos(ctx context.Context, writer *sql.DB) (int, error) {
	rows, err := writer.QueryContext(ctx,
		"SELECT id, dir, name, ext, COALESCE(live_role,''), COALESCE(live_pair_id,0) FROM assets WHERE deleted_at IS NULL AND source <> 'google_download'")
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	type item struct {
		id      int64
		dir     string
		stem    string
		ext     string
		oldRole string
		oldPair int64
	}
	type stemKey struct{ dir, stem string }
	groups := map[stemKey][]item{}
	for rows.Next() {
		var it item
		var name string
		if err := rows.Scan(&it.id, &it.dir, &name, &it.ext, &it.oldRole, &it.oldPair); err != nil {
			continue
		}
		it.ext = strings.ToLower(strings.TrimPrefix(it.ext, "."))
		it.stem = strings.ToLower(strings.TrimSuffix(name, filepath.Ext(name)))
		groups[stemKey{it.dir, it.stem}] = append(groups[stemKey{it.dir, it.stem}], it)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	_ = rows.Close()

	tx, err := writer.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	stmtSet, err := tx.PrepareContext(ctx, "UPDATE assets SET live_role=?, live_pair_id=? WHERE id=?")
	if err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	stmtClear, err := tx.PrepareContext(ctx, "UPDATE assets SET live_role=NULL, live_pair_id=NULL WHERE id=?")
	if err != nil {
		_ = stmtSet.Close()
		_ = tx.Rollback()
		return 0, err
	}
	pairs := 0
	for _, list := range groups {
		var still, video *item
		for i := range list {
			if liveStillExts[list[i].ext] && still == nil {
				still = &list[i]
			} else if liveVideoExts[list[i].ext] && video == nil {
				video = &list[i]
			}
		}
		if still != nil && video != nil {
			pairs++
			if still.oldRole != "still" || still.oldPair != video.id {
				_, _ = stmtSet.ExecContext(ctx, "still", video.id, still.id)
			}
			if video.oldRole != "video" || video.oldPair != still.id {
				_, _ = stmtSet.ExecContext(ctx, "video", still.id, video.id)
			}
		} else {
			for _, it := range list {
				if it.oldRole != "" || it.oldPair != 0 {
					_, _ = stmtClear.ExecContext(ctx, it.id)
				}
			}
		}
	}
	_ = stmtSet.Close()
	_ = stmtClear.Close()
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return pairs, nil
}

// DedupeLocal marks duplicate local assets sharing the same SHA1 while keeping
// one primary copy (uploaded/remote_duplicate preferred, else lowest ID).
func DedupeLocal(ctx context.Context, writer *sql.DB) (int, error) {
	return DedupeLocalScoped(ctx, writer, nil, nil)
}

// DedupeLocalScoped is DedupeLocal with upload-scope awareness. Files outside
// the upload scope (for example the FromGoogle mount or user-excluded folders)
// never become the "primary" copy of a hash group and never cause an in-scope
// file to be marked as their duplicate; otherwise a real photo could be
// silently dropped from the upload queue.
func DedupeLocalScoped(ctx context.Context, writer *sql.DB, include, exclude []string) (int, error) {
	inScope := func(rel string) bool {
		if len(include) == 0 && len(exclude) == 0 {
			return true
		}
		return paths.InScope(rel, include, exclude)
	}
	rows, err := writer.QueryContext(ctx,
		"SELECT id, rel, sha1, status, COALESCE(dup_of,0) FROM assets WHERE deleted_at IS NULL AND source <> 'google_download' AND sha1 IS NOT NULL AND sha1 != '' ORDER BY id")
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	type row struct {
		id     int64
		rel    string
		sha1   string
		status string
		dupOf  int64
	}
	bySHA := map[string][]row{}
	for rows.Next() {
		var r row
		if rows.Scan(&r.id, &r.rel, &r.sha1, &r.status, &r.dupOf) == nil {
			bySHA[r.sha1] = append(bySHA[r.sha1], r)
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	_ = rows.Close()

	stamp := time.Now().UTC().Format(time.RFC3339)
	tx, err := writer.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	markStmt, err := tx.PrepareContext(ctx, "UPDATE assets SET status='duplicate', dup_of=?, updated_at=? WHERE id=?")
	if err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	restoreStmt, err := tx.PrepareContext(ctx, "UPDATE assets SET status='pending', dup_of=NULL, reason='new', updated_at=? WHERE id=?")
	if err != nil {
		_ = markStmt.Close()
		_ = tx.Rollback()
		return 0, err
	}
	dups := 0
	for _, list := range bySHA {
		if len(list) == 1 {
			if list[0].status == "duplicate" {
				_, _ = restoreStmt.ExecContext(ctx, stamp, list[0].id)
			}
			continue
		}
		primaryIdx := -1
		for i, item := range list {
			if !inScope(item.rel) {
				continue
			}
			if item.status == "uploaded" || item.status == "remote_duplicate" {
				primaryIdx = i
				break
			}
		}
		if primaryIdx < 0 {
			for i, item := range list {
				if inScope(item.rel) {
					primaryIdx = i
					break
				}
			}
		}
		if primaryIdx < 0 {
			// Nothing in scope: leave the group untouched.
			continue
		}
		primaryID := list[primaryIdx].id
		for i, item := range list {
			if i == primaryIdx {
				if item.status == "duplicate" {
					_, _ = restoreStmt.ExecContext(ctx, stamp, item.id)
				}
				continue
			}
			// Out-of-scope copies are left alone: they are not uploaded anyway.
			if !inScope(item.rel) {
				continue
			}
			if item.status == "uploaded" || item.status == "remote_duplicate" || item.status == "ignored" {
				continue
			}
			dups++
			if item.status != "duplicate" || item.dupOf != primaryID {
				_, _ = markStmt.ExecContext(ctx, primaryID, stamp, item.id)
			}
		}
	}
	_ = markStmt.Close()
	_ = restoreStmt.Close()
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return dups, nil
}
