package transfer

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	urlCacheTTL      = 20 * time.Minute
	maxDownloadBytes = int64(100) << 30
	partialTmpPrefix = ".gotohp-tmp-"
)

type cachedURL struct {
	url       string
	fetchedAt time.Time
}

type downloadPartial struct {
	mediaKey     string
	targetRel    string
	expectedSize int64
	downloaded   int64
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
	return d.fetchRemoteResume(ctx, urlStr, staging, expectSize, 0, client, onProg, nil, nil)
}

// fetchRemoteResume streams (or resumes via HTTP Range) into staging.
func (d *Downloader) fetchRemoteResume(ctx context.Context, urlStr string, staging string, expectSize, knownTotal int64, client *http.Client, onProg func(pct float64, written int64), onTotal func(total int64), onCheckpoint func(written int64)) (int64, error) {
	if client == nil {
		client = d.client
	}
	var offset int64
	if st, err := os.Stat(staging); err == nil && st.Mode().IsRegular() {
		offset = st.Size()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return 0, err
	}
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	resp, err := client.Do(req)
	if err != nil {
		return offset, err
	}
	defer resp.Body.Close()

	declaredTotal := resp.ContentLength
	progressTotal := declaredTotal
	if progressTotal <= 0 {
		progressTotal = expectSize
	}
	switch resp.StatusCode {
	case http.StatusPartialContent:
		if offset == 0 {
			// We never sent a Range header; a 206 cannot be trusted as a fresh full
			// download and would otherwise leave a partial that gets resumed later.
			_ = os.Remove(staging)
			return 0, fmt.Errorf("服务端未收到 Range 却返回 206，已重置")
		}
		start, total, ok := parseContentRange(resp.Header.Get("Content-Range"))
		if !ok || start != offset {
			_ = os.Remove(staging)
			return 0, fmt.Errorf("下载续传范围不匹配（Content-Range=%q, 本地=%d），已重置", resp.Header.Get("Content-Range"), offset)
		}
		if knownTotal > 0 && total > 0 && total != knownTotal {
			_ = os.Remove(staging)
			return 0, fmt.Errorf("远端文件大小变化（预期 %d B，实际 %d B），已重置续传", knownTotal, total)
		}
		if total > 0 {
			progressTotal = total
			if resp.ContentLength >= 0 {
				declaredTotal = offset + resp.ContentLength
				if declaredTotal != total {
					_ = os.Remove(staging)
					return 0, fmt.Errorf("下载续传长度不一致（Content-Range 总长 %d，剩余 %d，本地 %d），已重置", total, resp.ContentLength, offset)
				}
			} else {
				declaredTotal = total
			}
			if onTotal != nil {
				onTotal(total)
			}
		} else if resp.ContentLength >= 0 {
			declaredTotal = offset + resp.ContentLength
		} else {
			declaredTotal = -1
		}
	case http.StatusOK:
		if offset > 0 {
			_ = os.Remove(staging)
			offset = 0
		}
		if declaredTotal > 0 {
			progressTotal = declaredTotal
			if onTotal != nil {
				onTotal(declaredTotal)
			}
		}
	case http.StatusRequestedRangeNotSatisfiable:
		// Never finalize on 416 from local size alone: we cannot prove the bytes
		// belong to the current remote object. Reset and re-download from zero.
		_ = os.Remove(staging)
		return 0, fmt.Errorf("下载续传 416（本地已下载数据超出远端范围），已重置")
	case http.StatusForbidden, http.StatusGone:
		// Signed URL expired: preserve partial so a refreshed URL can resume.
		return offset, fmt.Errorf("下载地址已过期（HTTP %d）", resp.StatusCode)
	case http.StatusPreconditionFailed:
		_ = os.Remove(staging)
		return 0, fmt.Errorf("远端文件已变化（HTTP 412），已重置续传")
	default:
		_ = os.Remove(staging)
		return 0, fmt.Errorf("下载 HTTP %d", resp.StatusCode)
	}

	if resp.StatusCode == http.StatusPartialContent && declaredTotal <= 0 {
		// Content-Range total was "*": resp.ContentLength is only the remaining
		// bytes, so do not compare it against the cumulative written size.
		declaredTotal = -1
	}
	if offset > 0 {
		if st, serr := os.Stat(staging); serr != nil || st.Size() != offset {
			return 0, errors.New("本地临时文件在续传前发生变化，已重置")
		}
	}
	flags := os.O_CREATE | os.O_WRONLY
	if offset == 0 {
		// Remove any stale 0-byte staging file so O_EXCL never loops on EEXIST.
		_ = os.Remove(staging)
		flags |= os.O_EXCL
	}
	f, err := os.OpenFile(staging, flags, 0o600)
	if err != nil {
		return offset, err
	}
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			_ = f.Close()
			_ = os.Remove(staging)
			return 0, err
		}
	} else if err := f.Truncate(0); err != nil {
		_ = f.Close()
		return 0, err
	}

	written := offset
	if written > 0 && onProg != nil {
		pct := 0.0
		if progressTotal > 0 {
			pct = float64(written) / float64(progressTotal) * 100
			if pct > 100 {
				pct = 100
			}
		}
		onProg(pct, written)
	}
	buf := make([]byte, 64*1024)
	var copyErr error
	lastEmit := time.Now()
	lastCheckpoint := time.Now()
	checkpointBytes := written
	for {
		nr, rerr := resp.Body.Read(buf)
		if nr > 0 {
			if d.limiter != nil {
				if lerr := d.limiter.WaitN(ctx, nr); lerr != nil {
					copyErr = lerr
					break
				}
			}
			if written+int64(nr) > maxDownloadBytes {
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
			written += int64(nw)
			if onCheckpoint != nil && (written-checkpointBytes >= 8<<20 || time.Since(lastCheckpoint) >= 5*time.Second) {
				checkpointBytes = written
				lastCheckpoint = time.Now()
				onCheckpoint(written)
			}
			if onProg != nil && time.Since(lastEmit) >= 50*time.Millisecond {
				lastEmit = time.Now()
				pct := 0.0
				if progressTotal > 0 {
					pct = float64(written) / float64(progressTotal) * 100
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
		if written == 0 {
			_ = os.Remove(staging)
		}
		return written, copyErr
	}
	if closeErr != nil {
		return written, closeErr
	}
	if written == 0 {
		_ = os.Remove(staging)
		return 0, errors.New("收到空文件")
	}
	if declaredTotal > 0 && written != declaredTotal {
		_ = os.Remove(staging)
		return 0, fmt.Errorf("传输不完整（HTTP 声明 %d B，实际收到 %d B），已重置", declaredTotal, written)
	}
	if onProg != nil {
		onProg(100, written)
	}
	return written, nil
}

func parseContentRange(header string) (start, total int64, ok bool) {
	header = strings.TrimSpace(header)
	header = strings.TrimPrefix(header, "bytes ")
	parts := strings.SplitN(header, "/", 2)
	if len(parts) != 2 {
		return 0, 0, false
	}
	rangePart := strings.TrimSpace(parts[0])
	dash := strings.IndexByte(rangePart, '-')
	if dash <= 0 {
		return 0, 0, false
	}
	s, err := strconv.ParseInt(rangePart[:dash], 10, 64)
	if err != nil || s < 0 {
		return 0, 0, false
	}
	endStr := strings.TrimSpace(rangePart[dash+1:])
	if endStr != "*" {
		end, err := strconv.ParseInt(endStr, 10, 64)
		if err != nil || end < s {
			return 0, 0, false
		}
	}
	totStr := strings.TrimSpace(parts[1])
	if totStr == "*" {
		return s, 0, true
	}
	total, err = strconv.ParseInt(totStr, 10, 64)
	if err != nil || total < 0 {
		return 0, 0, false
	}
	return s, total, true
}

func safeMediaKey(mediaKey string) string {
	out := make([]byte, 0, len(mediaKey))
	for i := 0; i < len(mediaKey); i++ {
		c := mediaKey[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_':
			out = append(out, c)
		default:
			out = append(out, '_')
		}
	}
	if len(out) > 60 {
		out = out[:60]
	}
	if len(out) == 0 {
		return "item"
	}
	return string(out)
}

// PartialFileName returns a collision-resistant staging filename for an in-flight download.
// Two mediaKeys that sanitize to the same prefix (or differ after 60 chars) must
// never share one staging file, otherwise concurrent workers can corrupt each
// other's partials.
func PartialFileName(mediaKey string) string {
	sum := sha256.Sum256([]byte(mediaKey))
	return partialTmpPrefix + safeMediaKey(mediaKey) + "-" + hex.EncodeToString(sum[:8])
}

func (d *Downloader) upsertDownloadPartial(ctx context.Context, p downloadPartial) {
	if d.writer == nil || p.mediaKey == "" {
		return
	}
	stamp := time.Now().UTC().Format(time.RFC3339)
	_, _ = d.writer.ExecContext(ctx,
		"INSERT INTO download_partials (media_key, target_rel, expected_size, downloaded_bytes, updated_at) VALUES (?,?,?,?,?) "+
			"ON CONFLICT(media_key) DO UPDATE SET target_rel=excluded.target_rel, expected_size=CASE WHEN excluded.expected_size>0 THEN excluded.expected_size ELSE download_partials.expected_size END, downloaded_bytes=excluded.downloaded_bytes, updated_at=excluded.updated_at",
		p.mediaKey, p.targetRel, p.expectedSize, p.downloaded, stamp)
}

func (d *Downloader) deleteDownloadPartial(ctx context.Context, mediaKey string) {
	if d.writer == nil || mediaKey == "" {
		return
	}
	_, _ = d.writer.ExecContext(ctx, "DELETE FROM download_partials WHERE media_key=?", mediaKey)
}

// prepareDownloadPartial validates any existing staging file against recorded
// metadata and returns the byte offset to resume from plus a known total size.
func (d *Downloader) prepareDownloadPartial(ctx context.Context, it remoteItem, staging, targetRel string) (int64, int64) {
	var offset int64
	var knownTotal int64
	if st, err := os.Stat(staging); err == nil && st.Mode().IsRegular() {
		offset = st.Size()
	}
	if d.reader != nil && it.mediaKey != "" {
		var exp int64
		var savedRel string
		if err := d.reader.QueryRowContext(ctx, "SELECT expected_size, target_rel FROM download_partials WHERE media_key=?", it.mediaKey).Scan(&exp, &savedRel); err == nil {
			if savedRel != "" && savedRel != targetRel {
				// Layout/target changed: the old offset belongs to a different path.
				_ = os.Remove(staging)
				d.deleteDownloadPartial(ctx, it.mediaKey)
				return 0, 0
			}
			if exp > 0 {
				knownTotal = exp
			}
		}
	}
	if offset < 0 || offset > maxDownloadBytes || (knownTotal > 0 && offset > knownTotal) {
		_ = os.Remove(staging)
		d.deleteDownloadPartial(ctx, it.mediaKey)
		offset = 0
	}
	d.upsertDownloadPartial(ctx, downloadPartial{
		mediaKey:     it.mediaKey,
		targetRel:    targetRel,
		expectedSize: knownTotal,
		downloaded:   offset,
	})
	return offset, knownTotal
}

func (d *Downloader) stagingPathFor(it remoteItem, dc *downloadContext) string {
	_, folderTarget := dc.targetPath(it, it.contentDigest(), d.env.DownloadDir, strings.Trim(d.env.DownloadMount, "/"))
	return filepath.Join(filepath.Dir(folderTarget), PartialFileName(it.mediaKey))
}

// CleanupStalePartials preserves valid in-flight download partials (matching
// download_partials row, size within bounds, recent mtime), removes orphan or
// expired .gotohp-tmp-* files, and drops dead DB rows.
func CleanupStalePartials(ctx context.Context, reader, writer *sql.DB, dir string) (kept, removed int) {
	if dir == "" {
		return 0, 0
	}
	partialByFile := map[string]string{}
	expectedByMedia := map[string]int64{}
	downloadedByMedia := map[string]int64{}
	if reader != nil {
		if rows, qerr := reader.QueryContext(ctx, "SELECT media_key, expected_size, downloaded_bytes FROM download_partials"); qerr == nil {
			for rows.Next() {
				var mk string
				var exp, downloaded int64
				if rows.Scan(&mk, &exp, &downloaded) == nil {
					partialByFile[PartialFileName(mk)] = mk
					expectedByMedia[mk] = exp
					downloadedByMedia[mk] = downloaded
				}
			}
			_ = rows.Close()
		}
	}
	seenFiles := map[string]bool{}
	const maxPartialAge = 14 * 24 * time.Hour
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() || !strings.HasPrefix(d.Name(), ".gotohp-tmp-") {
			return nil
		}
		keep := false
		if mk, ok := partialByFile[d.Name()]; ok {
			if info, ierr := d.Info(); ierr == nil && info.Mode().IsRegular() && info.Size() > 0 {
				exp := expectedByMedia[mk]
				if (exp <= 0 || info.Size() <= exp) && info.Size() >= downloadedByMedia[mk] && time.Since(info.ModTime()) <= maxPartialAge {
					keep = true
					seenFiles[d.Name()] = true
					if info.Size() != downloadedByMedia[mk] && writer != nil {
						_, _ = writer.ExecContext(ctx, "UPDATE download_partials SET downloaded_bytes=?, updated_at=? WHERE media_key=?", info.Size(), time.Now().UTC().Format(time.RFC3339), mk)
					}
				}
			}
		}
		if keep {
			kept++
		} else if os.Remove(p) == nil {
			removed++
		}
		return nil
	})
	if writer != nil {
		for fname, mk := range partialByFile {
			if !seenFiles[fname] {
				_, _ = writer.ExecContext(ctx, "DELETE FROM download_partials WHERE media_key=?", mk)
			}
		}
	}
	return kept, removed
}

var _ = sql.ErrNoRows
var _ = time.Now
