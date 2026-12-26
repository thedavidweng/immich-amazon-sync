package syncer

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"

	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

type job struct {
	id       string
	asset    bridge.Asset
	state    string
	stage    string
	md5      string
	sha1     string
	size     int64
	node     string
	attempts int
	next     int64
	read     string // "direct" or "api" once an original is opened
	xferFrom string // the ledger state the drain snapshot selected this job in
	scope    string // the rule scope captured with the drain snapshot
	idHash   string // anonymized identity reused by the outcome log
}

const eligibleSQL = `(EXISTS(SELECT 1 FROM scope_assets m JOIN rules r ON r.account_id=m.account_id AND r.scope=m.scope
	WHERE m.account_id=a.account_id AND m.asset_id=a.id AND r.active=1 AND m.generation=r.generation AND r.error_code='')
	OR EXISTS(SELECT 1 FROM signals m JOIN rules r ON r.account_id=m.account_id AND r.scope=m.scope
	WHERE m.account_id=a.account_id AND m.asset_id=a.id AND r.active=1 AND m.generation=r.generation AND r.error_code=''))`

// videoHoldSQL excludes a held video from dispatch and from runnable counts.
// It mirrors assetKind: an explicit kind wins and an absent kind falls back to
// the MIME type, so the queue decision and the reported status cannot diverge.
const videoHoldSQL = `(?=0 OR (CASE WHEN coalesce(json_extract(a.metadata,'$.kind'),'')<>''
	THEN upper(json_extract(a.metadata,'$.kind'))<>'VIDEO'
	ELSE NOT (coalesce(json_extract(a.metadata,'$.mime'),'') LIKE 'video/%') END))`

// errWindowClosed marks a job deferred by the transfer window. It is never
// persisted as a failure and never consumes a retry.
var errWindowClosed = errors.New("transfer_window_closed")

// errStagingBusy marks an original that fits the empty staging budget but lost
// the space to sibling transfers. It is retried next run without spending an attempt.
var errStagingBusy = errors.New("staging_busy")

type contentLock struct {
	mu   sync.Mutex
	refs int
}

func (e *Engine) lockContent(j *job) func() {
	key := j.md5 + ":" + strconv.FormatInt(j.size, 10)
	e.contentMu.Lock()
	lock := e.contents[key]
	if lock == nil {
		lock = &contentLock{}
		e.contents[key] = lock
	}
	lock.refs++
	e.contentMu.Unlock()
	lock.mu.Lock()
	return func() {
		lock.mu.Unlock()
		e.contentMu.Lock()
		lock.refs--
		if lock.refs == 0 {
			delete(e.contents, key)
		}
		e.contentMu.Unlock()
	}
}

func sameContent(n bridge.Node, c bridge.Content) bool {
	return n.ID != "" && n.MD5 != "" && strings.EqualFold(n.MD5, c.MD5) && n.Size == c.Size
}

func (e *Engine) setState(ctx context.Context, j *job, state, code, exclusion string) error {
	_, err := e.store.db.ExecContext(ctx, `UPDATE assets SET state=?,error_code=?,exclusion=?,stage_name=?,md5=?,sha1=?,size=?,node_id=?,attempts=?,next_at=?
		WHERE account_id=? AND id=?`, state, code, exclusion, j.stage, j.md5, j.sha1, j.size, j.node,
		j.attempts, j.next, e.opts.AccountID, j.id)
	if err != nil {
		return errors.New("storage_unavailable")
	}
	j.state = state
	return nil
}
