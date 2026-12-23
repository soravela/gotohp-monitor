// Package gphotos ingests Google Photos remote index via the two sanctioned
// compatibility paths from the v2.0 design: a local JSON index (Takeout/export)
// or GPMC_COMMAND external provider. Both feed the same batch committer and
// persist a state_token checkpoint so subsequent syncs are incremental.
package gphotos

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gotohp-monitor/internal/config"
	"gotohp-monitor/internal/hub"
	"gotohp-monitor/internal/store"
)

type RemoteItem struct {
	MediaKey    string `json:"media_key"`
	Sha1        string `json:"sha1"`
	Filename    string `json:"filename"`
	Size        int64  `json:"size"`
	TakenAt     int64  `json:"taken_at"`
	MimeType    string `json:"mime_type"`
	IsLive      bool   `json:"is_live"`
	LivePairKey string `json:"live_pair_key"`
	Album       string `json:"remote_album"`
	URL         string `json:"url"`
}

type Client struct {
	env    config.Env
	writer *sql.DB
	reader *sql.DB
	hub    *hub.Hub
	http   *http.Client
	gpmc   *GpmcProvider
	store  *store.Store

	// syncMu serialises remote index refreshes. Three HTTP handlers can
	// trigger a sync at once (gphotos/sync, download/refresh-index,
	// pipeline/sync?scope=remote); without this guard two Python gpmc
	// processes would write the same cache database concurrently and
	// corrupt it (Python v1.2 guards the same way with LOCK).
	syncMu sync.Mutex
	// lastStamp makes successive sync stamps strictly increasing.
	stampMu   sync.Mutex
	lastStamp time.Time
	// syncing is true while Sync owns syncMu (including the gpmc subprocess).
	// Unlike the hub progress flag it is not cleared early by a cancel request,
	// so waiters can rely on it to know when the subprocess has really exited.
	syncing atomic.Bool
}

func New(env config.Env, writer, reader *sql.DB, h *hub.Hub) *Client {
	return &Client{env: env, writer: writer, reader: reader, hub: h}
}

// Syncing reports whether a remote index sync is currently running.
func (c *Client) Syncing() bool { return c.syncing.Load() }

// NewWithKey builds a client that can also reach the Google cloud index
// through the Python gpmc component.
func NewWithKey(env config.Env, writer, reader *sql.DB, h *hub.Hub, key []byte) *Client {
	c := New(env, writer, reader, h)
	c.gpmc = NewGpmcProvider(env, key, h)
	return c
}

// SetGpmcProvider attaches the Python gpmc component (nil disables it).
func (c *Client) SetGpmcProvider(p *GpmcProvider) { c.gpmc = p }

// Gpmc returns the attached gpmc component (nil when absent).
func (c *Client) Gpmc() *GpmcProvider { return c.gpmc }

// SetGpmcStore gives the gpmc component access to the settings store, so it
// can read the (encrypted) proxy setting and the cloud index path.
func (c *Client) SetGpmcStore(s *store.Store) {
	c.store = s
	if c.gpmc != nil {
		c.gpmc.SetStore(s)
	}
}

// indexFile returns the offline cloud index path in use: the user-provided
// path when one is saved, otherwise the environment default. A user path is
// only honoured inside the data directory so the setting cannot be used to
// make the server read an arbitrary file.
func (c *Client) IndexFile(ctx context.Context) string {
	if c.store != nil {
		if all, err := c.store.All(ctx); err == nil {
			if v := strings.TrimSpace(stringOf(all["remote_index_path"])); v != "" {
				if resolved, ok := SafeIndexPath(c.env.DataDir, v); ok {
					return resolved
				}
			}
		}
	}
	return c.env.RemoteIndexFile
}

// stringOf returns v as a non-empty string, or "".
func stringOf(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case fmt.Stringer:
		return strings.TrimSpace(x.String())
	}
	return ""
}

