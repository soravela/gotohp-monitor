package gphotos

import (
	"context"
	"database/sql"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	gpSuffixRe = regexp.MustCompile(`^(.+)_gp_([0-9a-fA-F]{6,})(?:-\d+)?(\.[^.]+)?$`)
	ymPrefixRe = regexp.MustCompile(`^(\d{4})/(\d{2})/`)
)

// ReconcileCounts reports what the remote/local reconciliation changed.
type ReconcileCounts struct {
	Exact        int `json:"exact"`
	Probable     int `json:"probable"`
	Pending      int `json:"pending"`
	LocalMarked  int `json:"local_marked"`
	LocalChanged int `json:"local_changed"`
}

// reconcileSQL mirrors Python app/gphotos_remote.py reconcile().
//
// Without it every photo that already exists locally stays "pending" and is
// downloaded again, wasting disk space and time.
var reconcileSQL = []string{
	// 1) Same SHA1 as a local asset (and that asset did not come from Google)
	`UPDATE remote_assets SET download_status = 'remote_duplicate',
		local_asset_id = (SELECT a.id FROM assets a WHERE a.sha1 = remote_assets.sha1 AND a.deleted_at IS NULL LIMIT 1),
		local_rel = (SELECT a.rel FROM assets a WHERE a.sha1 = remote_assets.sha1 AND a.deleted_at IS NULL LIMIT 1)
	 WHERE COALESCE(sha1,'') <> ''
	   AND (download_status IN ('pending','probable_dup') OR (download_status = 'remote_duplicate' AND local_asset_id IS NULL))
	   AND EXISTS (SELECT 1 FROM assets a WHERE a.sha1 = remote_assets.sha1 AND a.deleted_at IS NULL
	               AND a.source <> 'google_download')`,
	// 2) Same media key as a local asset
	`UPDATE remote_assets SET download_status = 'remote_duplicate',
		local_asset_id = (SELECT a.id FROM assets a WHERE a.media_key = remote_assets.media_key AND a.deleted_at IS NULL LIMIT 1),
		local_rel = (SELECT a.rel FROM assets a WHERE a.media_key = remote_assets.media_key AND a.deleted_at IS NULL LIMIT 1)
	 WHERE download_status IN ('pending','probable_dup')
	   AND EXISTS (SELECT 1 FROM assets a WHERE a.media_key = remote_assets.media_key AND a.deleted_at IS NULL
	               AND a.source <> 'google_download')`,
	// 3) Already downloaded before (SHA1 in the download ledger)
	`UPDATE remote_assets SET download_status = 'remote_duplicate',
		local_rel = COALESCE(local_rel, (SELECT l.rel FROM download_ledger l WHERE l.sha1 = remote_assets.sha1))
	 WHERE COALESCE(sha1,'') <> ''
	   AND (download_status IN ('pending','probable_dup') OR (download_status = 'remote_duplicate' AND local_rel IS NULL))
	   AND EXISTS (SELECT 1 FROM download_ledger l WHERE l.sha1 = remote_assets.sha1)`,
	// 4) Already downloaded before (media key in the download ledger)
	`UPDATE remote_assets SET download_status = 'remote_duplicate',
		local_rel = COALESCE(local_rel, (SELECT l.rel FROM download_ledger l WHERE l.media_key = remote_assets.media_key LIMIT 1))
	 WHERE download_status IN ('pending','probable_dup')
	   AND EXISTS (SELECT 1 FROM download_ledger l WHERE l.media_key = remote_assets.media_key)`,
	// 5) Exact filename + non-zero byte size match (handles Google Photos EXIF/re-encode SHA1 changes)
	`UPDATE remote_assets SET download_status = 'remote_duplicate',
		local_asset_id = (SELECT a.id FROM assets a WHERE a.deleted_at IS NULL AND a.name = remote_assets.filename AND a.size = remote_assets.size AND a.size > 0 LIMIT 1),
		local_rel = (SELECT a.rel FROM assets a WHERE a.deleted_at IS NULL AND a.name = remote_assets.filename AND a.size = remote_assets.size AND a.size > 0 LIMIT 1)
	 WHERE filename IS NOT NULL AND size > 0
	   AND (download_status IN ('pending','probable_dup') OR (download_status = 'remote_duplicate' AND local_asset_id IS NULL))
	   AND EXISTS (SELECT 1 FROM assets a WHERE a.deleted_at IS NULL
	               AND a.name = remote_assets.filename AND a.size = remote_assets.size AND a.size > 0)`,
	// 6) Same file name and a close capture time -> probably a duplicate
	`UPDATE remote_assets SET download_status = 'probable_dup'
	 WHERE download_status = 'pending' AND filename IS NOT NULL
	   AND COALESCE(last_error,'') <> 'manual_pending'
	   AND EXISTS (SELECT 1 FROM assets a WHERE a.deleted_at IS NULL AND a.name = remote_assets.filename
	               AND NOT (COALESCE(remote_assets.sha1,'') <> '' AND COALESCE(a.sha1,'') <> '' AND remote_assets.sha1 <> a.sha1)
	               AND (remote_assets.taken_at IS NULL OR a.taken_at IS NULL
	                    OR ABS(COALESCE(a.taken_at,0) - remote_assets.taken_at) <= 2))`,
}

