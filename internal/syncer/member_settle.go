package syncer

import (
	"context"
	"errors"
	"time"

	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

// reconcileSettleItem is one mutated member whose remote presence must be
// proven before its durable intent can settle.
type reconcileSettleItem struct {
	id   string
	want bool
}

// reconcileSettleMembers verifies a whole batch of mutated members against
// the full album listing, polling at most five times per batch instead of
// five times per member. Album membership reads can lag the accepted
// mutation, so one accepted member must not take one whole sync run to
// settle; the batch shares every poll. Errors are attributed per item.
func (e *Engine) reconcileSettleMembers(ctx context.Context, album string, items []reconcileSettleItem) []error {
	errs := make([]error, len(items))
	if len(items) == 0 {
		return errs
	}
	pending := make([]int, len(items))
	for i := range items {
		pending[i] = i
	}
	var last error
	for attempt := range 5 {
		members, err := e.target.AlbumMembers(ctx, album)
		if err == nil {
			present := make(map[string]bool, len(members))
			for _, id := range members {
				present[id] = true
			}
			remaining := pending[:0]
			for _, i := range pending {
				if present[items[i].id] == items[i].want {
					continue
				}
				remaining = append(remaining, i)
			}
			pending = remaining
			if len(pending) == 0 {
				return errs
			}
		} else {
			last = err
			code := errorCode(err)
			if code != bridge.Unconfirmed && code != bridge.Unavailable && code != bridge.RateLimit {
				for _, i := range pending {
					errs[i] = err
				}
				return errs
			}
		}
		if attempt == 4 {
			break
		}
		delay := 100 * time.Millisecond << attempt
		var remote *bridge.Error
		if errors.As(err, &remote) && remote.RetryAfter > delay {
			delay = remote.RetryAfter
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			for _, i := range pending {
				errs[i] = ctx.Err()
			}
			return errs
		case <-timer.C:
		}
	}
	for _, i := range pending {
		if last != nil {
			errs[i] = last
		} else {
			errs[i] = errors.New(bridge.Unconfirmed)
		}
	}
	return errs
}
