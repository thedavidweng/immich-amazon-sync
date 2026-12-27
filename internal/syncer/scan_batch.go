package syncer

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

func (e *Engine) scanPage(ctx context.Context) (bool, error) {
	var r rule
	err := e.store.db.QueryRowContext(ctx, `SELECT scope,album_id,cursor,generation,expected,name FROM rules
		WHERE account_id=? AND active=1 AND complete=0 AND error_code='' ORDER BY scope LIMIT 1`,
		e.opts.AccountID).Scan(&r.scope, &r.album, &r.cursor, &r.generation, &r.expected, &r.name)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if r.album != "" && r.expected == -1 {
		album, err := readRetry(ctx, func() (bridge.Album, error) { return e.source.Album(ctx, r.album) })
		if err != nil {
			return false, e.scanError(ctx, r, err)
		}
		if album.ID != r.album || album.Count < 0 {
			return false, e.scanError(ctx, r, errors.New(bridge.Protocol))
		}
		if !e.opts.Deletions {
			r.expected = album.Count
		}
		r.name = album.Name
	}
	p, err := readRetry(ctx, func() (bridge.Page, error) {
		return e.source.Assets(ctx, bridge.Scope{
			AlbumID: r.album, Library: r.album == "", IncludeTrashed: e.opts.Deletions,
		}, r.cursor)
	})
	if err != nil {
		return false, e.scanError(ctx, r, err)
	}
	if len(p.Assets) > 1000 || len(p.Next) > 4096 || (len(p.Assets) == 0 && (p.Next != "" || r.cursor != "")) ||
		(p.Next != "" && p.Next == r.cursor) {
		return false, e.scanError(ctx, r, errors.New(bridge.Protocol))
	}
	if err := e.ingestPrewarm(ctx); err != nil {
		return false, err
	}
	assetIDs := newIngestIDSet(ingestAssetIDs(p.Assets))
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if err = e.ingestBatchIDs(ctx, tx, p.Assets, assetIDs); err != nil {
		_ = tx.Rollback()
		if errorCode(err) == bridge.Protocol {
			return false, e.scanError(ctx, r, errors.New(bridge.Protocol))
		}
		return false, err
	}
	shifted, err := e.ingestScopeBatchIDs(ctx, tx, r.scope, r.generation, assetIDs)
	if err != nil {
		return false, err
	}
	if shifted && r.album != "" && r.expected < 0 {
		// Without a pinned count a shifted page may also have skipped a member,
		// and album mirroring removes whatever this generation did not see.
		if _, err = tx.ExecContext(ctx, `UPDATE rules SET generation=generation+1,cursor='',complete=0
			WHERE account_id=? AND scope=?`, e.opts.AccountID, r.scope); err != nil {
			return false, err
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM scan_cursors WHERE account_id=? AND scope=?",
			e.opts.AccountID, r.scope); err != nil {
			return false, err
		}
		return true, tx.Commit()
	}
	if p.Next != "" {
		if _, err = tx.ExecContext(ctx, "INSERT INTO scan_cursors(account_id,scope,token) VALUES(?,?,?)",
			e.opts.AccountID, r.scope, p.Next); err != nil {
			_ = tx.Rollback()
			return false, e.scanError(ctx, r, errors.New(bridge.Protocol))
		}
	} else if r.expected >= 0 {
		var total int
		err = tx.QueryRowContext(ctx, `SELECT count(*) FROM scope_assets
			WHERE account_id=? AND scope=? AND generation=?`, e.opts.AccountID, r.scope, r.generation).Scan(&total)
		if err != nil {
			return false, err
		}
		if total != r.expected {
			_ = tx.Rollback()
			return false, e.scanError(ctx, r, errors.New(bridge.Protocol))
		}
	} else if r.album == "" && p.Next == "" && len(p.Assets) == 0 && r.cursor == "" {
		var prior int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM scope_assets WHERE account_id=? AND scope=?",
			e.opts.AccountID, r.scope).Scan(&prior); err != nil {
			return false, err
		}
		if prior > 0 {
			_ = tx.Rollback()
			return false, e.scanError(ctx, r, errors.New(bridge.Protocol))
		}
	}
	err = ingestExec(ctx, tx, e, ingestRulesUpdate,
		p.Next, r.expected, p.Next == "", r.name, p.Next == "", time.Now().UTC().Format(time.RFC3339Nano), e.opts.AccountID, r.scope)
	if err != nil {
		return false, err
	}
	return true, tx.Commit()
}
