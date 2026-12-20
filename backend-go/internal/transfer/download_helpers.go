package transfer

import (
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const urlCacheTTL = 20 * time.Minute

type cachedURL struct {
	url       string
	fetchedAt time.Time
}

// downloadContext carries the frozen settings of one download run, mirroring
// how the Python downloader snapshots the store at start.
type downloadContext struct {
	album     string
	dateFrom  string
	dateTo    string
	window    string
	layout    string
	verify    bool
	minFreeGB int
	threads   int
	proxy     string
	http      *http.Client
	urlOf     func(ctx context.Context, mediaKey string) (string, error)
	urlMu     sync.Mutex
	urlCache  map[string]cachedURL
}

func (dc *downloadContext) getCachedURL(mediaKey string) string {
	if dc == nil || mediaKey == "" {
		return ""
	}
	dc.urlMu.Lock()
	defer dc.urlMu.Unlock()
	if dc.urlCache == nil {
		return ""
	}
	entry, ok := dc.urlCache[mediaKey]
	if !ok || entry.url == "" || time.Since(entry.fetchedAt) > urlCacheTTL {
		if ok {
			delete(dc.urlCache, mediaKey)
		}
		return ""
	}
	return entry.url
}

func (dc *downloadContext) putCachedURLs(urls map[string]string) {
	if dc == nil || len(urls) == 0 {
		return
	}
	now := time.Now()
	dc.urlMu.Lock()
	if dc.urlCache == nil {
		dc.urlCache = make(map[string]cachedURL, len(urls))
	}
	for k, u := range urls {
		if k != "" && u != "" {
			dc.urlCache[k] = cachedURL{url: u, fetchedAt: now}
		}
	}
	dc.urlMu.Unlock()
}

func (dc *downloadContext) invalidateURL(mediaKey string) {
	if dc == nil || mediaKey == "" {
		return
	}
	dc.urlMu.Lock()
	delete(dc.urlCache, mediaKey)
	dc.urlMu.Unlock()
}

func proxyHTTPClient(proxyURL string, fallback *http.Client) *http.Client {
	proxyURL = strings.TrimSpace(proxyURL)
	if proxyURL == "" {
		return fallback
	}
	u, err := url.Parse(proxyURL)
	if err != nil {
		return fallback
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = http.ProxyURL(u)
	return &http.Client{Transport: tr, Timeout: 10 * time.Minute}
}

// candidates returns the pending/failed remote items, honouring the
// album / date filters (Python gphotos_remote.candidates).
func (d *Downloader) candidates(ctx context.Context, dc *downloadContext, onlyFailed bool, limit int) []remoteItem {
	status := "download_status IN ('pending','failed')"
	if onlyFailed {
		status = "download_status = 'failed'"
	}
	clauses := []string{status, "filename IS NOT NULL"}
	args := []any{}
	if dc.album != "" {
		clauses = append(clauses, "remote_album = ?")
		args = append(args, dc.album)
	}
	if dc.dateFrom != "" {
		if t, ok := dayStart(dc.dateFrom); ok {
			clauses = append(clauses, "taken_at IS NOT NULL AND taken_at >= ?")
			args = append(args, t)
		}
	}
	if dc.dateTo != "" {
		if t, ok := dayEnd(dc.dateTo); ok {
			clauses = append(clauses, "taken_at IS NOT NULL AND taken_at < ?")
			args = append(args, t)
		}
	}
	query := "SELECT media_key, COALESCE(filename,''), COALESCE(size,0), COALESCE(url,''), COALESCE(sha1,''), " +
		"COALESCE(taken_at,0), COALESCE(remote_album,'') FROM remote_assets WHERE " +
		strings.Join(clauses, " AND ") + " ORDER BY taken_at, media_key"
	if limit > 0 {
		query += fmt.Sprintf(" LIMIT %d", limit)
	}
	rows, err := d.reader.QueryContext(ctx, query, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := []remoteItem{}
	for rows.Next() {
		var it remoteItem
		if err := rows.Scan(&it.mediaKey, &it.filename, &it.size, &it.url, &it.sha1, &it.takenAt, &it.album); err == nil {
			out = append(out, it)
		}
	}
	return out
}

// FilteredCounts returns (pending, failed) counts matching the configured album and date range filters.
func (d *Downloader) FilteredCounts(ctx context.Context, album, dateFrom, dateTo string) (pending int, failed int) {
	dc := &downloadContext{album: album, dateFrom: dateFrom, dateTo: dateTo}
	build := func(status string) (string, []any) {
		clauses := []string{"download_status = ?", "filename IS NOT NULL"}
		args := []any{status}
		if dc.album != "" {
			clauses = append(clauses, "remote_album = ?")
			args = append(args, dc.album)
		}
		if dc.dateFrom != "" {
			if t, ok := dayStart(dc.dateFrom); ok {
				clauses = append(clauses, "taken_at IS NOT NULL AND taken_at >= ?")
				args = append(args, t)
			}
		}
		if dc.dateTo != "" {
			if t, ok := dayEnd(dc.dateTo); ok {
				clauses = append(clauses, "taken_at IS NOT NULL AND taken_at < ?")
				args = append(args, t)
			}
		}
		return "SELECT COUNT(*) FROM remote_assets WHERE " + strings.Join(clauses, " AND "), args
	}
	q1, a1 := build("pending")
	_ = d.reader.QueryRowContext(ctx, q1, a1...).Scan(&pending)
	q2, a2 := build("failed")
	_ = d.reader.QueryRowContext(ctx, q2, a2...).Scan(&failed)
	return pending, failed
}

// dayStart resolves a YYYY-MM-DD date to the epoch seconds of that day's
// start in the local timezone (Python _day_start).
func dayStart(date string) (int64, bool) {
	t, err := time.ParseInLocation("2006-01-02", date, time.Local)
	if err != nil {
		return 0, false
	}
	return t.Unix(), true
}

// dayEnd resolves a YYYY-MM-DD date to the epoch seconds just after that day.
func dayEnd(date string) (int64, bool) {
	t, err := time.ParseInLocation("2006-01-02", date, time.Local)
	if err != nil {
		return 0, false
	}
	return t.AddDate(0, 0, 1).Unix(), true
}

// inWindow reports whether the current local time is inside the download
// window (e.g. "01:00-07:00"). An empty window means "no restriction".
func inWindow(window string, now time.Time) bool {
	window = strings.TrimSpace(window)
	if window == "" || !strings.Contains(window, "-") {
		return true
	}
	parts := strings.SplitN(window, "-", 2)
	start, err1 := parseClock(parts[0])
	end, err2 := parseClock(parts[1])
	if err1 != nil || err2 != nil {
		return true
	}
	minutes := now.Hour()*60 + now.Minute()
	if start <= end {
		return minutes >= start && minutes < end
	}
	// A window crossing midnight (22:00-06:00) matches on both sides.
	return minutes >= start || minutes < end
}

func parseClock(text string) (int, error) {
	text = strings.TrimSpace(text)
	var h, m int
	if _, err := fmt.Sscanf(text, "%d:%d", &h, &m); err != nil {
		return 0, err
	}
	if h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, fmt.Errorf("时间不合法: %s", text)
	}
	return h*60 + m, nil
}

// diskFreeBytes reports the free space of the download target filesystem.
func diskFreeBytes(dir string) (free int64, ok bool) {
	st, err := statfs(dir)
	if err != nil {
		if os.IsNotExist(err) {
			// The directory is created on demand; measure the parent instead.
			parent := filepath.Dir(dir)
			if parent == dir {
				return 0, false
			}
			return diskFreeBytes(parent)
		}
		return 0, false
	}
	return st, true
}

// spaceBlock mirrors Python _space_block: refuse to download when the free
// space would drop below the configured protection threshold.
func (dc *downloadContext) spaceBlock(downloadDir string, needBytes int64) string {
	if dc.minFreeGB <= 0 {
		return ""
	}
	free, ok := diskFreeBytes(downloadDir)
	if !ok {
		return ""
	}
	threshold := int64(dc.minFreeGB) << 30
	if free-needBytes < threshold {
		return fmt.Sprintf("目标磁盘剩余空间不足（当前 %s，低于保护阈值 %d GB）", humanBytes(free), dc.minFreeGB)
	}
	return ""
}

// targetPath computes where a downloaded file lands, honouring the ym / album /
// flat layout (Python Downloader._target).
func (dc *downloadContext) targetPath(it remoteItem, digest string, downloadDir, mount string) (rel string, target string) {
	name := safeName(it.filename)
	stem, suffix := splitExt(name)
	folder := ""
	switch dc.layout {
	case "flat":
		folder = ""
	case "album":
		if raw := strings.TrimSpace(it.album); raw != "" && raw != "." && raw != ".." && raw != mount && !strings.EqualFold(raw, "unknown") {
			folder = safeName(raw)
		} else {
			folder = ymFolder(it.takenAt)
		}
	default: // ym
		folder = ymFolder(it.takenAt)
	}
	base := name
	occupied := func(candidate string) bool {
		r := mount + "/" + candidate
		if folder != "" {
			r = mount + "/" + folder + "/" + candidate
		}
		t := filepath.Join(downloadDir, candidate)
		if folder != "" {
			t = filepath.Join(downloadDir, folder, candidate)
		}
		return taken(r, t)
	}
	if occupied(base) {
		short := digest
		if len(short) > 6 {
			short = short[:6]
		}
		base = fmt.Sprintf("%s_gp_%s%s", stem, short, suffix)
		counter := 2
		for occupied(base) {
			base = fmt.Sprintf("%s_gp_%s-%d%s", stem, short, counter, suffix)
			counter++
		}
	}
	if folder != "" {
		target := filepath.Join(downloadDir, folder, base)
		cleanRoot := filepath.Clean(downloadDir)
		cleanTarget := filepath.Clean(target)
		if strings.HasPrefix(cleanTarget, cleanRoot+string(filepath.Separator)) {
			return mount + "/" + folder + "/" + base, target
		}
	}
	return mount + "/" + base, filepath.Join(downloadDir, base)
}

// taken reports whether a relative path or its on-disk file already exists
// (Python _taken): the download target is never overwritten.
func taken(rel, target string) bool {
	if _, err := os.Stat(target); err == nil {
		return true
	}
	return false
}

// ymFolder renders the YYYY/MM sub-directory for a capture timestamp.
// Items without a capture time go to "Unknown" instead of 1970/01.
func ymFolder(takenAt int64) string {
	if takenAt <= 0 {
		return "Unknown"
	}
	t := time.Unix(takenAt, 0).In(time.Local)
	return fmt.Sprintf("%04d/%02d", t.Year(), int(t.Month()))
}

// safeName keeps a downloaded filename on a single path segment
// (Python _safe_name).
func safeName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." {
		return "download.bin"
	}
	// A path separator would escape the target directory.
	if strings.Contains(name, "/") || strings.Contains(name, "\\") {
		name = strings.ReplaceAll(strings.ReplaceAll(name, "\\", "_"), "/", "_")
	}
	return name
}