// SafeIndexPath resolves p under root, rejecting escapes and symlinks.
func SafeIndexPath(root, p string) (string, bool) {
	if root == "" || p == "" {
		return "", false
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(root, "import", p)
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", false
	}
	// Compare real paths: the data directory (and on macOS even a temp dir)
	// is commonly a symlink, so a plain string prefix check is unreliable.
	rootReal, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", false
	}
	candReal, err := filepath.EvalSymlinks(abs)
	if err != nil {
		// The file may not exist yet; resolve the closest existing parent so
		// a symlinked parent still cannot lead outside the data directory.
		dir := abs
		for {
			parent := filepath.Dir(dir)
			if parent == dir {
				return "", false
			}
			if pr, perr := filepath.EvalSymlinks(parent); perr == nil {
				candReal = filepath.Join(pr, filepath.Base(abs))
				break
			}
			dir = parent
		}
	}
	if candReal != rootReal && !strings.HasPrefix(candReal, rootReal+string(filepath.Separator)) {
		return "", false
	}
	return abs, true
}

// ProviderName reports which cloud index source is in use.
func (c *Client) ProviderName() string {
	if c.gpmc != nil && c.gpmc.Available() {
		return c.gpmc.Name()
	}
	if c.env.RemoteIndexFile != "" {
		return "go-json-index"
	}
	if len(c.env.GpmcCommand) > 0 {
		return "gpmc"
	}
	return ""
}

// Sync performs an incremental remote index refresh. It reports progress via hub.
// Concurrent calls are serialised: the second caller blocks until the first
// refresh finishes (a second Python gpmc process would race on the cache db).
func (c *Client) Sync(ctx context.Context) (written int, err error) {
	return c.SyncWithOptions(ctx, true)
}

