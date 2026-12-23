package gphotos

import (
	"context"
	"time"
)

// ReconcileStrict performs only exact-identity matching (SHA1 or media key)
// between local pending/failed assets and the Google Photos cloud index.
// It is intended for verifying a specific upload 409 conflict: loose filename
// + size matching can produce false positives and silently lose an upload.
func (c *Client) ReconcileStrict(ctx context.Context) (ReconcileCounts, error) {
	var counts ReconcileCounts
	tx, err := c.writer.BeginTx(ctx, nil)
	if err != nil {
		return counts, err
	}
	defer func() { _ = tx.Rollback() }()

	stamp := time.Now().UTC().Format(time.RFC3339)
	changed := 0
	for _, stmt := range localReconcileSQL[:2] {
		if err := ctx.Err(); err != nil {
			return counts, err
		}
		res, err := tx.ExecContext(ctx, stmt, stamp)
		if err != nil {
			return counts, err
		}
		n, _ := res.RowsAffected()
		changed += int(n)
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
