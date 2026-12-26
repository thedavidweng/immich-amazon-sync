package syncer

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

func safeName(name string) bool {
	return name != "" && name != "." && name != ".." && len(name) <= 255 && utf8.ValidString(name) &&
		!strings.ContainsAny(name, `/\:`) && !strings.ContainsFunc(name, unicode.IsControl)
}

func assetKind(asset bridge.Asset) string {
	kind := strings.ToUpper(asset.Kind)
	if kind == "" {
		switch {
		case strings.HasPrefix(asset.MIME, "image/"):
			return "IMAGE"
		case strings.HasPrefix(asset.MIME, "video/"):
			return "VIDEO"
		}
	}
	return kind
}

// xferStrictTarget is implemented by target adapters whose Find and Upload
// results are already strictly verified against the remote ledger, so the
// syncer must not spend another metadata read re-proving the same node.
type xferStrictTarget interface{ StrictVerification() bool }

func xferStrictlyVerified(t bridge.Target) bool {
	strict, ok := t.(xferStrictTarget)
	return ok && strict.StrictVerification()
}

func (e *Engine) transfer(ctx context.Context, j *job) (result error) {
	started := time.Now()
	companion := false
	var err error
	var unlock func()
	defer func() {
		// Persist the outcome before allowing another worker to use this content.
		if result != nil && !errors.Is(result, errWindowClosed) && !errors.Is(result, errStagingBusy) {
			result = e.fail(ctx, *j, result)
		}
		if unlock != nil {
			unlock()
		}
		e.logJob(context.WithoutCancel(ctx), j, started, result)
		if errors.Is(result, errStagingBusy) {
			e.stagingBusy.Store(true)
			result = nil
		}
	}()
	if j.state != "unconfirmed" {
		// Only a durable Live Photo relationship makes a hidden companion
		// eligible; every other hidden video keeps its exclusion.
		companion, err = e.companionAsset(ctx, j.id)
		if err != nil {
			return err
		}
		if j.asset.ExcludedReason != "" && !companion {
			return e.skip(ctx, j, sourceExclusion(j.asset.ExcludedReason))
		}
		if !safeName(j.asset.Name) {
			return errors.New("unsafe_filename")
		}
		kind := assetKind(j.asset)
		if j.asset.LivePhotoVideo && !companion {
			return e.skip(ctx, j, "live_photo_companion")
		}
		if kind != "IMAGE" && kind != "VIDEO" {
			return e.skip(ctx, j, "unsupported_type")
		}
		// The policy is authoritative at the write boundary: a stale pending
		// row or a policy change cannot authorize an excluded upload.
		reason := e.opts.Filters.Exclude(j.asset)
		if companion {
			reason = e.companionExclusion(j.asset)
		}
		if reason != "" {
			return e.skip(ctx, j, reason)
		}
		if j.asset.MIME == "" {
			j.asset.MIME = mime.TypeByExtension(filepath.Ext(j.asset.Name))
		}
		if j.stage == "" {
			// A closed window defers the upload before downloading source bytes so
			// deferral cannot consume staging quota or retries.
			if !e.windowOpen(e.opts.Now()) {
				return e.deferUpload(ctx, j)
			}
			if err := e.stage(ctx, j); err != nil {
				return err
			}
		}
	}
	unlock = e.lockContent(j)
	content := bridge.Content{Name: j.asset.Name, MIME: j.asset.MIME, MD5: j.md5, Size: j.size, TakenAt: j.asset.TakenAt, ParentID: e.opts.ParentID}
	// A crash or lost response after dispatch is never permission to POST again.
	uncertain := j.state == "unconfirmed"
	var known string
	err = e.store.db.QueryRowContext(ctx, `SELECT node_id FROM assets
		WHERE account_id=? AND md5=? AND size=? AND state IN ('confirmed','existing','running','unconfirmed')
		AND node_id!='' ORDER BY (state='confirmed') DESC,(state='existing') DESC LIMIT 1`,
		e.opts.AccountID, j.md5, j.size).Scan(&known)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return errors.New("storage_unavailable")
	}
	if err == nil {
		node, err := readRetry(ctx, func() (bridge.Node, error) { return e.target.GetNode(ctx, known) })
		if err != nil {
			return err
		}
		if node.ID != known || !sameContent(node, content) {
			j.state = "unconfirmed"
			return errors.New(bridge.Unconfirmed)
		}
		return e.reuse(ctx, j, node, content.ParentID)
	}
	nodes, err := readRetry(ctx, func() ([]bridge.Node, error) { return e.target.Find(ctx, content) })
	if err != nil {
		return err
	}
	if len(nodes) > 1 {
		// The strict lookup proves zero or one match; anything else is unusable.
		j.state = "unconfirmed"
		return errors.New(bridge.Unconfirmed)
	}
	if len(nodes) == 1 {
		n := nodes[0]
		if n.ID == "" || n.MD5 == "" || n.Size < 0 {
			j.state = "unconfirmed"
			return errors.New(bridge.Unconfirmed)
		}
		if !sameContent(n, content) {
			// A same-name target node with different content is an explicit
			// conflict; anything else remains unverifiable.
			if n.Name == content.Name && n.Placement(content.ParentID) == bridge.PlacementTarget {
				return errors.New(bridge.Conflict)
			}
			j.state = "unconfirmed"
			return errors.New(bridge.Unconfirmed)
		}
		if xferStrictlyVerified(e.target) {
			// The adapter already proved content, ownership and placement when
			// it returned this node; re-reading it would only repeat the proof.
			return e.reuse(ctx, j, n, content.ParentID)
		}
		verified, err := readRetry(ctx, func() (bridge.Node, error) { return e.target.GetNode(ctx, n.ID) })
		if err != nil {
			return err
		}
		if !sameContent(verified, content) || verified.ID != n.ID ||
			verified.Placement(content.ParentID) != bridge.PlacementTarget {
			j.state = "unconfirmed"
			return errors.New(bridge.Unconfirmed)
		}
		return e.reuse(ctx, j, verified, content.ParentID)
	}
	// The target parent is strict. Only an authoritative account-wide lookup may
	// prove that a copy already exists somewhere else in this account.
	existing, err := readRetry(ctx, func() (bridge.Node, error) { return e.target.FindExisting(ctx, content) })
	if err != nil {
		if uncertain {
			j.state = "unconfirmed"
		}
		return err
	}
	if existing.ID != "" {
		if !sameContent(existing, content) {
			j.state = "unconfirmed"
			return errors.New(bridge.Unconfirmed)
		}
		return e.reuse(ctx, j, existing, content.ParentID)
	}
	if uncertain {
		// An incomplete or zero match cannot prove a prior write did not commit.
		j.state = "unconfirmed"
		return errors.New(bridge.Unconfirmed)
	}
	// Metadata reads above stay available outside the window; only the first
	// remote write is gated. An upload already streaming never rechecks.
	if !e.windowOpen(e.opts.Now()) {
		return e.deferUpload(ctx, j)
	}
	if !uncertain {
		// The drain snapshot freezes each row's metadata at selection time, but
		// the exclusion policy is authoritative at the write boundary: a retag
		// landed during the long staging download must still stop the upload.
		var fresh string
		var current bridge.Asset
		if dbErr := e.store.db.QueryRowContext(ctx, "SELECT metadata FROM assets WHERE account_id=? AND id=?",
			e.opts.AccountID, j.id).Scan(&fresh); dbErr == nil && json.Unmarshal([]byte(fresh), &current) == nil {
			reason := e.opts.Filters.Exclude(current)
			if companion {
				reason = e.companionExclusion(current)
			}
			if reason != "" {
				return e.skip(ctx, j, reason)
			}
		}
	}
	if filepath.Base(j.stage) != j.stage || !strings.HasPrefix(j.stage, "original-") {
		return errors.New("staging_corrupt")
	}
	f, err := os.Open(filepath.Join(e.store.dir, "staging", j.stage))
	if err != nil {
		return errors.New("storage_unavailable")
	}
	defer f.Close()
	digest := md5.New()
	checksum := sha1.New()
	buf := copyBuffers.Get().(*[]byte)
	n, err := io.CopyBuffer(io.MultiWriter(digest, checksum), f, *buf)
	copyBuffers.Put(buf)
	if err != nil {
		return errors.New("storage_unavailable")
	}
	var md5Sum [md5.Size]byte
	var sha1Sum [sha1.Size]byte
	digest.Sum(md5Sum[:0])
	checksum.Sum(sha1Sum[:0])
	if n != j.size || encodeMD5Hex(md5Sum[:]) != j.md5 || encodeSHA1Base64(sha1Sum[:]) != j.sha1 {
		return errors.New("staging_corrupt")
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return errors.New("storage_unavailable")
	}
	// This commit is the point after which a crash requires remote reconciliation.
	if err := e.setState(ctx, j, "running", "", ""); err != nil {
		return err
	}
	node, uploadErr := e.target.Upload(ctx, content, &rateReader{e: e, ctx: ctx, reader: f})
	j.state = "unconfirmed"
	if uploadErr != nil {
		var rejection *bridge.Error
		if errors.As(uploadErr, &rejection) && (rejection.Code == bridge.Authentication ||
			rejection.Code == bridge.Permission || rejection.Code == bridge.RateLimit ||
			rejection.Code == bridge.Quota) {
			// An explicit capacity rejection leaves the stale original staged.
			// The next run re-reads the target before any new POST.
			j.state = "staged"
			return uploadErr
		}
		// The write may have committed, or Amazon's global dedupe may have
		// rejected a copy that already exists elsewhere. Reconcile only codes
		// where the remote state is genuinely unknown.
		switch errorCode(uploadErr) {
		case bridge.Conflict, bridge.Unconfirmed, bridge.Unavailable, bridge.Protocol, "canceled":
			return e.reconcile(ctx, j, content, uploadErr)
		}
		return uploadErr
	}
	j.node = node.ID
	if err := e.setState(context.WithoutCancel(ctx), j, "unconfirmed", bridge.Unconfirmed, ""); err != nil {
		return err
	}
	if !sameContent(node, content) || node.Placement(content.ParentID) != bridge.PlacementTarget {
		return errors.New(bridge.Unconfirmed)
	}
	if xferStrictlyVerified(e.target) {
		// Upload already returned a node verified against the remote ledger.
		return e.confirm(ctx, j)
	}
	node, err = readRetry(ctx, func() (bridge.Node, error) { return e.target.GetNode(ctx, node.ID) })
	if err != nil {
		return err
	}
	if !sameContent(node, content) || node.ID != j.node || node.Placement(content.ParentID) != bridge.PlacementTarget {
		return errors.New(bridge.Unconfirmed)
	}
	return e.confirm(ctx, j)
}

