// Package synofoto implements the DSM Photos metadata client with standard
// SYNO.API.Auth session login (memory-only _sid, never passwords in URLs),
// Foto / FotoTeam space switching, album sync, and persistent folder caching.
package synofoto

import (
	"bytes"
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"gotohp-monitor/internal/config"
)

var loginRetryCodes = map[int]bool{
	105: true, 106: true, 107: true, 119: true,
}

type Client struct {
	base      string
	account   string
	password  string
	otp       string
	shared    bool
	timeout   time.Duration
	verifyTLS bool
	http      *http.Client
	writer    *sql.DB
	reader    *sql.DB

	authMu    sync.Mutex
	loginMu   sync.Mutex
	sid       string
	synoToken string

	folderMu   sync.Mutex
	folderOnce map[int64]*folderResolve
}

type folderResolve struct {
	rel string
	err error
}

type Item struct {
	ID         int64  `json:"id"`
	Filename   string `json:"filename"`
	Filesize   int64  `json:"filesize"`
	Time       int64  `json:"time"`
	Indexed    int64  `json:"indexed_time"`
	FolderID   int64  `json:"folder_id"`
	Type       string `json:"type"`
	Owner      string `json:"owner"`
	AddDate    int64  `json:"add_date"`
	Additional struct {
		Thumbnail struct {
			CacheKey string `json:"cache_key"`
		} `json:"thumbnail"`
	} `json:"additional"`
	CacheKey string `json:"cache_key"`
	Rel      string `json:"-"` // resolved from folder cache
}

type Folder struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	ParentID int64  `json:"parent_id"`
	Rel      string `json:"-"`
}

type Album struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	Type      string `json:"type"`
	ItemCount int    `json:"item_count"`
}

func NewClient(cfg config.Env, baseURL, account, password, otp string, shared bool, writer, reader *sql.DB) (*Client, error) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	account = strings.TrimSpace(account)
	if baseURL == "" || account == "" || password == "" {
		return nil, errors.New("群晖 Photos 未完整配置")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = 24
	transport.MaxConnsPerHost = 24
	transport.DisableCompression = true
	transport.Proxy = nil // Synology NAS sits on LAN; never route through proxy
	if !cfg.SynofotoVerifyTLS {
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} // #nosec G402 - matches Python default for self-signed DSM
	}
	timeout := time.Duration(cfg.SynofotoTimeout * float64(time.Second))
	if timeout < 5*time.Second {
		timeout = 30 * time.Second
	}
	return &Client{
		base: baseURL, account: account, password: password, otp: strings.TrimSpace(otp),
		shared: shared, timeout: timeout, verifyTLS: cfg.SynofotoVerifyTLS,
		http:   &http.Client{Transport: transport, Timeout: timeout},
		writer: writer, reader: reader, folderOnce: map[int64]*folderResolve{},
	}, nil
}

func (c *Client) space() string {
	if c.shared {
		return "FotoTeam"
	}
	return "Foto"
}

type dsmResponse struct {
	Success bool `json:"success"`
	Data    struct {
		SID       string          `json:"sid"`
		SynoToken string          `json:"synotoken"`
		Items     []Item          `json:"items"`
		List      json.RawMessage `json:"list"`
		Total     int             `json:"total"`
		Count     int             `json:"count"`
		Folders   []Folder        `json:"folders"`
		Albums    []Album         `json:"albums"`
	} `json:"data"`
	Error struct {
		Code int `json:"code"`
	} `json:"error"`
}

func (r *dsmResponse) itemsList() []Item {
	if len(r.Data.Items) > 0 {
		return r.Data.Items
	}
	if len(r.Data.List) > 0 && r.Data.List[0] == '[' {
		var out []Item
		if json.Unmarshal(r.Data.List, &out) == nil {
			return out
		}
	}
	return nil
}

func (r *dsmResponse) foldersList() []Folder {
	if len(r.Data.Folders) > 0 {
		return r.Data.Folders
	}
	if len(r.Data.List) > 0 && r.Data.List[0] == '[' {
		var out []Folder
		if json.Unmarshal(r.Data.List, &out) == nil {
			return out
		}
	}
	return nil
}

func (r *dsmResponse) albumsList() []Album {
	if len(r.Data.Albums) > 0 {
		return r.Data.Albums
	}
	if len(r.Data.List) > 0 && r.Data.List[0] == '[' {
		var out []Album
		if json.Unmarshal(r.Data.List, &out) == nil {
			return out
		}
	}
	return nil
}

