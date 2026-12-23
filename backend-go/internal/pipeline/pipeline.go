// Package pipeline implements upload-unit building, library statistics and the
// readiness/reconciliation rules from Python app/catalog.py + app/services.py.
package pipeline

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"

	"gotohp-monitor/internal/catalog"
	"gotohp-monitor/internal/paths"
)

// Status sets mirrored from Python catalog.TODO / catalog.DONE.
var (
	todoStates = map[string]bool{"pending": true, "failed": true}
	doneStates = map[string]bool{"uploaded": true, "remote_duplicate": true}
)

// Asset is a row of the assets table.
type Asset struct {
	ID         int64  `json:"id"`
	Rel        string `json:"rel"`
	Dir        string `json:"dir"`
	Name       string `json:"name"`
	Ext        string `json:"ext"`
	Kind       string `json:"kind"`
	Size       int64  `json:"size"`
	Status     string `json:"status"`
	Reason     string `json:"reason"`
	LiveRole   string `json:"live_role"`
	LivePairID int64  `json:"live_pair_id"`
	DupOf      int64  `json:"dup_of"`
	MediaKey   string `json:"media_key"`
	LastError  string `json:"last_error"`
	Attempts   int    `json:"attempts"`
	UploadedAt string `json:"uploaded_at"`
	SynoItemID int64  `json:"syno_item_id"`
	Source     string `json:"source"`
}

// Unit is one upload unit: a plain file, or a Live Photo (still + video).
type Unit struct {
	Kind       string   `json:"kind"`
	Rels       []string `json:"rels"`
	AssetIDs   []int64  `json:"asset_ids"`
	PendingIDs []int64  `json:"pending_ids"`
	Size       int64    `json:"size"`
	Album      string   `json:"album"`
}

// Stats is the aggregate counter set (mirrors catalog._empty).
type Stats struct {
	Files      int64 `json:"files"`
	Size       int64 `json:"size"`
	Google     int64 `json:"google"`
	Queued     int64 `json:"queued"`
	QueuedSize int64 `json:"queued_size"`
	Excluded   int64 `json:"excluded"`
	Failed     int64 `json:"failed"`
	FailedSize int64 `json:"failed_size"`
	Duplicate  int64 `json:"duplicate"`
	Skipped    int64 `json:"skipped"`
	Ignored    int64 `json:"ignored"`
	Live       int64 `json:"live"`
}

// TotalStats adds the unit counters on top of Stats (library totals).
type TotalStats struct {
	Stats
	Units     int64 `json:"units"`
	LiveUnits int64 `json:"live_units"`
}

// Settings is the subset of settings the pipeline needs.
type Settings struct {
	UploadInclude []string
	UploadExclude []string
	IncludeVideo  bool
	LivePhotos    bool
	AlbumMode     string
}

func (s Settings) include() []string { return paths.Clean(s.UploadInclude) }
func (s Settings) exclude() []string { return paths.Clean(s.UploadExclude) }

// uploadExts is derived from the scanner's configured extension sets so the
// upload filter can never disagree with what the scan indexed (the two used to
// keep separate hard-coded copies).
func uploadExts(includeVideo bool) map[string]bool {
	photo, raw, video := catalog.Exts()
	exts := make(map[string]bool, len(photo)+len(raw)+len(video))
	for e := range photo {
		exts[e] = true
	}
	for e := range raw {
		exts[e] = true
	}
	if includeVideo {
		for e := range video {
			exts[e] = true
		}
	}
	return exts
}

// NormalizeExt strips the leading dot and lowercases, matching Python's
// media.extension() output which has no dot.
func NormalizeExt(ext string) string {
	return strings.ToLower(strings.TrimPrefix(ext, "."))
}

