package syncer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

// favoriteBatch bounds one favorite pass so an explicit run stays bounded even
// when a whole library becomes favorite at once. Remaining work persists.
const favoriteBatch = 64

// favoriteAuditBatch bounds the periodic drift re-read. Each settled node is
// re-read at most once per favoriteAuditInterval, oldest first, so an outage or
// restart converges without a retry storm and without reading the whole library
// on every pass.
const favoriteAuditBatch = 16

// favoriteAuditInterval spaces those re-reads. It is the slowest loop that can
// notice a manual change on the Amazon side.
const favoriteAuditInterval = 6 * time.Hour

const (
	favoriteNone      = "none"
	favoriteUnknown   = "unknown"
	favoritePending   = "pending"
	favoriteApplied   = "applied"
	favoritePreserved = "preserved"
	favoriteConflict  = "conflict"
	favoriteFailed    = "failed"
	favoriteUncertain = "uncertain"
)

// sharedTargetConflict is the finite code for contradictory favorite intent
// recorded by two local Accounts that resolve to the same Amazon identity. Both
// accounts stop writing until one of them changes its source wish.
const sharedTargetConflict = "shared_target_conflict"

// favoriteIntentSQL selects rows that carry an explicit source decision. A
// withdrawn intent (favorites off) or an absent source field is not an opinion
// and cannot conflict with a peer account.
const favoriteIntentSQL = `state NOT IN ('none','unknown','preserved')`

// favoriteEligibleSQL gates per-node favorite work on at least one mapping in a
// settled media state. Trashed (delete_pending), Deleted and Unconfirmed
// mappings never authorize a favorite write or a drift read.
const favoriteEligibleSQL = `EXISTS(SELECT 1 FROM assets a WHERE a.account_id=favorites.account_id
	AND a.node_id=favorites.node_id AND a.state IN ('confirmed','existing'))`

func (e *Engine) favoritesOn() bool {
	return e.opts.Favorites == "add_only" || e.opts.Favorites == "mirror"
}

// favoriteMirror reports whether the source is authoritative enough to clear a
// star. add_only never issues an unstar.
func (e *Engine) favoriteMirror() bool { return e.opts.Favorites == "mirror" }

// favoriteMode is the effective setting reported in status.
func (e *Engine) favoriteMode() string {
	if e.favoritesOn() {
		return e.opts.Favorites
	}
	return "off"
}

// favoriteAuthority explains who may clear a star: add-only never does, mirror
// clears only stars this service applied, and takeover also clears manual ones.
func (e *Engine) favoriteAuthority() string {
	switch {
	case e.opts.Favorites == "add_only":
		return "star_only"
	case e.favoriteMirror() && e.opts.FavoriteTakeover:
		return "takeover"
	case e.favoriteMirror():
		return "source_applied"
	}
	return ""
}

// refreshFavorites derives one durable desired state per verified node from the
// explicit source favorite presence. Several assets or albums sharing a node
// collapse to a single row and therefore one write and one outcome. Absent
// source presence is unknown and never authorizes an unstar. A star this
// service did not apply is preserved unless takeover is recorded.
func (e *Engine) refreshFavorites(ctx context.Context) error {
	now := e.opts.Now()
	if !e.favoritesOn() {
		// Disabling stops new writes without unstaring. The ownership and
		// observation history stays, so re-enabling can still clear only stars
		// this service applied.
		_, err := e.store.db.ExecContext(ctx, `UPDATE favorites SET desired=0,state='none',
			attempts=0,next_at=0,error_code='',updated_at=? WHERE account_id=?`,
			now.UTC().Format(time.RFC3339Nano), e.opts.AccountID)
		if err != nil {
			return errors.New("storage_unavailable")
		}
		return nil
	}
	mirror := e.favoriteMirror()
	// add_only has nothing to do for an explicitly non-favorite node. mirror
	// performs one bounded baseline read so status can show the remote value
	// before it decides whether the star belongs to this service.
	settled := favoriteNone
	if mirror {
		settled = favoritePending
	}
	_, err := e.store.db.ExecContext(ctx, `INSERT INTO favorites(account_id,node_id,desired,state,updated_at)
		SELECT account_id,node_id,
			CASE WHEN max(favorite)=1 THEN 1 ELSE 0 END,
			CASE WHEN max(favorite)=1 THEN 'pending'
				WHEN min(favorite)=0 THEN ?
				ELSE 'unknown' END,
			?
		FROM assets WHERE account_id=? AND node_id!='' AND state IN ('confirmed','existing')
		GROUP BY account_id,node_id
		ON CONFLICT(account_id,node_id) DO UPDATE SET
			desired=excluded.desired,
			state=CASE
				WHEN excluded.state='unknown' THEN 'unknown'
				WHEN favorites.state IN ('pending','failed','uncertain') THEN favorites.state
				WHEN excluded.desired=1 THEN CASE WHEN favorites.observed=1 THEN 'applied' ELSE 'pending' END
				WHEN favorites.observed=0 THEN 'none'
				WHEN favorites.observed=1 THEN CASE WHEN ? OR (? AND favorites.applied=1)
					THEN 'pending' ELSE 'preserved' END
				WHEN ? THEN 'pending'
				ELSE 'none' END,
			updated_at=excluded.updated_at`,
		settled, now.UTC().Format(time.RFC3339Nano), e.opts.AccountID,
		e.opts.FavoriteTakeover, mirror, mirror)
	if err != nil {
		return errors.New("storage_unavailable")
	}
	// Settled rows carry no retry state; their next read is the audit schedule.
	_, err = e.store.db.ExecContext(ctx, `UPDATE favorites SET attempts=0,next_at=0,error_code=''
		WHERE account_id=? AND state IN ('applied','none','preserved','unknown')`, e.opts.AccountID)
	if err != nil {
		return errors.New("storage_unavailable")
	}
	return e.markFavoriteConflicts(ctx)
}