func (r *dsmResponse) totalCount() int {
	if r.Data.Total > 0 {
		return r.Data.Total
	}
	return r.Data.Count
}

func (c *Client) postForm(ctx context.Context, cgi string, params url.Values) ([]byte, error) {
	endpoint := c.base + "/webapi/" + cgi
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(params.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	c.authMu.Lock()
	tok := c.synoToken
	c.authMu.Unlock()
	if tok != "" {
		req.Header.Set("X-SYNO-TOKEN", tok)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, errors.New("群晖接口不存在，请确认 DSM 7 且 Photos 已启用")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("DSM HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 32<<20))
}

// Login authenticates against SYNO.API.Auth and keeps the session sid in memory.
func (c *Client) Login(ctx context.Context) error {
	params := url.Values{
		"api":               {"SYNO.API.Auth"},
		"version":           {"6"},
		"method":            {"login"},
		"account":           {c.account},
		"passwd":            {c.password},
		"session":           {"Photo"},
		"format":            {"sid"},
		"enable_syno_token": {"yes"},
	}
	if c.otp != "" {
		params.Set("otp_code", c.otp)
	}
	raw, err := c.postForm(ctx, "auth.cgi", params)
	if err != nil {
		return err
	}

	var out dsmResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return errors.New("群晖返回的不是 JSON，地址可能不对")
	}
	if !out.Success || out.Data.SID == "" {
		if msg := dsmAuthError(out.Error.Code); msg != "" {
			return fmt.Errorf("群晖登录失败（%s，错误码 %d）", msg, out.Error.Code)
		}
		return fmt.Errorf("群晖登录失败（错误码 %d）", out.Error.Code)
	}
	c.authMu.Lock()
	c.sid = out.Data.SID
	c.synoToken = out.Data.SynoToken
	c.authMu.Unlock()
	return nil
}

func dsmAuthError(code int) string {
	switch code {
	case 400:
		return "账号或密码错误"
	case 401:
		return "账号已被禁用"
	case 402:
		return "权限不足，请检查账号权限"
	case 403:
		return "需要两步验证码（OTP）"
	case 404:
		return "两步验证码错误"
	case 406:
		return "账户要求强制启用两步验证"
	case 407:
		return "当前 IP 已被群晖自动封锁，请在 DSM「控制面板 › 安全性 › 保护 › 允许/封锁名单」中解除封锁"
	case 408, 409, 410:
		return "密码已过期或需要修改密码"
	default:
		return ""
	}
}

// Logout terminates the in-memory DSM session cleanly.
func (c *Client) Logout(ctx context.Context) {
	c.authMu.Lock()
	sid := c.sid
	c.sid = ""
	c.synoToken = ""
	c.authMu.Unlock()
	if sid == "" {
		return
	}
	_, _ = c.postForm(ctx, "auth.cgi", url.Values{
		"api": {"SYNO.API.Auth"}, "version": {"1"}, "method": {"logout"},
		"session": {"Photo"}, "_sid": {sid},
	})
}

func (c *Client) ensureLogin(ctx context.Context, failedSID string) (string, error) {
	c.loginMu.Lock()
	defer c.loginMu.Unlock()
	c.authMu.Lock()
	cur := c.sid
	c.authMu.Unlock()
	if cur == "" || (failedSID != "" && cur == failedSID) {
		if err := c.Login(ctx); err != nil {
			return "", err
		}
		c.authMu.Lock()
		cur = c.sid
		c.authMu.Unlock()
	}
	return cur, nil
}

func (c *Client) call(ctx context.Context, api, version, method string, extra url.Values) (*dsmResponse, error) {
	return c.callWithRetry(ctx, api, version, method, extra, true)
}

func (c *Client) callWithRetry(ctx context.Context, api, version, method string, extra url.Values, retry bool) (*dsmResponse, error) {
	sid, err := c.ensureLogin(ctx, "")
	if err != nil {
		return nil, err
	}
	params := url.Values{}
	for k, v := range extra {
		params[k] = v
	}
	params.Set("api", api)
	params.Set("version", version)
	params.Set("method", method)
	if sid != "" {
		params.Set("_sid", sid)
	}
	raw, err := c.postForm(ctx, "entry.cgi", params)
	if err != nil {
		return nil, err
	}
	var out dsmResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, errors.New("群晖返回格式不对")
	}
	if !out.Success {
		if retry && loginRetryCodes[out.Error.Code] {
			if _, lerr := c.ensureLogin(ctx, sid); lerr == nil {
				return c.callWithRetry(ctx, api, version, method, extra, false)
			}
		}
		return nil, fmt.Errorf("DSM API %s.%s 返回错误码 %d", api, method, out.Error.Code)
	}
	return &out, nil
}

// LoadFolderCache loads all cached folder paths into memory (fast path for warm sync).
func (c *Client) LoadFolderCache(ctx context.Context) error {
	if c.reader == nil {
		return nil
	}
	cache, err := c.folderPaths(ctx)
	if err != nil {
		return err
	}
	c.folderMu.Lock()
	for id, rel := range cache {
		c.folderOnce[id] = &folderResolve{rel: rel}
	}
	c.folderMu.Unlock()
	return nil
}

func (c *Client) folderPaths(ctx context.Context) (map[int64]string, error) {
	rows, err := c.reader.QueryContext(ctx, "SELECT id, rel FROM syno_folders")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]string{}
	for rows.Next() {
		var id int64
		var rel string
		if err := rows.Scan(&id, &rel); err != nil {
			return nil, err
		}
		out[id] = rel
	}
	return out, rows.Err()
}