// deferUpload persists a job as deferred without consuming a retry. The window
// state, not a stored timestamp, decides when it becomes dispatchable again, so
// an edited window applies to the next dispatch. Callers reach here only after
// windowOpen reported a configured, closed window.
func (e *Engine) deferUpload(ctx context.Context, j *job) error {
	j.next = 0
	if err := e.setState(ctx, j, "deferred", "", ""); err != nil {
		return err
	}
	return errWindowClosed
}

func (e *Engine) confirm(ctx context.Context, j *job) error {
	stage := j.stage
	j.stage = ""
	j.attempts, j.next = 0, 0
	if err := e.setState(ctx, j, "confirmed", "", ""); err != nil {
		return err
	}
	e.cleanupStage(ctx, stage)
	return nil
}

// reconcile resolves an uncertain write by authoritative remote evidence. A
// unique verified match clears the job. A complete lookup that proves no copy
// exists leaves a real name conflict explicit; every other outcome keeps the
// uncertainty and the staged original.
func (e *Engine) reconcile(ctx context.Context, j *job, content bridge.Content, writeErr error) error {
	existing, err := readRetry(ctx, func() (bridge.Node, error) { return e.target.FindExisting(ctx, content) })
	if err != nil {
		j.state = "unconfirmed"
		return err
	}
	if existing.ID == "" {
		j.state = "unconfirmed"
		if errorCode(writeErr) == bridge.Conflict {
			return errors.New(bridge.Conflict)
		}
		return errors.New(bridge.Unconfirmed)
	}
	if !sameContent(existing, content) {
		j.state = "unconfirmed"
		return errors.New(bridge.Unconfirmed)
	}
	return e.reuse(ctx, j, existing, content.ParentID)
}