// localReconcileSQL marks the local assets that already exist in the cloud.
var localReconcileSQL = []string{
	`UPDATE assets SET status = 'remote_duplicate', updated_at = ?,
		media_key = COALESCE(media_key, (SELECT r.media_key FROM remote_assets r WHERE r.sha1 = assets.sha1 LIMIT 1))
	 WHERE deleted_at IS NULL AND source <> 'google_download'
	   AND status IN ('pending','failed') AND COALESCE(sha1,'') <> ''
	   AND EXISTS (SELECT 1 FROM remote_assets r WHERE r.sha1 = assets.sha1)`,
	`UPDATE assets SET status = 'remote_duplicate', updated_at = ?
	 WHERE deleted_at IS NULL AND source <> 'google_download'
	   AND status IN ('pending','failed') AND media_key IS NOT NULL
	   AND EXISTS (SELECT 1 FROM remote_assets r WHERE r.media_key = assets.media_key)`,
	`UPDATE assets SET status = 'remote_duplicate', updated_at = ?,
		media_key = COALESCE(media_key, (SELECT r.media_key FROM remote_assets r WHERE r.filename = assets.name AND r.size = assets.size AND r.size > 0 LIMIT 1))
	 WHERE deleted_at IS NULL AND source <> 'google_download'
	   AND status IN ('pending','failed') AND name IS NOT NULL AND size > 0
	   AND EXISTS (SELECT 1 FROM remote_assets r WHERE r.filename = assets.name AND r.size = assets.size AND r.size > 0)`,
}

// Reconcile matches the remote index against the local library. It returns the
// resulting counts so the caller can refresh its snapshot.
func (c *Client) Reconcile(ctx context.Context) (ReconcileCounts, error) {
	return c.ReconcileWithProgress(ctx, nil)
}

// ReconcileWithProgress runs Reconcile inside a single transaction and reports
// step progress (0..totalSteps) for UI progress bars.
func (c *Client) ReconcileWithProgress(ctx context.Context, onStep func(step, total int)) (ReconcileCounts, error) {
	var counts ReconcileCounts
	totalSteps := len(reconcileSQL) + len(localReconcileSQL)
	if strings.Trim(strings.TrimSpace(c.env.DownloadMount), "/") != "" {
		totalSteps++
	}
	if onStep != nil {
		onStep(0, totalSteps)
	}
	tx, err := c.writer.BeginTx(ctx, nil)
	if err != nil {
		return counts, err
	}
	defer func() { _ = tx.Rollback() }()

	step := 0
	for _, stmt := range reconcileSQL {
		if err := ctx.Err(); err != nil {
			return counts, err
		}
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return counts, err
		}
		step++
		if onStep != nil {
			onStep(step, totalSteps)
		}
	}
	stamp := time.Now().UTC().Format(time.RFC3339)
	changed := 0
	for _, stmt := range localReconcileSQL {
		if err := ctx.Err(); err != nil {
			return counts, err
		}
		res, err := tx.ExecContext(ctx, stmt, stamp)
		if err != nil {
			return counts, err
		}
		n, _ := res.RowsAffected()
		changed += int(n)
		step++
		if onStep != nil {
			onStep(step, totalSteps)
		}
	}
	if strings.Trim(strings.TrimSpace(c.env.DownloadMount), "/") != "" {
		if err := ctx.Err(); err != nil {
			return counts, err
		}
		n, err := c.reconcileDownloadMount(ctx, tx, stamp)
		if err != nil {
			return counts, err
		}
		changed += n
		step++
		if onStep != nil {
			onStep(step, totalSteps)
		}
	}
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM remote_assets WHERE download_status='remote_duplicate'").Scan(&counts.Exact); err != nil {
		return counts, err
	}
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM remote_assets WHERE download_status='probable_dup'").Scan(&counts.Probable); err != nil {
		return counts, err
	}
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM remote_assets WHERE download_status='pending'").Scan(&counts.Pending); err != nil {
		return counts, err
	}
	if err := ctx.Err(); err != nil {
		return counts, err
	}
	if err := tx.Commit(); err != nil {
		return counts, err
	}
	counts.LocalMarked = changed
	counts.LocalChanged = changed
	return counts, nil
}