// FetchItems retrieves all photo items in paging, concurrently with folder resolution.
func (c *Client) FetchItems(ctx context.Context, limit int) ([]Item, error) {
	if limit <= 0 {
		limit = 5000
	}
	itemAPI := "SYNO." + c.space() + ".Browse.Item"
	version := "4"
	extraFirst := url.Values{"limit": {"1"}, "offset": {"0"}, "additional": {`["thumbnail"]`}}
	preview, err := c.call(ctx, itemAPI, version, "list", extraFirst)
	withThumb := true
	if err != nil {
		// Fall back to version 1 without additional if older DSM rejects additional.
		version = "1"
		withThumb = false
		preview, err = c.call(ctx, itemAPI, version, "list", url.Values{"limit": {"1"}, "offset": {"0"}})
		if err != nil {
			return nil, err
		}
	}
	total := preview.totalCount()
	if total == 0 {
		if cnt, cntErr := c.Count(ctx); cntErr == nil && cnt > 0 {
			total = cnt
		}
	}
	out := make([]Item, 0, total)
	if total > 0 {
		pages := (total + limit - 1) / limit
		results := make([][]Item, pages)
		errs := make([]error, pages)
		var wg sync.WaitGroup
		sem := make(chan struct{}, 8)
		for i := 0; i < pages; i++ {
			wg.Add(1)
			go func(n int) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				args := url.Values{"limit": {strconv.Itoa(limit)}, "offset": {strconv.Itoa(n * limit)}}
				if withThumb {
					args.Set("additional", `["thumbnail"]`)
				}
				resp, err := c.call(ctx, itemAPI, version, "list", args)
				if err != nil {
					errs[n] = err
					return
				}
				results[n] = resp.itemsList()
			}(i)
		}
		wg.Wait()
		for _, err := range errs {
			if err != nil {
				return nil, err
			}
		}
		for _, page := range results {
			out = append(out, page...)
		}
	} else {
		// Fallback when neither Browse.Item list nor count returns a non-zero total.
		for offset := 0; ; offset += limit {
			args := url.Values{"limit": {strconv.Itoa(limit)}, "offset": {strconv.Itoa(offset)}}
			if withThumb {
				args.Set("additional", `["thumbnail"]`)
			}
			resp, err := c.call(ctx, itemAPI, version, "list", args)
			if err != nil {
				return nil, err
			}
			page := resp.itemsList()
			out = append(out, page...)
			if len(page) < limit {
				break
			}
		}
	}
	missing := map[int64]bool{}
	c.folderMu.Lock()
	for _, item := range out {
		if item.FolderID != 0 {
			if _, ok := c.folderOnce[item.FolderID]; !ok {
				missing[item.FolderID] = true
			}
		}
	}
	c.folderMu.Unlock()
	if len(missing) > 0 {
		if err := c.resolveFolders(ctx, missing); err != nil {
			return nil, err
		}
	}
	c.folderMu.Lock()
	for i := range out {
		if out[i].CacheKey == "" {
			out[i].CacheKey = out[i].Additional.Thumbnail.CacheKey
		}
		if out[i].FolderID == 0 {
			out[i].Rel = out[i].Filename
		} else if resolved := c.folderOnce[out[i].FolderID]; resolved != nil && resolved.err == nil && resolved.rel != "" {
			out[i].Rel = path.Join(resolved.rel, out[i].Filename)
		} else {
			out[i].Rel = out[i].Filename
		}
	}
	c.folderMu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Rel < out[j].Rel })
	return out, nil
}