// reuse durably maps a verified remote node instead of uploading it. A node in
// the target folder is a normal confirmation; a verified copy elsewhere in the
// account is recorded as existing so membership can still be applied later.
// Either way the staged original is no longer needed.
func (e *Engine) reuse(ctx context.Context, j *job, n bridge.Node, target string) error {
	stage, node, attempts, next := j.stage, j.node, j.attempts, j.next
	j.node, j.stage = n.ID, ""
	j.attempts, j.next = 0, 0
	state := "confirmed"
	if n.Placement(target) != bridge.PlacementTarget {
		state = "existing"
	}
	if err := e.setState(ctx, j, state, "", ""); err != nil {
		// Restore the job so the failure path persists the original staging
		// reference and backoff instead of orphaning the staged file.
		j.node, j.stage, j.attempts, j.next = node, stage, attempts, next
		return err
	}
	e.cleanupStage(ctx, stage)
	return nil
}

func (e *Engine) skip(ctx context.Context, j *job, code string) error {
	stage := j.stage
	j.stage, j.md5, j.sha1, j.size = "", "", "", 0
	if err := e.setState(ctx, j, "skipped", "", code); err != nil {
		return err
	}
	e.cleanupStage(ctx, stage)
	return nil
}

// cleanupStage removes a staged file after its durable state no longer references it.
// A failed unlink must not downgrade a confirmed or skipped asset; the orphan is
// removed by cleanStaging at the next startup.
func (e *Engine) cleanupStage(ctx context.Context, stage string) {
	if err := e.store.removeStage(stage); err != nil && e.opts.Logger != nil {
		e.opts.Logger.WarnContext(ctx, "staging_cleanup_failed", "error_code", "storage_unavailable")
	}
}