// reconcileDownloadMount matches Google-reencoded files under DownloadMount
// (e.g. FromGoogle/) whose local bytes/SHA1 differ from the cloud index, and
// backfills download_ledger so future refreshes stay deduplicated.
func (c *Client) reconcileDownloadMount(ctx context.Context, tx *sql.Tx, stamp string) (int, error) {
	dm := strings.Trim(strings.TrimSpace(c.env.DownloadMount), "/")
	if dm == "" {
		return 0, nil
	}
	type localCand struct {
		id   int64
		rel  string
		name string
		size int64
		sha1 string
	}
	var locals []localCand
	rows, err := tx.QueryContext(ctx,
		"SELECT id, rel, name, COALESCE(size,0), COALESCE(sha1,'') FROM assets "+
			"WHERE deleted_at IS NULL AND status IN ('pending','failed') AND rel LIKE ?",
		dm+"/%")
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var lc localCand
		if err := rows.Scan(&lc.id, &lc.rel, &lc.name, &lc.size, &lc.sha1); err == nil {
			locals = append(locals, lc)
		}
	}
	_ = rows.Close()
	if len(locals) == 0 {
		return 0, nil
	}

	upsertLedger := func(key, mk, filename, rel string, sz int64) error {
		if key == "" {
			return nil
		}
		_, err := tx.ExecContext(ctx,
			"INSERT INTO download_ledger (sha1, media_key, filename, rel, size, created_at) VALUES (?,?,?,?,?,?) "+
				"ON CONFLICT(sha1) DO UPDATE SET media_key=excluded.media_key, rel=excluded.rel, size=excluded.size",
			key, mk, filename, rel, sz, stamp)
		return err
	}

	marked := 0
	for _, a := range locals {
		if err := ctx.Err(); err != nil {
			return marked, err
		}
		var mk, rSha1, rFilename string

		// Rule A: conflict-renamed `<stem>_gp_<6+hex>(-N).<ext>` matches remote SHA1 prefix.
		if m := gpSuffixRe.FindStringSubmatch(a.name); len(m) == 4 {
			origName := m[1] + m[3]
			shaPrefix := strings.ToLower(m[2])
			_ = tx.QueryRowContext(ctx,
				"SELECT media_key, COALESCE(sha1,''), COALESCE(filename,'') FROM remote_assets "+
					"WHERE LOWER(COALESCE(sha1,'')) LIKE ? "+
					"ORDER BY (LOWER(COALESCE(filename,'')) = LOWER(?)) DESC LIMIT 1",
				shaPrefix+"%", origName).Scan(&mk, &rSha1, &rFilename)
		}

		// Rule B: filename match under DownloadMount/YYYY/MM/ (prefer matching month +/- 24h,
		// or unique filename match when only one remote row shares the name).
		if mk == "" {
			sub := strings.TrimPrefix(a.rel, dm+"/")
			var hasYM bool
			var monthStart, monthEnd int64
			if ym := ymPrefixRe.FindStringSubmatch(sub); len(ym) == 3 {
				yr, err1 := strconv.Atoi(ym[1])
				mo, err2 := strconv.Atoi(ym[2])
				if err1 == nil && err2 == nil && mo >= 1 && mo <= 12 {
					hasYM = true
					start := time.Date(yr, time.Month(mo), 1, 0, 0, 0, 0, time.UTC)
					monthStart = start.Add(-24 * time.Hour).Unix()
					monthEnd = start.AddDate(0, 1, 0).Add(24 * time.Hour).Unix()
				}
			}
			type remoteCand struct {
				mk       string
				sha1     string
				filename string
				takenAt  int64
			}
			var cands []remoteCand
			rRows, qerr := tx.QueryContext(ctx,
				"SELECT media_key, COALESCE(sha1,''), COALESCE(filename,''), COALESCE(taken_at,0) FROM remote_assets "+
					"WHERE LOWER(COALESCE(filename,'')) = LOWER(?)",
				a.name)
			if qerr == nil {
				for rRows.Next() {
					var rc remoteCand
					if rRows.Scan(&rc.mk, &rc.sha1, &rc.filename, &rc.takenAt) == nil {
						cands = append(cands, rc)
					}
				}
				_ = rRows.Close()
			}
			if hasYM {
				for _, rc := range cands {
					if rc.takenAt >= monthStart && rc.takenAt <= monthEnd {
						mk, rSha1, rFilename = rc.mk, rc.sha1, rc.filename
						break
					}
				}
			}
			if mk == "" && len(cands) == 1 {
				mk, rSha1, rFilename = cands[0].mk, cands[0].sha1, cands[0].filename
			}
		}

		if mk == "" {
			// Final fallback: any remaining local asset inside DownloadMount is, by
			// definition, a file that came back from Google. Marking it as a remote
			// duplicate prevents accidental re-upload/redownload after a clean DB
			// rebuild when the cloud index has since dropped or renamed the item.
			if _, err := tx.ExecContext(ctx,
				"UPDATE assets SET status='remote_duplicate', reason='google_download', updated_at=? WHERE id=?",
				stamp, a.id); err != nil {
				return marked, err
			}
			if a.sha1 != "" {
				if err := upsertLedger(a.sha1, "", a.name, a.rel, a.size); err != nil {
					return marked, err
				}
			}
			marked++
			continue
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE assets SET status='remote_duplicate', media_key=COALESCE(media_key, ?), updated_at=? WHERE id=?",
			mk, stamp, a.id); err != nil {
			return marked, err
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE remote_assets SET download_status='remote_duplicate', "+
				"local_asset_id=COALESCE(local_asset_id, ?), local_rel=COALESCE(local_rel, ?) "+
				"WHERE media_key=? AND download_status IN ('pending','probable_dup')",
			a.id, a.rel, mk); err != nil {
			return marked, err
		}
		remoteKey := rSha1
		if remoteKey == "" {
			remoteKey = "mk:" + mk
		}
		if err := upsertLedger(remoteKey, mk, rFilename, a.rel, a.size); err != nil {
			return marked, err
		}
		if a.sha1 != "" && a.sha1 != remoteKey {
			if err := upsertLedger(a.sha1, mk, a.name, a.rel, a.size); err != nil {
				return marked, err
			}
		}
		marked++
	}
	return marked, nil
}