func (c *Client) resolveFolders(ctx context.Context, ids map[int64]bool) error {
	folderAPI := "SYNO." + c.space() + ".Browse.Folder"
	byID := map[int64]Folder{}
	for offset := 0; ; offset += 5000 {
		resp, err := c.call(ctx, folderAPI, "1", "list", url.Values{"limit": {"5000"}, "offset": {strconv.Itoa(offset)}})
		if err != nil {
			return err
		}
		folders := resp.foldersList()
		for _, f := range folders {
			byID[f.ID] = f
		}
		if len(folders) < 5000 || (resp.totalCount() > 0 && len(byID) >= resp.totalCount()) {
			break
		}
	}
	relOf := func(id int64) string {
		parts := []string{}
		seen := map[int64]bool{}
		for id != 0 && !seen[id] {
			seen[id] = true
			f, ok := byID[id]
			if !ok {
				break
			}
			name := strings.TrimPrefix(strings.TrimSpace(f.Name), "/")
			if name != "" {
				parts = append([]string{name}, parts...)
			}
			id = f.ParentID
		}
		return strings.Join(parts, "/")
	}

	c.folderMu.Lock()
	for id := range ids {
		c.folderOnce[id] = &folderResolve{rel: relOf(id)}
	}
	for id := range byID {
		c.folderOnce[id] = &folderResolve{rel: relOf(id)}
	}
	c.folderMu.Unlock()

	if c.writer == nil {
		return nil
	}
	tx, err := c.writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	stmt, err := tx.PrepareContext(ctx, "INSERT INTO syno_folders (id,parent_id,rel,updated_at) VALUES (?,?,?,?) ON CONFLICT(id) DO UPDATE SET parent_id=excluded.parent_id, rel=excluded.rel, updated_at=excluded.updated_at")
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	stamp := time.Now().UTC().Format(time.RFC3339)
	for id := range ids {
		if _, err := stmt.ExecContext(ctx, id, byID[id].ParentID, relOf(id), stamp); err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			return err
		}
	}
	for id, f := range byID {
		if ids[id] {
			continue
		}
		if _, err := stmt.ExecContext(ctx, id, f.ParentID, relOf(id), stamp); err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			return err
		}
	}
	_ = stmt.Close()
	return tx.Commit()
}

// SyncAlbums syncs DSM Photos albums and item mappings into syno_albums & syno_album_items.
func (c *Client) SyncAlbums(ctx context.Context) (int, error) {
	if c.writer == nil {
		return 0, nil
	}
	albums := []Album{}
	for offset := 0; ; offset += 1000 {
		resp, err := c.call(ctx, "SYNO.Foto.Browse.Album", "1", "list", url.Values{"limit": {"1000"}, "offset": {strconv.Itoa(offset)}})
		if err != nil {
			if offset == 0 && c.shared {
				return 0, nil // shared space accounts may lack personal album permissions
			}
			return 0, err
		}
		gotAlbums := resp.albumsList()
		albums = append(albums, gotAlbums...)
		if len(gotAlbums) < 1000 || (resp.totalCount() > 0 && len(albums) >= resp.totalCount()) {
			break
		}
	}
	type pair struct{ albumID, itemID int64 }
	albumPairs := make([][]pair, len(albums))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 6)
	for i, al := range albums {
		wg.Add(1)
		go func(idx int, albumID int64) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			var local []pair
			for offset := 0; ; offset += 5000 {
				resp, err := c.call(ctx, "SYNO.Foto.Browse.Item", "1", "list", url.Values{
					"album_id": {strconv.FormatInt(albumID, 10)},
					"limit":    {"5000"},
					"offset":   {strconv.Itoa(offset)},
				})
				if err != nil {
					break
				}
				items := resp.itemsList()
				for _, it := range items {
					local = append(local, pair{albumID: albumID, itemID: it.ID})
				}
				if len(items) < 5000 || (resp.totalCount() > 0 && offset+len(items) >= resp.totalCount()) {
					break
				}
			}
			albumPairs[idx] = local
		}(i, al.ID)
	}
	wg.Wait()
	var pairs []pair
	for _, ap := range albumPairs {
		pairs = append(pairs, ap...)
	}

	stamp := time.Now().UTC().Format(time.RFC3339)
	tx, err := c.writer.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM syno_album_items"); err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM syno_albums"); err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	aStmt, err := tx.PrepareContext(ctx, "INSERT INTO syno_albums (id, name, album_type, item_count, sort_order, updated_at) VALUES (?,?,?,?,?,?)")
	if err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	for i, al := range albums {
		if _, err := aStmt.ExecContext(ctx, al.ID, al.Name, al.Type, al.ItemCount, i, stamp); err != nil {
			_ = aStmt.Close()
			_ = tx.Rollback()
			return 0, err
		}
	}
	_ = aStmt.Close()

	// Map syno_item_id -> local asset id in memory so inserts stay single-tx fast.
	itemToAsset := map[int64]int64{}
	rows, err := tx.QueryContext(ctx, "SELECT id, syno_item_id FROM assets WHERE deleted_at IS NULL AND syno_item_id IS NOT NULL")
	if err == nil {
		for rows.Next() {
			var aid, sid int64
			if rows.Scan(&aid, &sid) == nil {
				itemToAsset[sid] = aid
			}
		}
		rows.Close()
	}
	pStmt, err := tx.PrepareContext(ctx, "INSERT OR IGNORE INTO syno_album_items (album_id, asset_id) VALUES (?,?)")
	if err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	for _, p := range pairs {
		if aid, ok := itemToAsset[p.itemID]; ok {
			_, _ = pStmt.ExecContext(ctx, p.albumID, aid)
		}
	}
	_ = pStmt.Close()
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return len(albums), nil
}