// SyncWithOptions refreshes the remote index. strictReconcile=false skips the
// loose filename+size reconciliation, used by 409 verification to avoid false
// positives during upload.
func (c *Client) SyncWithOptions(ctx context.Context, strictReconcile bool) (written int, err error) {
	c.syncMu.Lock()
	defer c.syncMu.Unlock()
	if err := ctx.Err(); err != nil {
		c.hub.SetProgress(hub.Progress{Kind: "remote", Phase: "idle", Running: false})
		return 0, err
	}
	startedAt := time.Now().UTC().Format(time.RFC3339)
	c.syncing.Store(true)
	defer c.syncing.Store(false)
	completed := false
	defer func() {
		if !completed {
			if ctx.Err() != nil || errors.Is(err, context.Canceled) {
				c.hub.SetProgress(hub.Progress{Kind: "remote", Phase: "idle", Running: false, StartedAt: startedAt})
				return
			}
			msg := "云端同步异常中止"
			if err != nil {
				msg = err.Error()
			}
			c.hub.SetProgress(hub.Progress{Kind: "remote", Phase: "error", Running: false, StartedAt: startedAt, Error: msg})
		}
	}()
	setProg := func(p hub.Progress) {
		if ctx.Err() == nil {
			c.hub.SetProgress(p)
		}
	}
	setProg(hub.Progress{Kind: "remote", Phase: "loading", Running: true, StartedAt: startedAt, Cancelable: true})
	items, err := c.loadItems(ctx)
	if err != nil {
		return 0, err
	}
	if err = ctx.Err(); err != nil {
		return 0, err
	}
	total := int64(len(items))
	setProg(hub.Progress{Kind: "remote", Phase: "writing", Running: true, Total: total, StartedAt: startedAt, Cancelable: true})
	checkpoint, cpErr := c.checkpoint(ctx)
	if cpErr != nil {
		checkpoint = ""
	}
	newest := checkpoint
	prevTotal := 0
	_ = c.reader.QueryRowContext(ctx, "SELECT COUNT(*) FROM remote_assets").Scan(&prevTotal)
	// One refresh = one stamp, strictly increasing even for two syncs in the
	// same second (a repeated stamp would make the stale cleanup a no-op).
	stamp := c.nextSyncStamp()
	writeStarted := time.Now()
	for i := 0; i < len(items); i += 500 {
		if err = ctx.Err(); err != nil {
			return written, err
		}
		end := i + 500
		if end > len(items) {
			end = len(items)
		}
		var tx *sql.Tx
		tx, err = c.writer.BeginTx(ctx, nil)
		if err != nil {
			return written, err
		}
		var stmt *sql.Stmt
		stmt, err = tx.PrepareContext(ctx, "INSERT INTO remote_assets (media_key, account, sha1, filename, size, taken_at, mime_type, is_live, live_pair_key, remote_album, url, download_status, synced_at) VALUES (?,?,NULLIF(?,''),?,?,NULLIF(?,0),?,?,?,?,?,'pending',?) ON CONFLICT(media_key) DO UPDATE SET sha1=excluded.sha1, filename=excluded.filename, size=excluded.size, taken_at=excluded.taken_at, mime_type=excluded.mime_type, is_live=excluded.is_live, live_pair_key=excluded.live_pair_key, remote_album=excluded.remote_album, url=excluded.url, synced_at=excluded.synced_at")
		if err != nil {
			_ = tx.Rollback()
			return written, err
		}
		for _, it := range items[i:end] {
			if err = ctx.Err(); err != nil {
				_ = stmt.Close()
				_ = tx.Rollback()
				return written, err
			}
			if it.MediaKey == "" {
				continue
			}
			live := 0
			if it.IsLive {
				live = 1
			}
			if _, err = stmt.ExecContext(ctx, it.MediaKey, "", it.Sha1, it.Filename, it.Size, it.TakenAt, it.MimeType, live, it.LivePairKey, it.Album, it.URL, stamp); err != nil {
				_ = stmt.Close()
				_ = tx.Rollback()
				return written, err
			}
			written++
			if it.MediaKey > newest {
				newest = it.MediaKey
			}
		}
		_ = stmt.Close()
		if err = ctx.Err(); err != nil {
			_ = tx.Rollback()
			return written, err
		}
		if err = tx.Commit(); err != nil {
			return written, err
		}
		writeETA := 0.0
		if elapsed := time.Since(writeStarted).Seconds(); elapsed > 0.5 && int64(written) < total {
			writeETA = float64(total-int64(written)) / (float64(written) / elapsed)
		}
		setProg(hub.Progress{Kind: "remote", Phase: "writing", Running: true, Done: int64(written), Total: total, ETASec: writeETA, StartedAt: startedAt, Cancelable: true})
	}
	if err = ctx.Err(); err != nil {
		return written, err
	}
	_, _ = c.writer.ExecContext(ctx,
		"INSERT INTO remote_sync_state (key,value,updated_at) VALUES ('gphotos_media_key',?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at",
		newest, stamp)
	// Purge rows Google deleted and restore their local assets.
	if err = ctx.Err(); err != nil {
		return written, err
	}
	if prevTotal > 0 && stamp != "" {
		minSafe := 1
		if prevTotal > 20 {
			minSafe = prevTotal / 2
		}
		if written >= minSafe {
			if _, _, err = c.cleanupStaleAndRestore(ctx, stamp); err != nil {
				return written, err
			}
		}
	}
	if err = ctx.Err(); err != nil {
		return written, err
	}
	// Reconcile against the local library: without it every photo that is
	// already on disk stays "pending" and gets downloaded again.
	setProg(hub.Progress{Kind: "remote", Phase: "writing", Running: true, Done: total, Total: total, StartedAt: startedAt, Cancelable: true})
	if strictReconcile {
		if _, err = c.Reconcile(ctx); err != nil {
			return written, err
		}
	} else if _, err = c.ReconcileStrict(ctx); err != nil {
		return written, err
	}
	if err = ctx.Err(); err != nil {
		return written, err
	}
	completed = true
	c.hub.SetProgress(hub.Progress{Kind: "remote", Phase: "done", Running: false, Done: total, Total: total, StartedAt: startedAt, FinishedAt: time.Now().UTC().Format(time.RFC3339)})
	return written, nil
}

// nextSyncStamp returns a strictly increasing stamp for one refresh. Two
// syncs inside the same second would otherwise share a stamp and the stale
// cleanup ("older than stamp") would silently skip deleted cloud items.
func (c *Client) nextSyncStamp() string {
	now := time.Now().UTC()
	c.stampMu.Lock()
	if !now.After(c.lastStamp) {
		now = c.lastStamp.Add(time.Millisecond)
	}
	c.lastStamp = now
	c.stampMu.Unlock()
	return now.Format(time.RFC3339Nano)
}

func (c *Client) checkpoint(ctx context.Context) (string, error) {
	var value string
	err := c.reader.QueryRowContext(ctx, "SELECT value FROM remote_sync_state WHERE key='gphotos_media_key'").Scan(&value)
	return value, err
}

