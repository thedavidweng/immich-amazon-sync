package syncer

import (
	"context"
	"errors"
	"time"

	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

type rule struct {
	scope      string
	album      string
	cursor     string
	generation int
	expected   int
	name       string
}

func (e *Engine) validateScopes(ctx context.Context) error {
	for _, id := range e.opts.AlbumIDs {
		scope := "album:" + id
		a, err := readRetry(ctx, func() (bridge.Album, error) { return e.source.Album(ctx, id) })
		if err == nil && (a.ID != id || a.Count < 0) {
			err = errors.New(bridge.Protocol)
		}
		if err != nil {
			return e.scanError(ctx, rule{scope: scope}, err)
		}
		tx, err := e.store.db.BeginTx(ctx, nil)
		if err != nil {
			return errors.New("storage_unavailable")
		}
		var expected int
		var complete bool
		err = tx.QueryRowContext(ctx, "SELECT expected,complete FROM rules WHERE account_id=? AND scope=?",
			e.opts.AccountID, scope).Scan(&expected, &complete)
		if err == nil && !complete && expected >= 0 && expected != a.Count {
			_, err = tx.ExecContext(ctx, `UPDATE rules SET generation=generation+1,cursor='',started_at=?
				WHERE account_id=? AND scope=?`, time.Now().UTC().Format(time.RFC3339Nano), e.opts.AccountID, scope)
			if err == nil {
				_, err = tx.ExecContext(ctx, "DELETE FROM scan_cursors WHERE account_id=? AND scope=?", e.opts.AccountID, scope)
			}
		}
		if err == nil {
			// Immich album counts exclude trashed assets, but a scan that
			// includes them returns both. Do not pin an expected count that
			// cannot be met while deletion propagation is enabled.
			expected := a.Count
			if e.opts.Deletions {
				expected = -1
			}
			_, err = tx.ExecContext(ctx, `UPDATE rules SET name=?,expected=? WHERE account_id=? AND scope=?`,
				a.Name, expected, e.opts.AccountID, scope)
		}
		if err == nil {
			err = tx.Commit()
		}
		_ = tx.Rollback()
		if err != nil {
			return errors.New("storage_unavailable")
		}
	}
	return nil
}

// configureRules activates exactly the scopes implied by the current mode.
// discovered reports whether this cycle read the complete accessible album
// listing. A bounded continuation keeps previously discovered rules active
// instead of stopping an in-flight album scan.
func (e *Engine) configureRules(ctx context.Context, restart bool) error {
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	id := e.opts.AccountID
	if !e.opts.Library {
		if _, err = tx.ExecContext(ctx, "UPDATE incremental SET active=0,error_code='' WHERE account_id=?", id); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, "UPDATE rules SET active=0 WHERE account_id=?", id); err != nil {
		return err
	}
	if e.opts.Library {
		if _, err = tx.ExecContext(ctx, `INSERT INTO rules(account_id,scope,album_id) VALUES(?,'library','')
			ON CONFLICT(account_id,scope) DO UPDATE SET active=1`, id); err != nil {
			return err
		}
	}
	// Discovery, not an explicit rule upsert, is the authority for the latest
	// complete accessible listing. In all_accessible mode a rule marked
	// album_inaccessible stays stopped and reported until a later listing
	// returns it, so an explicit album list cannot undo that evidence. An
	// explicit mode has no discovery, so the operator's choice is tried again.
	revive := 1
	if e.opts.AlbumSyncMode == bridge.AlbumSyncAllAccessible {
		revive = 0
	}
	for _, album := range e.opts.AlbumIDs {
		if _, err = tx.ExecContext(ctx, `INSERT INTO rules(account_id,scope,album_id,discovered) VALUES(?,?,?,1)
			ON CONFLICT(account_id,scope) DO UPDATE SET
			active=CASE WHEN ?=0 AND rules.error_code='album_inaccessible' THEN rules.active ELSE 1 END,
			discovered=CASE WHEN ?=0 AND rules.error_code='album_inaccessible' THEN rules.discovered ELSE 1 END,
			error_code=CASE WHEN ?=1 AND rules.error_code='album_inaccessible' THEN '' ELSE rules.error_code END`,
			id, "album:"+album, album, revive, revive, revive); err != nil {
			return err
		}
	}
	if e.opts.AlbumSyncMode == bridge.AlbumSyncAllAccessible {
		if _, err = tx.ExecContext(ctx, `UPDATE rules SET active=1
			WHERE account_id=? AND origin='discovered' AND discovered=1`, id); err != nil {
			return err
		}
	}
	var incomplete int
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM rules WHERE account_id=? AND active=1 AND complete=0", id).Scan(&incomplete); err != nil {
		return err
	}
	if incomplete == 0 && restart {
		_, err = tx.ExecContext(ctx, `UPDATE rules SET complete=0,generation=generation+1,cursor='',expected=-1,error_code=''
			WHERE account_id=? AND active=1`, id)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE rules SET started_at=? WHERE account_id=? AND active=1",
			time.Now().UTC().Format(time.RFC3339Nano), id); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM scan_cursors WHERE account_id=?", id)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM signals WHERE account_id=?", id); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, "UPDATE rules SET started_at=? WHERE account_id=? AND active=1 AND started_at=''",
		time.Now().UTC().Format(time.RFC3339Nano), id); err != nil {
		return err
	}
	return tx.Commit()
}