// Count probes the total photo count using Browse.Item method=count first
// (DSM 7 list omits total/count), falling back to method=list limit=1.
func (c *Client) Count(ctx context.Context) (int, error) {
	api := "SYNO." + c.space() + ".Browse.Item"
	if resp, err := c.call(ctx, api, "1", "count", url.Values{}); err == nil {
		if n := resp.totalCount(); n > 0 {
			return n, nil
		}
	}
	resp, err := c.call(ctx, api, "1", "list", url.Values{"limit": {"1"}, "offset": {"0"}})
	if err != nil {
		return 0, err
	}
	return resp.totalCount(), nil
}

// WatchFingerprint combines total item count and the latest 5 item ID/time pairs
// so library changes are detected even when DSM 7 omits total/count on list.
func (c *Client) WatchFingerprint(ctx context.Context) (string, error) {
	api := "SYNO." + c.space() + ".Browse.Item"
	cnt, cntErr := c.Count(ctx)
	listResp, listErr := c.call(ctx, api, "1", "list", url.Values{"limit": {"5"}, "offset": {"0"}})
	if cntErr != nil && listErr != nil {
		return "", listErr
	}
	var topParts []string
	if listErr == nil {
		for _, it := range listResp.itemsList() {
			topParts = append(topParts, fmt.Sprintf("%d:%d", it.ID, it.Time))
		}
	}
	return fmt.Sprintf("c=%d|top=%s", cnt, strings.Join(topParts, ",")), nil
}

// FetchThumbnail downloads a DSM thumbnail using standard SYNO.<space>.Thumbnail.
func (c *Client) FetchThumbnail(ctx context.Context, id, size, cacheKey string) ([]byte, error) {
	return c.fetchThumbWithRetry(ctx, id, size, cacheKey, true)
}

func (c *Client) fetchThumbWithRetry(ctx context.Context, id, size, cacheKey string, retry bool) ([]byte, error) {
	if id == "" {
		return nil, errors.New("缺少 id")
	}
	if size != "xl" && size != "m" {
		size = "sm"
	}
	sid, err := c.ensureLogin(ctx, "")
	if err != nil {
		return nil, err
	}
	params := url.Values{
		"api":     {"SYNO." + c.space() + ".Thumbnail"},
		"version": {"1"},
		"method":  {"get"},
		"id":      {id},
		"size":    {size},
		"type":    {"unit"},
		"_sid":    {sid},
	}
	if cacheKey != "" {
		params.Set("cache_key", cacheKey)
	}
	data, err := c.postForm(ctx, "entry.cgi", params)
	if err != nil {
		return nil, err
	}
	if bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) {
		var out dsmResponse
		if json.Unmarshal(data, &out) == nil && !out.Success {
			if retry && loginRetryCodes[out.Error.Code] {
				if _, lerr := c.ensureLogin(ctx, sid); lerr == nil {
					return c.fetchThumbWithRetry(ctx, id, size, cacheKey, false)
				}
			}
			return nil, fmt.Errorf("群晖缩略图出错（错误码 %d）", out.Error.Code)
		}
	}
	return data, nil
}

