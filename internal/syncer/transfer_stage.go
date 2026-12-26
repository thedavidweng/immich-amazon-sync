package syncer

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

// Copying with a larger chunk cuts syscall and hash-update overhead on
// unthrottled transfers; throttled readers cap each read themselves.
var copyBuffers = sync.Pool{New: func() any {
	buf := make([]byte, 256<<10)
	return &buf
}}

func encodeMD5Hex(sum []byte) string {
	var encoded [md5.Size * 2]byte
	hex.Encode(encoded[:], sum)
	return string(encoded[:])
}

func encodeSHA1Base64(sum []byte) string {
	var encoded [28]byte
	base64.StdEncoding.Encode(encoded[:], sum)
	return string(encoded[:])
}

func (e *Engine) stage(ctx context.Context, j *job) (result error) {
	dir := filepath.Join(e.store.dir, "staging")
	e.store.staging.Lock()
	if j.asset.Size > e.opts.MaxStagingBytes {
		e.store.staging.Unlock()
		return errors.New("staging_quota")
	}
	if e.store.stageFiles >= e.opts.MaxStagingFiles || j.asset.Size > e.opts.MaxStagingBytes-e.store.stageBytes {
		e.store.staging.Unlock()
		return errStagingBusy
	}
	f, err := os.CreateTemp(dir, "original-")
	if err == nil {
		e.store.stageFiles++
	}
	e.store.staging.Unlock()
	if err != nil {
		return errors.New("storage_unavailable")
	}
	path := f.Name()
	defer func() {
		f.Close()
		if j.stage == "" {
			cleanup := e.store.removeStage(filepath.Base(path))
			if cleanup != nil && errors.Is(result, errStagingBusy) {
				// A leaked partial file is a storage fault, not contention.
				result = cleanup
			} else {
				result = errors.Join(result, cleanup)
			}
		}
	}()
	original, err := e.openOriginal(ctx, j)
	if err != nil {
		return err
	}
	defer original.Close()
	m, s := md5.New(), sha1.New()
	buf := copyBuffers.Get().(*[]byte)
	// The chunk never exceeds half the staging budget (floor 32KiB), so a
	// quota stop abandons at most one small chunk of over-read source bytes.
	chunk := max(32<<10, min(len(*buf), int(e.opts.MaxStagingBytes/2)))
	n, err := io.CopyBuffer(io.MultiWriter(&quotaWriter{e: e, file: f}, m, s),
		&rateReader{e: e, ctx: ctx, reader: original}, (*buf)[:chunk])
	copyBuffers.Put(buf)
	if err != nil {
		return err
	}
	var md5Sum [md5.Size]byte
	var sha1Sum [sha1.Size]byte
	m.Sum(md5Sum[:0])
	s.Sum(sha1Sum[:0])
	digest, checksum := encodeMD5Hex(md5Sum[:]), encodeSHA1Base64(sha1Sum[:])
	if original.direct {
		// A mounted original must still be the bytes the source recorded. A
		// mutation during the read, or a stale mapping, is a changed source:
		// the digest is never recorded from an unstable or mismatched read.
		if !original.stable() || (j.asset.Size >= 0 && n != j.asset.Size) ||
			(j.asset.SHA1 != "" && checksum != j.asset.SHA1) {
			return errors.New("source_changed")
		}
	} else if j.asset.Size >= 0 && n != j.asset.Size {
		return errors.New("size_mismatch")
	} else if j.asset.SHA1 != "" && checksum != j.asset.SHA1 {
		return errors.New("checksum_mismatch")
	}
	if err = f.Sync(); err != nil {
		return errors.New("storage_unavailable")
	}
	if err = f.Close(); err != nil {
		return errors.New("storage_unavailable")
	}
	d, err := os.Open(dir)
	if err != nil {
		return errors.New("storage_unavailable")
	}
	err = errors.Join(d.Sync(), d.Close())
	if err != nil {
		return errors.New("storage_unavailable")
	}
	j.stage, j.md5, j.size = filepath.Base(path), digest, n
	j.sha1 = checksum
	if err := e.setState(ctx, j, "staged", "", ""); err != nil {
		j.stage = ""
		return err
	}
	if original.direct {
		e.store.recordDirect(e.opts.AccountID, n)
	} else {
		e.store.recordAPI(e.opts.AccountID, n)
	}
	return nil
}