// splitExt splits a filename into stem and extension (with the dot).
func splitExt(name string) (stem, ext string) {
	ext = path.Ext(name)
	return strings.TrimSuffix(name, ext), ext
}

// fileSHA1 hashes a file in sequential mode and drops page cache on Linux.
func fileSHA1(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	fadviseSequential(f)
	h := sha1.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	fadviseDontNeed(f)
	return hex.EncodeToString(h.Sum(nil)), nil
}

// urlOf resolves the download address of one media key with the same
// fallback chain as Python gphotos_remote.url_of: memory prefetch cache,
// address stored in the index, then the gpmc component in real time.
func (d *Downloader) urlOf(ctx context.Context, mediaKey string, dc *downloadContext) (string, error) {
	return d.urlOfWithRefresh(ctx, mediaKey, dc, false)
}

func (d *Downloader) urlOfWithRefresh(ctx context.Context, mediaKey string, dc *downloadContext, refresh bool) (string, error) {
	if mediaKey == "" {
		return "", fmt.Errorf("缺少云端媒体标识")
	}
	if refresh {
		dc.invalidateURL(mediaKey)
		if dc != nil && dc.urlOf != nil {
			u, err := dc.urlOf(ctx, mediaKey)
			if err != nil || u != "" {
				return u, err
			}
		}
	}
	if cached := dc.getCachedURL(mediaKey); cached != "" {
		return cached, nil
	}
	var stored string
	if err := d.reader.QueryRowContext(ctx,
		"SELECT COALESCE(url,'') FROM remote_assets WHERE media_key=?", mediaKey).Scan(&stored); err == nil && stored != "" {
		return stored, nil
	}
	if dc != nil && dc.urlOf != nil {
		return dc.urlOf(ctx, mediaKey)
	}
	return "", nil
}

