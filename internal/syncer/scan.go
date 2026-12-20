package syncer

import (
	"context"
	"errors"
	"time"

	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

// exclusion classifies an Asset for durable, non-destructive exclusion. Source
// conditions win over policy rules so counts name the actual reason. A resolved
// Live Photo companion treats its hidden visibility as the pair mechanism and is
// exempt from the standalone media-type rule only.
func (e *Engine) exclusion(a bridge.Asset, companion bool) string {
	if companion {
		if a.ExcludedReason != "" && a.ExcludedReason != "hidden" {
			return sourceExclusion(a.ExcludedReason)
		}
		return e.companionExclusion(a)
	}
	if a.ExcludedReason != "" {
		return sourceExclusion(a.ExcludedReason)
	}
	return e.opts.Filters.Exclude(a)
}

func sourceExclusion(reason string) string {
	switch reason {
	case "hidden", "locked", "offline", "trashed", "unsupported_type",
		"external_library_checksum", "unknown_checksum_provenance":
		return reason
	}
	return "source_excluded"
}

func (e *Engine) scanError(ctx context.Context, r rule, err error) error {
	code := errorCode(err)
	_, dbErr := e.store.db.ExecContext(context.WithoutCancel(ctx), `UPDATE rules SET error_code=?,attempts=attempts+1,
		next_at=? WHERE account_id=? AND scope=?`, code,
		e.opts.Now().Add(e.retryDelay(4, err)).UnixMilli(), e.opts.AccountID, r.scope)
	if dbErr != nil {
		return dbErr
	}
	return errors.New(code)
}

func (e *Engine) finishScan(ctx context.Context) error {
	var unfinished, outstanding int
	err := e.store.db.QueryRowContext(ctx, `SELECT count(*) FROM rules WHERE account_id=? AND active=1 AND complete=0`,
		e.opts.AccountID).Scan(&unfinished)
	if err != nil {
		return err
	}
	err = e.store.db.QueryRowContext(ctx, `SELECT count(*) FROM assets a WHERE account_id=?
		AND (state NOT IN ('confirmed','existing','skipped','deleted') OR error_code='source_changed') AND `+e.eligibleSQL(),
		e.opts.AccountID).Scan(&outstanding)
	if err != nil || unfinished != 0 || outstanding != 0 {
		return err
	}
	if err = e.store.db.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM hints WHERE account_id=?)+
		(SELECT count(*) FROM incremental WHERE account_id=? AND (active=1 OR error_code!=''))`,
		e.opts.AccountID, e.opts.AccountID).Scan(&outstanding); err != nil || outstanding != 0 {
		return err
	}
	if e.mirrorsAlbums() {
		err = e.store.db.QueryRowContext(ctx, `SELECT count(*) FROM rules r LEFT JOIN albums a
			ON a.account_id=r.account_id AND a.scope=r.scope WHERE r.account_id=? AND r.active=1 AND r.album_id!=''
			AND r.error_code=''
			AND (a.target_id IS NULL OR a.target_id='' OR a.complete_generation!=r.generation OR a.error_code!='')`,
			e.opts.AccountID).Scan(&outstanding)
		if err != nil || outstanding != 0 {
			return err
		}
	}
	if e.favoritesOn() {
		err = e.store.db.QueryRowContext(ctx, `SELECT count(*) FROM favorites
			WHERE account_id=? AND state IN ('pending','failed','uncertain') AND `+favoriteEligibleSQL,
			e.opts.AccountID).Scan(&outstanding)
		if err != nil || outstanding != 0 {
			return err
		}
	}
	_, err = e.store.db.ExecContext(ctx, "UPDATE accounts SET last_success=?,error_code='' WHERE id=?",
		time.Now().UTC().Format(time.RFC3339Nano), e.opts.AccountID)
	return err
}