// Test probes DSM login, root folders, and albums without modifying the database.
func (c *Client) Test(ctx context.Context, mounts []string) map[string]any {
	started := time.Now()
	type step struct {
		Name   string `json:"name"`
		MS     int64  `json:"ms"`
		OK     bool   `json:"ok"`
		Detail string `json:"detail"`
	}
	steps := []step{}
	warnings := []string{}
	result := map[string]any{
		"ok": false, "url": c.base, "account": c.account, "shared": c.shared,
		"folders": 0, "mapped_folders": 0, "albums": 0, "ms": int64(0),
		"error": nil, "steps": &steps, "warnings": &warnings,
	}

	t0 := time.Now()
	if err := c.Login(ctx); err != nil {
		steps = append(steps, step{Name: "登录", MS: time.Since(t0).Milliseconds(), OK: false, Detail: err.Error()})
		result["error"] = err.Error()
		result["ms"] = time.Since(started).Milliseconds()
		return result
	}
	defer c.Logout(context.Background())
	steps = append(steps, step{Name: "登录", MS: time.Since(t0).Milliseconds(), OK: true, Detail: c.account})

	mountSet := map[string]bool{}
	for _, m := range mounts {
		mountSet[m] = true
	}

	t1 := time.Now()
	fResp, fErr := c.call(ctx, "SYNO."+c.space()+".Browse.Folder", "1", "list", url.Values{"limit": {"5000"}, "offset": {"0"}})
	fStep := step{Name: "目录", MS: time.Since(t1).Milliseconds()}
	foldersCount, mapped := 0, 0
	if fErr != nil {
		fStep.Detail = fErr.Error()
	} else {
		fStep.OK = true
		folders := fResp.foldersList()
		foldersCount = fResp.totalCount()
		if foldersCount == 0 {
			foldersCount = len(folders)
		}
		seenTop := map[string]bool{}
		for _, f := range folders {
			top := strings.SplitN(strings.TrimPrefix(strings.TrimSpace(f.Name), "/"), "/", 2)[0]
			if top != "" && mountSet[top] && !seenTop[top] {
				seenTop[top] = true
				mapped++
			}
		}
		fStep.Detail = fmt.Sprintf("%d 个目录，挂载命中 %d", foldersCount, mapped)
	}
	steps = append(steps, fStep)
	result["folders"] = foldersCount
	result["mapped_folders"] = mapped

	t2 := time.Now()
	aResp, aErr := c.call(ctx, "SYNO.Foto.Browse.Album", "1", "list", url.Values{"limit": {"1000"}, "offset": {"0"}})
	aStep := step{Name: "相册", MS: time.Since(t2).Milliseconds()}
	albumsCount := 0
	if aErr != nil {
		aStep.Detail = aErr.Error()
	} else {
		aStep.OK = true
		albums := aResp.albumsList()
		albumsCount = aResp.totalCount()
		if albumsCount == 0 {
			albumsCount = len(albums)
		}
		aStep.Detail = fmt.Sprintf("%d 个相册", albumsCount)
	}
	steps = append(steps, aStep)
	result["albums"] = albumsCount

	ok := fStep.OK && (aStep.OK || c.shared)
	if !fStep.OK {
		result["error"] = "目录：" + fStep.Detail
	} else if !aStep.OK {
		if c.shared {
			warnings = append(warnings, "共享空间下相册列表不可读，将仅按目录同步："+aStep.Detail)
		} else {
			result["error"] = "相册：" + aStep.Detail
		}
	}
	if len(mounts) == 0 {
		warnings = append(warnings, "compose 里还没有挂载任何相册目录，索引会得到 0 个文件")
	} else if ok && mapped == 0 {
		warnings = append(warnings, "群晖顶层目录和挂载名对不上："+strings.Join(mounts, "、"))
	}
	if ok && foldersCount == 0 {
		warnings = append(warnings, "群晖里没有读到任何相册目录")
	}
	result["ok"] = ok
	result["ms"] = time.Since(started).Milliseconds()
	return result
}