// markFavoriteConflicts blocks writes for a node two local Accounts both claim
// with contradictory intent. The conflict is derived, never sticky: a withdrawn
// peer intent returns the row to normal work on the next pass.
func (e *Engine) markFavoriteConflicts(ctx context.Context) error {
	now := e.opts.Now().UTC().Format(time.RFC3339Nano)
	// Only a live peer mapping gives that account a writable intent; a stale
	// row whose media became ineligible can never write and must not block this
	// account's legitimate work.
	const peer = `SELECT 1 FROM favorites other
		JOIN accounts mine ON mine.id=favorites.account_id
		JOIN accounts theirs ON theirs.id=other.account_id
		WHERE other.account_id<>favorites.account_id AND other.node_id=favorites.node_id
		AND other.state NOT IN ('none','unknown','preserved') AND other.desired<>favorites.desired
		AND mine.target_identity!='' AND theirs.target_identity=mine.target_identity
		AND EXISTS(SELECT 1 FROM assets peer WHERE peer.account_id=other.account_id
			AND peer.node_id=other.node_id AND peer.state IN ('confirmed','existing'))`
	_, err := e.store.db.ExecContext(ctx, `UPDATE favorites SET state='conflict',
		error_code='shared_target_conflict',attempts=0,next_at=0,updated_at=?
		WHERE account_id=? AND `+favoriteIntentSQL+` AND `+favoriteEligibleSQL+`
		AND EXISTS (`+peer+`)`, now, e.opts.AccountID)
	if err != nil {
		return errors.New("storage_unavailable")
	}
	// The peer no longer contradicts this row: re-derive the settled state so
	// the row is either due again or visibly preserved.
	_, err = e.store.db.ExecContext(ctx, `UPDATE favorites SET error_code='',attempts=0,next_at=0,
		state=CASE WHEN desired=1 THEN CASE WHEN observed=1 THEN 'applied' ELSE 'pending' END
			WHEN observed=0 THEN 'none'
			WHEN observed=1 AND NOT (?) AND applied=0 THEN 'preserved'
			ELSE 'pending' END,
		updated_at=?
		WHERE account_id=? AND state='conflict' AND NOT EXISTS (`+peer+`)`,
		e.opts.FavoriteTakeover, now, e.opts.AccountID)
	if err != nil {
		return errors.New("storage_unavailable")
	}
	// A row that left the conflict through the source refresh must not keep the
	// blocking marker, or its fresh intent could never be applied.
	_, err = e.store.db.ExecContext(ctx, `UPDATE favorites SET error_code=''
		WHERE account_id=? AND error_code='shared_target_conflict' AND state<>'conflict'`,
		e.opts.AccountID)
	if err != nil {
		return errors.New("storage_unavailable")
	}
	return nil
}