func (e *Engine) fail(ctx context.Context, j job, err error) error {
	ctx = context.WithoutCancel(ctx)
	code := errorCode(err)
	if code == bridge.Quota {
		// Capacity is an explicit rejection, not an uncertain write. Keep the
		// staged original and stop dispatching new uploads for this run.
		e.quotaHold.Store(true)
		if dbErr := e.setState(ctx, &j, "staged", code, ""); dbErr != nil {
			return dbErr
		}
		if dbErr := e.setUsageHold(ctx); dbErr != nil {
			return dbErr
		}
		return errors.New(code)
	}
	j.attempts++
	j.next = e.opts.Now().Add(e.retryDelay(j.attempts-1, err)).UnixMilli()
	state := "blocked"
	if j.state == "unconfirmed" || j.state == "running" {
		state = "unconfirmed"
	} else if code == bridge.Authentication || code == bridge.Permission || code == bridge.RateLimit ||
		code == bridge.Unavailable || code == "staging_quota" || code == "storage_unavailable" || code == "canceled" {
		state = "failed"
	}
	if state == "failed" && j.attempts >= e.opts.MaxAttempts {
		state = "blocked"
	}
	if dbErr := e.setState(ctx, &j, state, code, ""); dbErr != nil {
		return dbErr
	}
	if code == bridge.Authentication || code == bridge.Permission {
		return e.accountError(ctx, err)
	}
	return errors.New(code)
}
