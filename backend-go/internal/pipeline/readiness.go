package pipeline

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"time"
)

// Readiness mirrors Python app/services.py Services.readiness() exactly.
type Readiness struct {
	Ready                      bool   `json:"ready"`
	Reconciled                 bool   `json:"reconciled"`
	SynoSynced                 bool   `json:"syno_synced"`
	RemoteSynced               bool   `json:"remote_synced"`
	SynoRunning                bool   `json:"syno_running"`
	RemoteRunning              bool   `json:"remote_running"`
	ScopeDirty                 bool   `json:"scope_dirty"`
	UnhashedInScope            int    `json:"unhashed_in_scope"`
	UnhashedDownloadCandidates int    `json:"unhashed_download_candidates"`
	UploadReady                bool   `json:"upload_ready"`
	UploadReason               string `json:"upload_reason"`
	DownloadReady              bool   `json:"download_ready"`
	DownloadReason             string `json:"download_reason"`
}

// ReadinessInput carries the external state needed to compute readiness.
type ReadinessInput struct {
	HasMounts                  bool
	SynoConfigured             bool
	SynoSynced                 bool
	SynoRunning                bool
	SynoETA                    float64
	RemoteRunning              bool
	RemoteETA                  float64
	RemoteSynced               bool
	ProviderOK                 bool
	ProviderErr                string
	ScopeDirty                 bool
	UnhashedInScope            int
	UnhashedDownloadCandidates int
}

// ComputeReadiness computes upload/download readiness from local mount & optional Synology state.
func ComputeReadiness(in ReadinessInput) Readiness {
	hasLocal := in.HasMounts || in.SynoConfigured
	r := Readiness{
		SynoSynced: in.SynoSynced, RemoteSynced: in.RemoteSynced,
		SynoRunning: in.SynoRunning, RemoteRunning: in.RemoteRunning,
		ScopeDirty:                 in.ScopeDirty,
		UnhashedInScope:            in.UnhashedInScope,
		UnhashedDownloadCandidates: in.UnhashedDownloadCandidates,
	}
	r.Reconciled = ((!hasLocal || in.SynoSynced) &&
		in.RemoteSynced &&
		!in.SynoRunning && !in.RemoteRunning &&
		in.UnhashedInScope == 0 && in.UnhashedDownloadCandidates == 0 &&
		!in.ScopeDirty)
	r.Ready = r.Reconciled

	switch {
	case !hasLocal:
		r.UploadReason = "未挂载任何图库目录，请在 compose.yaml 挂载 /library"
	case in.SynoRunning:
		if eta := fmtETA(in.SynoETA); eta != "" {
			if in.SynoConfigured {
				r.UploadReason = "正在核算上传清单：群晖同步中（预计剩余 " + eta + "）"
			} else {
				r.UploadReason = "正在核算上传清单：本地图库扫描中（预计剩余 " + eta + "）"
			}
		} else if in.SynoConfigured {
			r.UploadReason = "正在核算上传清单：群晖索引同步中，完成后解锁"
		} else {
			r.UploadReason = "正在核算上传清单：本地图库扫描中，完成后解锁"
		}
	case !in.SynoSynced:
		if in.SynoConfigured {
			r.UploadReason = "请先点击「刷新索引」完成群晖图库索引"
		} else {
			r.UploadReason = "请先点击「刷新索引」扫描本地图库"
		}
	case in.ScopeDirty:
		r.UploadReason = "上传范围已调整，正在重新核算清单…"
	case in.UnhashedInScope > 0:
		r.UploadReason = fmt.Sprintf("还有 %d 个文件未计算校验值，请点击「刷新索引」继续", in.UnhashedInScope)
	case in.RemoteRunning:
		if eta := fmtETA(in.RemoteETA); eta != "" {
			r.UploadReason = "正在核算上传清单：云端索引刷新中（预计剩余 " + eta + "）"
		} else {
			r.UploadReason = "正在核算上传清单：Google 云端索引刷新中，完成后解锁"
		}
	case !in.RemoteSynced:
		if !in.ProviderOK && in.ProviderErr != "" {
			r.UploadReason = in.ProviderErr
		} else {
			r.UploadReason = "请先点击「刷新索引」完成 Google 云端索引与核对"
		}
	case !in.ProviderOK:
		if in.ProviderErr != "" {
			r.UploadReason = in.ProviderErr
		} else {
			r.UploadReason = "请先登录 Google 账号或导入云端索引"
		}
	default:
		r.UploadReady = true
	}

	switch {
	case in.RemoteRunning:
		if eta := fmtETA(in.RemoteETA); eta != "" {
			r.DownloadReason = "Google 云端索引刷新中（预计剩余 " + eta + "），完成后解锁"
		} else {
			r.DownloadReason = "Google 云端索引刷新中，完成后解锁"
		}
	case !in.ProviderOK && !in.RemoteSynced:
		if in.ProviderErr != "" {
			r.DownloadReason = in.ProviderErr
		} else {
			r.DownloadReason = "请先登录 Google 账号或导入云端索引"
		}
	case !in.RemoteSynced:
		r.DownloadReason = "请先点击「刷新索引」刷新 Google 云端索引"
	case hasLocal && in.SynoRunning:
		if in.SynoConfigured {
			r.DownloadReason = "群晖索引同步中，完成后再核对下载清单"
		} else {
			r.DownloadReason = "本地图库扫描中，完成后再核对下载清单"
		}
	case hasLocal && !in.SynoSynced:
		if in.SynoConfigured {
			r.DownloadReason = "请先完成群晖图库索引，避免重复下载本地已有照片"
		} else {
			r.DownloadReason = "请先扫描本地图库，避免重复下载本地已有照片"
		}
	default:
		r.DownloadReady = true
	}
	return r
}