// sweepFavorites refreshes desired state and settles a bounded batch of due
// nodes plus a bounded drift audit. Every attempt begins with an authoritative
// remote read, so a lost or timed-out mutation is retried only after the node
// has been re-read. Media is never uploaded or mutated here.
func (e *Engine) sweepFavorites(ctx context.Context) error {
	if err := e.refreshFavorites(ctx); err != nil {
		return err
	}
	if !e.favoritesOn() {
		return nil
	}
	due, err := e.dueFavorites(ctx)
	if err != nil {
		return err
	}
	var firstErr error
	conflicts, err := e.favoriteConflicts(ctx)
	if err != nil {
		return err
	}
	if conflicts > 0 {
		firstErr = errors.New(sharedTargetConflict)
	}
	if err := e.auditFavorites(ctx); err != nil {
		return err
	}
	// Independent nodes reconcile concurrently; every outcome is attributed
	// to its own row and the first error in due order is returned.
	if err := e.reconcileApplyFavorites(ctx, due); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

type pendingFavorite struct {
	nodeID   string
	desired  bool
	applied  bool
	attempts int
}

// dueFavorites returns the bounded set of rows with a read or write pending.
// Shared-target conflicts are never due and therefore never write.
func (e *Engine) dueFavorites(ctx context.Context) ([]pendingFavorite, error) {
	rows, err := e.store.db.QueryContext(ctx, `SELECT node_id,desired,applied,attempts FROM favorites
		WHERE account_id=? AND state IN ('pending','failed','uncertain') AND `+e.attemptLimit("")+`
		AND next_at<=? AND error_code<>'shared_target_conflict' AND `+favoriteEligibleSQL+`
		ORDER BY next_at,node_id LIMIT ?`, e.opts.AccountID, e.opts.Now().UnixMilli(), favoriteBatch)
	if err != nil {
		return nil, errors.New("storage_unavailable")
	}
	due, err := scanFavorites(rows)
	if err != nil {
		return nil, errors.New("storage_unavailable")
	}
	return due, nil
}

// auditFavorites re-reads a bounded, oldest-first slice of settled nodes. A
// star the source still wants is repaired; takeover also re-checks nodes the
// source cleared, because a manual star reappearing there is drift too.
func (e *Engine) auditFavorites(ctx context.Context) error {
	before := e.opts.Now().Add(-favoriteAuditInterval).UnixMilli()
	rows, err := e.store.db.QueryContext(ctx, `SELECT node_id,desired,applied,0 FROM favorites
		WHERE account_id=? AND state IN ('applied','none') AND checked_at<=? AND (desired=1 OR ?)
		AND error_code<>'shared_target_conflict' AND `+favoriteEligibleSQL+`
		ORDER BY checked_at,node_id LIMIT ?`,
		e.opts.AccountID, before, e.opts.FavoriteTakeover, favoriteAuditBatch)
	if err != nil {
		return errors.New("storage_unavailable")
	}
	due, err := scanFavorites(rows)
	if err != nil {
		return errors.New("storage_unavailable")
	}
	return e.reconcileApplyFavorites(ctx, due)
}

func scanFavorites(rows *sql.Rows) ([]pendingFavorite, error) {
	var due []pendingFavorite
	for rows.Next() {
		var item pendingFavorite
		if err := rows.Scan(&item.nodeID, &item.desired, &item.applied, &item.attempts); err != nil {
			rows.Close()
			return nil, err
		}
		due = append(due, item)
	}
	err := errors.Join(rows.Err(), rows.Close())
	return due, err
}

// favoriteConflicts reports how many rows are blocked by a shared-target
// conflict.
func (e *Engine) favoriteConflicts(ctx context.Context) (int, error) {
	var count int
	if err := e.store.db.QueryRowContext(ctx, `SELECT count(*) FROM favorites
		WHERE account_id=? AND error_code='shared_target_conflict'`, e.opts.AccountID).Scan(&count); err != nil {
		return 0, errors.New("storage_unavailable")
	}
	return count, nil
}

// reconcileFavoriteOutcome is the durable write one reconciled node earned.
// Remote verification and mutation happen in the parallel phase; the outcome
// is a single self-contained UPDATE written as soon as its node finishes.
type reconcileFavoriteOutcome struct {
	item     pendingFavorite
	write    bool
	settle   bool
	observed bool
	applied  bool
	state    string
	err      error
}

// reconcileFavoriteRemote reconciles one node from an authoritative read.
// Authority for an unstar is durable: the star must have been applied by this
// service, or the account must have recorded takeover. A fresh explicit-true
// read is always required before the mutation, so a stale belief cannot clear
// a star.
func (e *Engine) reconcileFavoriteRemote(ctx context.Context, item pendingFavorite, evidence favoriteEvidence) reconcileFavoriteOutcome {
	out := reconcileFavoriteOutcome{item: item}
	if evidence.err != nil {
		out.err = evidence.err
		return out
	}
	if !evidence.ok {
		return out
	}
	out.write = true
	content := evidence.content
	settle := func(observed, applied bool, state string) reconcileFavoriteOutcome {
		out.settle, out.observed, out.applied, out.state = true, observed, applied, state
		return out
	}
	fail := func(err error) reconcileFavoriteOutcome {
		out.err = err
		return out
	}
	observed, err := readRetry(ctx, func() (bool, error) {
		return e.target.ReadFavorite(ctx, content, item.nodeID)
	})
	if err != nil {
		return fail(err)
	}
	if observed == item.desired {
		if item.desired {
			// Ownership is never promoted by a read: a manually starred node
			// stays outside this service's unstar authority.
			return settle(true, item.applied, favoriteApplied)
		}
		return settle(false, false, favoriteNone)
	}
	if !item.desired {
		if !e.opts.FavoriteTakeover && !item.applied {
			return settle(true, false, favoritePreserved)
		}
		if err := e.target.SetFavorite(ctx, content, item.nodeID, false); err != nil {
			return fail(err)
		}
		return settle(false, false, favoriteNone)
	}
	if err := e.target.SetFavorite(ctx, content, item.nodeID, true); err != nil {
		return fail(err)
	}
	return settle(true, true, favoriteApplied)
}

// reconcileApplyFavorites runs the remote phase of every due node with
// bounded concurrency. Their durable outcomes are then written in one
// transaction; cancellation never blocks that write.
func (e *Engine) reconcileApplyFavorites(ctx context.Context, due []pendingFavorite) error {
	if len(due) == 0 {
		return nil
	}
	errCtx := context.WithoutCancel(ctx)
	contents, err := e.favoriteContents(ctx, due)
	if err != nil {
		return err
	}
	outcomes := reconcileParallelOutcomes(ctx, due, reconcileWorkers,
		func(ctx context.Context, item pendingFavorite) reconcileFavoriteOutcome {
			return e.reconcileFavoriteRemote(ctx, item, contents[item.nodeID])
		})
	if err := e.writeFavoriteOutcomes(errCtx, outcomes); err != nil {
		return err
	}
	var firstErr error
	for _, out := range outcomes {
		if out.err == nil {
			continue
		}
		if firstErr == nil {
			firstErr = out.err
		}
		code := errorCode(out.err)
		if code == bridge.Authentication || code == bridge.Permission {
			return e.accountError(ctx, out.err)
		}
	}
	if firstErr != nil {
		return errors.New(errorCode(firstErr))
	}
	return nil
}

type favoriteEvidence struct {
	content bridge.Content
	ok      bool
	err     error
}

// favoriteContents loads the single authoritative media mapping for every due
// node in one indexed query. The first confirmed row wins exactly as the old
// per-node probe did; absent mappings simply perform no write.
func (e *Engine) favoriteContents(ctx context.Context, due []pendingFavorite) (map[string]favoriteEvidence, error) {
	ids := make([]string, len(due))
	for i, item := range due {
		ids[i] = item.nodeID
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return nil, errors.New("storage_unavailable")
	}
	rows, err := e.store.db.QueryContext(ctx, `SELECT node_id,md5,size,metadata FROM (
		SELECT a.node_id,a.md5,a.size,a.metadata,
			row_number() OVER (PARTITION BY a.node_id ORDER BY (a.state='confirmed') DESC,a.id) AS row_number
		FROM assets a JOIN json_each(?) wanted ON wanted.value=a.node_id
		WHERE a.account_id=? AND a.state IN ('confirmed','existing')
	) WHERE row_number=1`, string(encoded), e.opts.AccountID)
	if err != nil {
		return nil, errors.New("storage_unavailable")
	}
	contents := make(map[string]favoriteEvidence, len(due))
	for rows.Next() {
		var nodeID, digest, metadata string
		var size int64
		if err = rows.Scan(&nodeID, &digest, &size, &metadata); err != nil {
			break
		}
		var asset bridge.Asset
		if err = json.Unmarshal([]byte(metadata), &asset); err != nil {
			contents[nodeID] = favoriteEvidence{err: errors.New("storage_unavailable")}
			err = nil
			continue
		}
		contents[nodeID] = favoriteEvidence{ok: true, content: bridge.Content{
			Name: asset.Name, MIME: asset.MIME, MD5: digest, Size: size,
			TakenAt: asset.TakenAt, ParentID: e.opts.ParentID,
		}}
	}
	if err = errors.Join(err, rows.Err(), rows.Close()); err != nil {
		return nil, errors.New("storage_unavailable")
	}
	return contents, nil
}

func appendJSONInt(payload []byte, value int64) []byte {
	return strconv.AppendInt(payload, value, 10)
}

func appendJSONString(payload []byte, value string) []byte {
	const hexDigits = "0123456789abcdef"
	payload = append(payload, '"')
	start := 0
	for i := 0; i < len(value); {
		c := value[i]
		if c < utf8.RuneSelf {
			if c >= 0x20 && c != '"' && c != '\\' {
				i++
				continue
			}
			payload = append(payload, value[start:i]...)
			switch c {
			case '"', '\\':
				payload = append(payload, '\\', c)
			case '\n':
				payload = append(payload, '\\', 'n')
			case '\r':
				payload = append(payload, '\\', 'r')
			case '\t':
				payload = append(payload, '\\', 't')
			default:
				payload = append(payload, '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&0xf])
			}
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRuneInString(value[i:])
		if r == utf8.RuneError && size == 1 {
			payload = append(payload, value[start:i]...)
			payload = append(payload, '\\', 'u', 'f', 'f', 'f', 'd')
			i++
			start = i
			continue
		}
		i += size
	}
	payload = append(payload, value[start:]...)
	return append(payload, '"')
}

// writeFavoriteOutcomes persists the whole parallel batch atomically. Failure
// rows keep prior checked_at and ownership evidence; -2 is an update-only
// sentinel because observed uses -1 for unknown.
func (e *Engine) writeFavoriteOutcomes(ctx context.Context, outcomes []reconcileFavoriteOutcome) error {
	now := e.opts.Now()
	updated := now.UTC().Format(time.RFC3339Nano)
	checked := now.UnixMilli()
	payload := make([]byte, 1, len(outcomes)*96+2)
	payload[0] = '['
	count := 0
	for _, out := range outcomes {
		if !out.write {
			continue
		}
		state, code := out.state, ""
		applied, observed := boolInt(out.applied), boolInt(out.observed)
		attempts, next, checkedAt := 0, int64(0), checked
		if !out.settle {
			code = errorCode(out.err)
			state = favoriteFailed
			switch code {
			case bridge.FavoriteUnconfirmed, bridge.Unconfirmed, "canceled":
				state, code = favoriteUncertain, bridge.FavoriteUnconfirmed
			}
			attempts = out.item.attempts + 1
			next = now.Add(e.retryDelay(attempts-1, out.err)).UnixMilli()
			checkedAt = 0
			applied, observed = -2, -2
		}
		if count > 0 {
			payload = append(payload, ',')
		}
		count++
		payload = append(payload, '[')
		payload = appendJSONString(payload, out.item.nodeID)
		payload = append(payload, ',')
		payload = appendJSONInt(payload, int64(boolInt(out.item.desired)))
		payload = append(payload, ',')
		payload = appendJSONInt(payload, int64(applied))
		payload = append(payload, ',')
		payload = appendJSONInt(payload, int64(observed))
		payload = append(payload, ',')
		payload = appendJSONString(payload, state)
		payload = append(payload, ',')
		payload = appendJSONString(payload, code)
		payload = append(payload, ',')
		payload = appendJSONInt(payload, int64(attempts))
		payload = append(payload, ',')
		payload = appendJSONInt(payload, next)
		payload = append(payload, ',')
		payload = appendJSONInt(payload, checkedAt)
		payload = append(payload, ']')
	}
	payload = append(payload, ']')
	if count == 0 {
		return nil
	}
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return errors.New("storage_unavailable")
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `INSERT INTO favorites(account_id,node_id,desired,applied,observed,state,error_code,attempts,next_at,updated_at,checked_at)
		SELECT ?,json_extract(value,'$[0]'),json_extract(value,'$[1]'),json_extract(value,'$[2]'),
			json_extract(value,'$[3]'),json_extract(value,'$[4]'),json_extract(value,'$[5]'),
			json_extract(value,'$[6]'),json_extract(value,'$[7]'),?,json_extract(value,'$[8]')
		FROM json_each(?) WHERE 1=1
		ON CONFLICT(account_id,node_id) DO UPDATE SET
			state=excluded.state,
			applied=CASE WHEN excluded.applied=-2 THEN favorites.applied ELSE excluded.applied END,
			observed=CASE WHEN excluded.observed=-2 THEN favorites.observed ELSE excluded.observed END,
			attempts=excluded.attempts,next_at=excluded.next_at,error_code=excluded.error_code,
			updated_at=excluded.updated_at,
			checked_at=CASE WHEN excluded.checked_at=0 THEN favorites.checked_at ELSE excluded.checked_at END`,
		e.opts.AccountID, updated, string(payload))
	if err != nil {
		return errors.New("storage_unavailable")
	}
	if err = tx.Commit(); err != nil {
		return errors.New("storage_unavailable")
	}
	return nil
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}