// cleanupStaleAndRestore removes the remote rows that disappeared from the
// cloud and restores the local assets that depended on them (Python
// _cleanup_stale_and_restore).
//
// A full refresh stamps every live row with "now"; rows whose stamp is older
// were not seen in this refresh, which means Google deleted them. Their local
// assets go back to "pending" so they will be considered for upload again.
func (c *Client) cleanupStaleAndRestore(ctx context.Context, stamp string) (staleDeleted, localRestored int, err error) {
	// Both statements must succeed together: deleting the stale remote rows
	// without restoring the local assets would leave them stuck as
	// "remote_duplicate" (nothing left to undo it on a later run).
	tx, err := c.writer.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx,
		"DELETE FROM remote_assets WHERE synced_at < ? AND download_status <> 'done'", stamp)
	if err != nil {
		return 0, 0, err
	}
	n, _ := res.RowsAffected()
	staleDeleted = int(n)
	if staleDeleted == 0 {
		return 0, 0, tx.Commit()
	}
	res2, err := tx.ExecContext(ctx,
		"UPDATE assets SET status = 'pending', reason = 'new', media_key = NULL, updated_at = ? "+
			"WHERE deleted_at IS NULL AND source <> 'google_download' AND status = 'remote_duplicate' "+
			"AND (sha1 IS NULL OR NOT EXISTS (SELECT 1 FROM remote_assets r WHERE r.sha1 = assets.sha1)) "+
			"AND (media_key IS NULL OR NOT EXISTS (SELECT 1 FROM remote_assets r WHERE r.media_key = assets.media_key)) "+
			"AND (sha1 IS NULL OR NOT EXISTS (SELECT 1 FROM download_ledger l WHERE l.sha1 = assets.sha1))",
		stamp)
	if err != nil {
		return 0, 0, err
	}
	n2, _ := res2.RowsAffected()
	if err := tx.Commit(); err != nil {
		return 0, 0, err
	}
	return staleDeleted, int(n2), nil
}

var _ = sql.ErrNoRows