// fetchRemote downloads the media to a staging file and returns its actual size.
func (d *Downloader) fetchRemote(ctx context.Context, urlStr string, staging string, expectSize int64, client *http.Client) (int64, error) {
	return d.fetchRemoteWithProgress(ctx, urlStr, staging, expectSize, client, nil)
}

// fetchRemoteWithProgress streams the download to staging while reporting percentage and byte progress.
func (d *Downloader) fetchRemoteWithProgress(ctx context.Context, urlStr string, staging string, expectSize int64, client *http.Client, onProg func(pct float64, written int64)) (int64, error) {
	if client == nil {
		client = d.client
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("下载 HTTP %d", resp.StatusCode)
	}
	f, err := os.OpenFile(staging, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, err
	}
	total := resp.ContentLength
	if total <= 0 {
		total = expectSize
	}
	buf := make([]byte, 64*1024)
	var written int64
	var copyErr error
	const maxDownloadBytes = int64(100) << 30
	lastEmit := time.Now()
	for {
		nr, rerr := resp.Body.Read(buf)
		if nr > 0 {
			if d.limiter != nil {
				if lerr := d.limiter.WaitN(ctx, nr); lerr != nil {
					copyErr = lerr
					break
				}
			}
			written += int64(nr)
			if written > maxDownloadBytes {
				copyErr = errors.New("下载文件超过 100 GiB 上限")
				break
			}
			nw, werr := f.Write(buf[:nr])
			if werr != nil {
				copyErr = werr
				break
			}
			if nw != nr {
				copyErr = io.ErrShortWrite
				break
			}
			if onProg != nil && time.Since(lastEmit) >= 50*time.Millisecond {
				lastEmit = time.Now()
				pct := 0.0
				if total > 0 {
					pct = float64(written) / float64(total) * 100
					if pct > 100 {
						pct = 100
					}
				}
				onProg(pct, written)
			}
		}
		if rerr != nil {
			if rerr != io.EOF {
				copyErr = rerr
			}
			break
		}
	}
	if copyErr == nil && written >= 4<<20 {
		fadviseDontNeed(f)
	}
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(staging)
		return 0, copyErr
	}
	if closeErr != nil {
		_ = os.Remove(staging)
		return 0, closeErr
	}
	if written == 0 {
		_ = os.Remove(staging)
		return 0, errors.New("收到空文件")
	}
	if resp.ContentLength > 0 && written != resp.ContentLength {
		_ = os.Remove(staging)
		return 0, fmt.Errorf("传输不完整（HTTP 声明 %d B，实际收到 %d B）", resp.ContentLength, written)
	}
	if onProg != nil {
		onProg(100, written)
	}
	return written, nil
}

var _ = sql.ErrNoRows
var _ = time.Now