// LoadAssets reads the active assets scoped to the given mounts.
func LoadAssets(ctx context.Context, reader *sql.DB, mounts []string) ([]Asset, error) {
	where, args := Under(paths.Minimal(mounts), "rel")
	query := "SELECT id, rel, dir, name, ext, kind, size, status, reason, COALESCE(live_role,''), " +
		"COALESCE(live_pair_id,0), COALESCE(dup_of,0), COALESCE(media_key,''), COALESCE(last_error,''), " +
		"attempts, COALESCE(uploaded_at,''), COALESCE(syno_item_id,0), COALESCE(source,'synology') " +
		"FROM assets WHERE deleted_at IS NULL AND " + where + " ORDER BY rel"
	rows, err := reader.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Asset, 0, 32768)
	for rows.Next() {
		var a Asset
		if err := rows.Scan(&a.ID, &a.Rel, &a.Dir, &a.Name, &a.Ext, &a.Kind, &a.Size, &a.Status, &a.Reason,
			&a.LiveRole, &a.LivePairID, &a.DupOf, &a.MediaKey, &a.LastError, &a.Attempts,
			&a.UploadedAt, &a.SynoItemID, &a.Source); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// Under builds the SQL fragment "column under any prefix" (empty list = false).
func Under(prefixes []string, column string) (string, []any) {
	if len(prefixes) == 0 {
		return "0", nil
	}
	for _, p := range prefixes {
		if p == "" {
			return "1", nil
		}
	}
	parts := make([]string, 0, len(prefixes))
	params := make([]any, 0, len(prefixes)*3)
	for _, prefix := range prefixes {
		parts = append(parts, "("+column+" = ? OR ("+column+" >= ? AND "+column+" < ?))")
		params = append(params, prefix, prefix+"/", prefix+"0")
	}
	return "(" + strings.Join(parts, " OR ") + ")", params
}

// BuildUnits groups assets into upload units (plain file, or Live Photo pair).
func BuildUnits(rows []Asset, settings Settings, albums map[int64]string) []Unit {
	include, exclude := settings.include(), settings.exclude()
	if len(include) == 0 {
		return nil
	}
	exts := uploadExts(settings.IncludeVideo)
	live := settings.LivePhotos
	byID := make(map[int64]Asset, len(rows))
	for _, r := range rows {
		byID[r.ID] = r
	}
	selected := func(r Asset, ok bool) bool {
		if !ok {
			return false
		}
		return exts[NormalizeExt(r.Ext)] && paths.InScope(r.Rel, include, exclude)
	}
	used := map[int64]bool{}
	units := make([]Unit, 0, len(rows))
	for _, row := range rows {
		if used[row.ID] || !todoStates[row.Status] || row.Source == "google_download" {
			continue
		}
		members := []Asset{row}
		if live && row.LiveRole == "video" {
			still, ok := byID[row.LivePairID]
			if selected(still, ok) {
				if todoStates[still.Status] {
					continue // travels with its still photo
				}
				if doneStates[still.Status] {
					members = []Asset{still, row} // still is on Google; upload the video to complete the Live Photo
				} else if !exts[row.Ext] {
					continue
				}
			} else if !exts[NormalizeExt(row.Ext)] || !paths.InScope(row.Rel, include, exclude) {
				continue
			}
		} else {
			if !selected(row, true) {
				continue
			}
			if live && row.LiveRole == "still" {
				if video, ok := byID[row.LivePairID]; ok && !used[video.ID] && todoStates[video.Status] {
					members = append(members, video)
				}
			}
		}
		for _, m := range members {
			used[m.ID] = true
		}
		u := Unit{Kind: row.Kind, Rels: []string{}, AssetIDs: []int64{}, PendingIDs: []int64{}}
		if len(members) == 2 {
			u.Kind = "live"
		}
		for _, m := range members {
			u.Rels = append(u.Rels, m.Rel)
			u.AssetIDs = append(u.AssetIDs, m.ID)
			if todoStates[m.Status] {
				u.PendingIDs = append(u.PendingIDs, m.ID)
				u.Size += m.Size
			}
		}
		if len(albums) > 0 {
			for _, m := range members {
				if name, ok := albums[m.ID]; ok && name != "" {
					u.Album = name
					break
				}
			}
		}
		units = append(units, u)
	}
	return units
}

// AlbumMap returns asset_id -> album name (first album by sort_order wins).
func AlbumMap(ctx context.Context, reader *sql.DB) (map[int64]string, error) {
	rows, err := reader.QueryContext(ctx, "SELECT ai.asset_id, a.name FROM syno_album_items ai "+
		"JOIN syno_albums a ON a.id = ai.album_id ORDER BY a.sort_order, a.name, a.id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]string{}
	for rows.Next() {
		var id int64
		var name string
		if rows.Scan(&id, &name) == nil {
			if _, exists := out[id]; !exists {
				out[id] = name
			}
		}
	}
	return out, rows.Err()
}

// RowState classifies an asset for statistics.
func RowState(a Asset, queued map[int64]bool) string {
	switch {
	case doneStates[a.Status]:
		return "google"
	case a.Status == "duplicate" || a.Status == "failed" || a.Status == "skipped" || a.Status == "ignored":
		return a.Status
	default:
		if queued[a.ID] {
			return "queued"
		}
		return "excluded"
	}
}

// Snapshot is the in-memory catalog view used by all read APIs.
type Snapshot struct {
	Rows            []Asset
	ByID            map[int64]Asset
	Units           []Unit
	Queued          map[int64]bool
	Mounts          []string
	Total           TotalStats
	MountStats      map[string]Stats
	Kinds           map[string]int64
	SubtreeByDir    map[string]Stats
	LooseByDir      map[string]Stats
	KnownParentDirs map[string]bool
	AlbumMap        map[int64]string
}

func emptyStats() Stats { return Stats{} }

// add accumulates one asset into the stats bucket.
func add(agg *Stats, a Asset, state string) {
	agg.Files++
	agg.Size += a.Size
	switch state {
	case "queued":
		agg.Queued++
		agg.QueuedSize += a.Size
	case "google":
		agg.Google++
	case "excluded":
		agg.Excluded++
	case "failed":
		agg.Failed++
		agg.FailedSize += a.Size
	case "duplicate":
		agg.Duplicate++
	case "skipped":
		agg.Skipped++
	case "ignored":
		agg.Ignored++
	}
	if a.LiveRole == "still" {
		agg.Live++
	}
}

// BuildSnapshot assembles the full in-memory catalog snapshot.
func BuildSnapshot(rows []Asset, settings Settings, mounts []string, albums map[int64]string) *Snapshot {
	byID := make(map[int64]Asset, len(rows))
	for _, r := range rows {
		byID[r.ID] = r
	}
	var unitAlbums map[int64]string
	if settings.AlbumMode == "albums" && len(albums) > 0 {
		unitAlbums = albums
	}
	units := BuildUnits(rows, settings, unitAlbums)
	queued := map[int64]bool{}
	for _, u := range units {
		for _, id := range u.PendingIDs {
			queued[id] = true
		}
	}
	snap := &Snapshot{
		Rows: rows, ByID: byID, Units: units, Queued: queued, Mounts: mounts,
		MountStats: map[string]Stats{}, Kinds: map[string]int64{},
		SubtreeByDir: map[string]Stats{}, LooseByDir: map[string]Stats{},
		KnownParentDirs: map[string]bool{}, AlbumMap: albums,
	}
	ancestors := map[string][]string{"": {""}}
	for _, row := range rows {
		state := RowState(row, queued)
		add(&snap.Total.Stats, row, state)
		mount := row.Rel
		if i := strings.Index(row.Rel, "/"); i > 0 {
			mount = row.Rel[:i]
		}
		ms := snap.MountStats[mount]
		add(&ms, row, state)
		snap.MountStats[mount] = ms
		snap.Kinds[row.Kind]++
		d := row.Dir
		loose := snap.LooseByDir[d]
		add(&loose, row, state)
		snap.LooseByDir[d] = loose
		anc, ok := ancestors[d]
		if !ok {
			parts := strings.Split(d, "/")
			anc = []string{""}
			for i := 1; i <= len(parts); i++ {
				anc = append(anc, strings.Join(parts[:i], "/"))
			}
			ancestors[d] = anc
			for _, a := range anc[:len(anc)-1] {
				snap.KnownParentDirs[a] = true
			}
		}
		for _, a := range anc {
			st := snap.SubtreeByDir[a]
			add(&st, row, state)
			snap.SubtreeByDir[a] = st
		}
	}
	snap.Total.Units = int64(len(units))
	for _, u := range units {
		if u.Kind == "live" {
			snap.Total.LiveUnits++
		}
	}
	return snap
}

// Tree builds the folder tree view for the library API.
func (s *Snapshot) Tree(path string) []map[string]any {
	children := map[string]bool{}
	prefix := ""
	if path != "" {
		prefix = path + "/"
	}
	for dir := range s.SubtreeByDir {
		if dir == path || !strings.HasPrefix(dir, prefix) {
			continue
		}
		rest := strings.TrimPrefix(dir, prefix)
		if i := strings.Index(rest, "/"); i >= 0 {
			rest = rest[:i]
		}
		if rest != "" {
			children[rest] = true
		}
	}
	if path == "" {
		for _, m := range s.Mounts {
			if m != "" {
				children[m] = true
			}
		}
	}
	names := make([]string, 0, len(children))
	for c := range children {
		names = append(names, c)
	}
	sort.Strings(names)
	out := make([]map[string]any, 0, len(names))
	for _, name := range names {
		childPath := name
		if path != "" {
			childPath = path + "/" + name
		}
		st := s.SubtreeByDir[childPath]
		out = append(out, map[string]any{
			"path": childPath, "name": name, "has_children": len(s.SubtreeByDir) > 0 && hasChild(s, childPath),
			"stats": st, "upload": s.scopeState(childPath),
		})
	}
	return out
}

func hasChild(s *Snapshot, path string) bool {
	prefix := ""
	if path != "" {
		prefix = path + "/"
	}
	for dir := range s.SubtreeByDir {
		if dir != path && strings.HasPrefix(dir, prefix) {
			return true
		}
	}
	return false
}

// scopeState is filled by the caller (settings-dependent); kept separate for testability.
func (s *Snapshot) scopeState(path string) string { return "off" }

// Files returns the paginated file list for the library API.
func (s *Snapshot) Files(path, status, query string, page, size int) ([]map[string]any, int) {
	if size <= 0 {
		size = 100
	}
	if page < 1 {
		page = 1
	}
	qLower := strings.ToLower(query)
	filtered := make([]Asset, 0, len(s.Rows))
	for _, row := range s.Rows {
		if path != "" && row.Dir != path && !strings.HasPrefix(row.Dir, path+"/") {
			continue
		}
		st := RowState(row, s.Queued)
		if status == "live" {
			if row.LiveRole == "" {
				continue
			}
		} else if status != "" && st != status {
			continue
		}
		if qLower != "" && !strings.Contains(strings.ToLower(row.Name), qLower) {
			continue
		}
		filtered = append(filtered, row)
	}
	total := len(filtered)
	start := (page - 1) * size
	if start > total {
		start = total
	}
	end := start + size
	if end > total {
		end = total
	}
	out := make([]map[string]any, 0, end-start)
	for _, row := range filtered[start:end] {
		st := RowState(row, s.Queued)
		livePartner := ""
		if row.LivePairID > 0 {
			if p, ok := s.ByID[row.LivePairID]; ok {
				livePartner = p.Name
			}
		}
		dupOf := ""
		if row.DupOf > 0 {
			if p, ok := s.ByID[row.DupOf]; ok {
				dupOf = p.Rel
			}
		}
		out = append(out, map[string]any{
			"id": row.ID, "rel": row.Rel, "dir": row.Dir, "name": row.Name, "kind": row.Kind,
			"size": row.Size, "status": st, "state": st,
			"live_role": row.LiveRole, "live_partner": livePartner,
			"dup_of": dupOf, "reason": row.Reason, "error": row.LastError,
			"uploaded_at": row.UploadedAt, "syno_item_id": row.SynoItemID,
		})
	}
	return out, total
}

var _ = fmt.Sprintf
var _ = emptyStats