func (c *Client) loadItems(ctx context.Context) ([]RemoteItem, error) {
	// Path 0: the Python gpmc component (the live Google Photos index).
	if c.gpmc != nil && c.gpmc.Available() {
		items, err := c.gpmc.Items(ctx)
		if err == nil {
			return items, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Fall through to the offline sources: a JSON export or an external
		// command still gives a usable index.
		if c.IndexFile(ctx) == "" && len(c.env.GpmcCommand) == 0 {
			return nil, err
		}
	}
	// Path 1: JSON index file (fastest, fully Go-native).
	path := c.IndexFile(ctx)
	if path != "" {
		if data, err := os.ReadFile(path); err == nil {
			var items []RemoteItem
			if err := json.Unmarshal(data, &items); err == nil && len(items) > 0 {
				return items, nil
			}
			// Also accept {"items":[...]} and {"media":[...]} shapes.
			var wrapper map[string]json.RawMessage
			if err := json.Unmarshal(data, &wrapper); err == nil {
				for _, key := range []string{"items", "media", "photos", "results"} {
					if raw, ok := wrapper[key]; ok {
						if err := json.Unmarshal(raw, &items); err == nil {
							return items, nil
						}
					}
				}
			}
		}
	}
	// Path 2: sanctioned GPMC_COMMAND fallback (`<cmd> list --json`).
	if len(c.env.GpmcCommand) == 0 {
		return nil, errors.New("Google 索引需要 REMOTE_INDEX_FILE（JSON）或 GPMC_COMMAND 外部命令；原生 protobuf 客户端可在 Phase 2b 按 vendor 协议接入")
	}
	args := append(append([]string{}, c.env.GpmcCommand[1:]...), "list", "--json")
	cmd := exec.CommandContext(ctx, c.env.GpmcCommand[0], args...)
	cmd.Env = append(os.Environ(), "GPMC_CONFIG="+c.env.GpmcConfig)
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("GPMC_COMMAND 执行失败: %w", err)
	}
	var items []RemoteItem
	if err := json.Unmarshal(out, &items); err != nil {
		var wrapper struct {
			Items []RemoteItem `json:"items"`
		}
		if err2 := json.Unmarshal(out, &wrapper); err2 != nil {
			return nil, fmt.Errorf("GPMC_COMMAND 输出不是可识别的 JSON: %w", err)
		}
		items = wrapper.Items
	}
	return items, nil
}

// Count returns the remote asset count from DB (memory-cheap indexed read).
// httpClient returns the shared HTTP client (proxy aware).
func (c *Client) httpClient() *http.Client {
	if c.http != nil {
		return c.http
	}
	return http.DefaultClient
}

func (c *Client) Count(ctx context.Context) int {
	var n int
	_ = c.reader.QueryRowContext(ctx, "SELECT COUNT(*) FROM remote_assets").Scan(&n)
	return n
}

// LastSync returns the RFC3339 timestamp of the last completed remote index sync.
func (c *Client) LastSync(ctx context.Context) string {
	var updatedAt string
	if err := c.reader.QueryRowContext(ctx, "SELECT updated_at FROM remote_sync_state WHERE key='gphotos_media_key'").Scan(&updatedAt); err == nil && strings.TrimSpace(updatedAt) != "" {
		return normalizeTS(updatedAt)
	}
	var maxSynced sql.NullString
	if err := c.reader.QueryRowContext(ctx, "SELECT MAX(synced_at) FROM remote_assets").Scan(&maxSynced); err == nil && maxSynced.Valid && strings.TrimSpace(maxSynced.String) != "" {
		return normalizeTS(maxSynced.String)
	}
	return ""
}

func normalizeTS(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if len(raw) == 19 && raw[10] == ' ' {
		if t, err := time.ParseInLocation("2006-01-02 15:04:05", raw, time.UTC); err == nil {
			return t.UTC().Format(time.RFC3339)
		}
	}
	return raw
}

// FetchThumbnail fetches a Google Photos thumbnail for a media key: stored URL
// first, then gpmc Python component (cached by caller's disk LRU).
func (c *Client) FetchThumbnail(ctx context.Context, mediaKey, size string) ([]byte, error) {
	var url string
	_ = c.reader.QueryRowContext(ctx, "SELECT COALESCE(url,'') FROM remote_assets WHERE media_key=?", mediaKey).Scan(&url)
	if url == "" {
		if c.gpmc != nil && c.gpmc.Available() {
			return c.gpmc.FetchThumbnail(ctx, mediaKey, size)
		}
		return nil, errors.New("云端项没有可用的预览来源，请先刷新 Google 索引")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("缩略图 HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 16<<20))
}