// fmtETA mirrors Python _fmt_eta_short.
func fmtETA(seconds float64) string {
	if seconds <= 0 {
		return ""
	}
	if seconds < 60 {
		return fmt.Sprintf("%d 秒", int(seconds))
	}
	if seconds < 3600 {
		return fmt.Sprintf("%d 分钟", int(seconds/60))
	}
	return fmt.Sprintf("%d 小时", int(seconds/3600))
}

// CountUnhashed counts in-scope assets without a SHA1 and local unhashed assets
// that look like probable matches against pending/probable_dup remote items
// (matching Python synofoto.count_unhashed). Once all local assets are hashed,
// both counts reach 0 so readiness converges to Reconciled=true.
func CountUnhashed(ctx context.Context, reader *sql.DB, mounts []string, include, exclude []string) (int, int, error) {
	// P0: in-scope, not yet hashed
	where, args := Under(pathsMinimal(include, exclude), "rel")
	q1 := "SELECT COUNT(*) FROM assets WHERE deleted_at IS NULL AND source <> 'google_download' AND status <> 'ignored' AND (sha1 IS NULL OR sha1='') AND " + where
	var inScope int
	if err := reader.QueryRowContext(ctx, q1, args...).Scan(&inScope); err != nil {
		return 0, 0, err
	}
	// Fast check: if zero unhashed non-download assets exist, P1 is immediately 0.
	var totalUnhashed int
	if err := reader.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM assets WHERE deleted_at IS NULL AND source <> 'google_download' AND (sha1 IS NULL OR sha1='')").Scan(&totalUnhashed); err == nil && totalUnhashed == 0 {
		return inScope, 0, nil
	}
	// P1: unhashed local assets that may collide with remote pending/probable_dup items
	// or have duplicate local sizes. Computed O(N+M) in memory to avoid O(N*M) SQLite nested scans.
	remoteSizes := make(map[int64]struct{})
	remoteNames := make(map[string]struct{})
	var remoteTimes []float64

	rRows, err := reader.QueryContext(ctx,
		"SELECT size, LOWER(COALESCE(filename, '')), taken_at FROM remote_assets WHERE download_status IN ('pending','probable_dup')")
	if err != nil {
		return inScope, 0, err
	}
	for rRows.Next() {
		var sz sql.NullInt64
		var fn string
		var ta sql.NullFloat64
		if err := rRows.Scan(&sz, &fn, &ta); err != nil {
			_ = rRows.Close()
			return inScope, 0, err
		}
		if sz.Valid && sz.Int64 > 0 {
			remoteSizes[sz.Int64] = struct{}{}
		}
		remoteNames[fn] = struct{}{}
		if ta.Valid {
			remoteTimes = append(remoteTimes, ta.Float64)
		}
	}
	if err := rRows.Err(); err != nil {
		_ = rRows.Close()
		return inScope, 0, err
	}
	_ = rRows.Close()
	sort.Float64s(remoteTimes)

	dupSizes := make(map[int64]bool)
	dRows, err := reader.QueryContext(ctx,
		"SELECT size FROM assets WHERE deleted_at IS NULL AND size > 0 GROUP BY size HAVING COUNT(*) > 1")
	if err != nil {
		return inScope, 0, err
	}
	for dRows.Next() {
		var sz int64
		if err := dRows.Scan(&sz); err != nil {
			_ = dRows.Close()
			return inScope, 0, err
		}
		dupSizes[sz] = true
	}
	if err := dRows.Err(); err != nil {
		_ = dRows.Close()
		return inScope, 0, err
	}
	_ = dRows.Close()

	aRows, err := reader.QueryContext(ctx,
		"SELECT size, LOWER(COALESCE(name, '')), taken_at FROM assets WHERE deleted_at IS NULL AND source <> 'google_download' AND (sha1 IS NULL OR sha1='')")
	if err != nil {
		return inScope, 0, err
	}
	var dl int
	for aRows.Next() {
		var sz sql.NullInt64
		var name string
		var ta sql.NullFloat64
		if err := aRows.Scan(&sz, &name, &ta); err != nil {
			_ = aRows.Close()
			return inScope, 0, err
		}
		if sz.Valid && sz.Int64 > 0 {
			if dupSizes[sz.Int64] {
				dl++
				continue
			}
			if _, ok := remoteSizes[sz.Int64]; ok {
				dl++
				continue
			}
		}
		if _, ok := remoteNames[name]; ok {
			dl++
			continue
		}
		if ta.Valid && len(remoteTimes) > 0 {
			idx := sort.Search(len(remoteTimes), func(i int) bool {
				return remoteTimes[i] >= ta.Float64-2
			})
			if idx < len(remoteTimes) && remoteTimes[idx] <= ta.Float64+2 {
				dl++
			}
		}
	}
	if err := aRows.Err(); err != nil {
		_ = aRows.Close()
		return inScope, 0, err
	}
	_ = aRows.Close()
	return inScope, dl, nil
}

func pathsMinimal(include, exclude []string) []string {
	// assets under the library root: scope = include minus exclude
	out := make([]string, 0, len(include))
	for _, p := range include {
		blocked := false
		for _, e := range exclude {
			if e == "" {
				continue
			}
			if p == e || p == "" || len(p) > len(e) && p[:len(e)] == e && p[len(e)] == '/' {
				blocked = true
				break
			}
		}
		if !blocked {
			out = append(out, p)
		}
	}
	return out
}

// UnhashedCache caches counts for 2s (Python _unhashed_cache).
type UnhashedCache struct {
	key   string
	at    time.Time
	inSc  int
	inDl  int
	valid bool
}

func (c *UnhashedCache) Get(key string) (int, int, bool) {
	if c.valid && c.key == key && time.Since(c.at) < 2*time.Second {
		return c.inSc, c.inDl, true
	}
	return 0, 0, false
}

func (c *UnhashedCache) Set(key string, inScope, inDl int) {
	c.key, c.at, c.inSc, c.inDl, c.valid = key, time.Now(), inScope, inDl, true
}
