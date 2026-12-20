package syncer

import (
	"context"
	"errors"

	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

type albumJob struct {
	scope, target, name, applied, state string
	generation, baseline, attempts      int
	complete                            bool
}

func (e *Engine) mirror(ctx context.Context) error {
	if !e.mirrorsAlbums() {
		return nil
	}
	_, err := e.store.db.ExecContext(ctx, `INSERT INTO albums(account_id,scope,name)
		SELECT account_id,scope,name FROM rules r WHERE account_id=? AND active=1 AND album_id!='' AND error_code=''
		ON CONFLICT(account_id,scope) DO UPDATE SET name=excluded.name`, e.opts.AccountID)
	if err != nil {
		return errors.New("storage_unavailable")
	}
	rows, err := e.store.db.QueryContext(ctx, `SELECT a.scope,target_id,a.name,applied_name,state,r.generation,baseline,a.attempts,r.complete
		FROM albums a JOIN rules r ON r.account_id=a.account_id AND r.scope=a.scope
		WHERE a.account_id=? AND r.active=1 AND r.error_code=''
		AND `+e.attemptLimit("a.")+` AND a.next_at<=?`, e.opts.AccountID, e.opts.Now().UnixMilli())
	if err != nil {
		return errors.New("storage_unavailable")
	}
	var jobs []albumJob
	for rows.Next() {
		var j albumJob
		if err = rows.Scan(&j.scope, &j.target, &j.name, &j.applied, &j.state, &j.generation, &j.baseline, &j.attempts, &j.complete); err != nil {
			break
		}
		jobs = append(jobs, j)
	}
	if err = errors.Join(err, rows.Err(), rows.Close()); err != nil {
		return errors.New("storage_unavailable")
	}
	var result error
	for _, j := range jobs {
		if err := e.mirrorAlbum(ctx, &j); err != nil {
			code := errorCode(err)
			j.attempts++
			_, dbErr := e.store.db.ExecContext(context.WithoutCancel(ctx), `UPDATE albums SET state=?,error_code=?,attempts=?,next_at=?
				WHERE account_id=? AND scope=?`, j.state, code, j.attempts,
				e.opts.Now().Add(e.retryDelay(j.attempts-1, err)).UnixMilli(), e.opts.AccountID, j.scope)
			if dbErr != nil {
				return errors.New("storage_unavailable")
			}
			result = e.accountError(ctx, err)
			if code == bridge.Authentication || code == bridge.Permission || ctx.Err() != nil {
				return result
			}
		}
	}
	return result
}

func explicitRejection(err error) bool {
	var remote *bridge.Error
	return errors.As(err, &remote) && (remote.Code == bridge.Authentication ||
		remote.Code == bridge.Permission || remote.Code == bridge.RateLimit)
}

func (e *Engine) mirrorAlbum(ctx context.Context, j *albumJob) error {
	if j.state == "creating" || j.state == "unconfirmed" {
		j.state = "unconfirmed"
		return errors.New("album_unconfirmed")
	}
	if j.target == "" {
		if _, err := e.store.db.ExecContext(ctx, "UPDATE albums SET state='creating' WHERE account_id=? AND scope=?",
			e.opts.AccountID, j.scope); err != nil {
			return errors.New("storage_unavailable")
		}
		j.state = "unconfirmed"
		id, err := e.target.CreateAlbum(ctx, j.name)
		if err != nil {
			if explicitRejection(err) {
				j.state = "pending"
				return err
			}
			return errors.New("album_unconfirmed")
		}
		if id == "" {
			return errors.New("album_unconfirmed")
		}
		// Only the ID returned from our own creation can establish ownership.
		if _, err = e.store.db.ExecContext(context.WithoutCancel(ctx), `UPDATE albums SET target_id=?,applied_name=?,state='confirmed'
			WHERE account_id=? AND scope=?`, id, j.name, e.opts.AccountID, j.scope); err != nil {
			return errors.New("storage_unavailable")
		}
		j.target, j.applied, j.state = id, j.name, "confirmed"
	}
	if j.name != j.applied {
		if err := e.target.RenameAlbum(ctx, j.target, j.name); err != nil {
			return err
		}
		if _, err := e.store.db.ExecContext(ctx, "UPDATE albums SET applied_name=? WHERE account_id=? AND scope=?",
			j.name, e.opts.AccountID, j.scope); err != nil {
			return errors.New("storage_unavailable")
		}
	}
	var outstanding int
	err := e.store.db.QueryRowContext(ctx, `SELECT count(*) FROM scope_assets m JOIN assets a ON a.account_id=m.account_id AND a.id=m.asset_id
		WHERE m.account_id=? AND m.scope=? AND m.generation=? AND (a.state NOT IN ('confirmed','existing','skipped','deleted') OR a.error_code='source_changed')`,
		e.opts.AccountID, j.scope, j.generation).Scan(&outstanding)
	if err != nil {
		return errors.New("storage_unavailable")
	}
	j.complete = j.complete && outstanding == 0
	desired, err := e.desiredMembers(ctx, j)
	if err != nil {
		return err
	}
	actual, err := readRetry(ctx, func() ([]string, error) { return e.target.AlbumMembers(ctx, j.target) })
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, id := range actual {
		if id == "" || seen[id] {
			return errors.New(bridge.Protocol)
		}
		seen[id] = true
	}
	if err := e.planMembers(ctx, j, desired, seen); err != nil {
		return err
	}
	if err := e.applyMembers(ctx, j, seen); err != nil {
		return err
	}
	if !j.complete {
		return nil
	}
	_, err = e.store.db.ExecContext(ctx, `UPDATE albums SET baseline=?,complete_generation=?,attempts=0,next_at=0,error_code=''
		WHERE account_id=? AND scope=?`, len(desired), j.generation, e.opts.AccountID, j.scope)
	if err != nil {
		return errors.New("storage_unavailable")
	}
	return nil
}