// original is one readable original and whether it came from an approved
// read-only mount. stable is nil for API streams, whose length and checksum are
// already negotiated by the source contract.
type original struct {
	io.ReadCloser
	direct bool
	stable func() bool
}

// openOriginal returns the bytes for one asset. An approved, eligible mount is
// read in place and the Immich original is never requested; an absent or
// ineligible mount falls back to the API stream. A suspicious path or changed
// source identity fails closed instead of downloading other bytes.
func (e *Engine) openOriginal(ctx context.Context, j *job) (*original, error) {
	fromAPI := func() (*original, error) {
		r, err := readRetry(ctx, func() (io.ReadCloser, error) { return e.source.Original(ctx, j.id) })
		if err != nil {
			return nil, err
		}
		j.read = "api"
		return &original{ReadCloser: r}, nil
	}
	if !e.direct.Configured() {
		return fromAPI()
	}
	a, err := readRetry(ctx, func() (bridge.Asset, error) { return e.source.Asset(ctx, j.id) })
	if err != nil {
		return nil, err
	}
	if a.ID != j.id {
		return nil, errors.New(bridge.Protocol)
	}
	if (j.asset.Size >= 0 && a.Size >= 0 && a.Size != j.asset.Size) ||
		(j.asset.SHA1 != "" && a.SHA1 != "" && a.SHA1 != j.asset.SHA1) {
		return nil, errors.New("source_changed")
	}
	file, outcome := e.direct.Open(a.OriginalPath)
	if file == nil {
		if outcome.FailClosed() {
			e.store.recordDirectFailure(e.opts.AccountID, outcome)
			return nil, errors.New(outcome.Code())
		}
		e.store.recordDirectFallback(e.opts.AccountID, outcome)
		return fromAPI()
	}
	j.read = "direct"
	return &original{ReadCloser: file, direct: true, stable: file.Stable}, nil
}

// xferBurst caps one throttled read at roughly 100ms of tokens so the token
// bucket stays smooth without the syscall overhead of fixed small chunks.
func xferBurst(bytesPerSecond int64) int {
	if bytesPerSecond <= 0 {
		return 256 << 10
	}
	burst := bytesPerSecond / 10
	if burst < 32<<10 {
		return 32 << 10
	}
	if burst > 1<<20 {
		return 1 << 20
	}
	return int(burst)
}

type rateReader struct {
	e      *Engine
	ctx    context.Context
	reader io.Reader
}

func (r *rateReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	p = p[:min(len(p), xferBurst(r.e.opts.BytesPerSecond))]
	n, err := r.reader.Read(p)
	if n == 0 || r.e.opts.BytesPerSecond == 0 {
		return n, err
	}
	r.e.rateMu.Lock()
	start := time.Now()
	if r.e.rateAt.After(start) {
		start = r.e.rateAt
	}
	r.e.rateAt = start.Add(time.Duration(float64(n) / float64(r.e.opts.BytesPerSecond) * float64(time.Second)))
	wait := time.Until(r.e.rateAt)
	r.e.rateMu.Unlock()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-r.ctx.Done():
		return 0, r.ctx.Err()
	case <-timer.C:
		return n, err
	}
}

type quotaWriter struct {
	e       *Engine
	file    *os.File
	written int64
}

// Write fails permanently only when this original alone exceeds the budget;
// space held by sibling transfers is reported as errStagingBusy.
func (w *quotaWriter) Write(p []byte) (int, error) {
	s := w.e.store
	s.staging.Lock()
	if w.written+int64(len(p)) > w.e.opts.MaxStagingBytes {
		s.staging.Unlock()
		return 0, errors.New("staging_quota")
	}
	if int64(len(p)) > w.e.opts.MaxStagingBytes-s.stageBytes {
		s.staging.Unlock()
		return 0, errStagingBusy
	}
	s.stageBytes += int64(len(p))
	s.staging.Unlock()
	n, err := w.file.Write(p)
	w.written += int64(n)
	s.staging.Lock()
	s.stageBytes -= int64(len(p) - n)
	s.staging.Unlock()
	if err != nil {
		return n, errors.New("storage_unavailable")
	}
	return n, nil
}
