package amazon

import (
	"context"
	"sync"
)

// reconcileWorkers bounds metadata concurrency inside one membership change.
const reconcileWorkers = 8

func (c *Client) AddMembers(ctx context.Context, id string, members []string) error {
	return c.changeMembers(ctx, id, members, true)
}

func (c *Client) RemoveMembers(ctx context.Context, id string, members []string) error {
	return c.changeMembers(ctx, id, members, false)
}

func (c *Client) changeMembers(ctx context.Context, id string, members []string, add bool) error {
	if _, err := c.album(ctx, id); err != nil {
		return err
	}
	if err := c.reconcileVerifyMembers(ctx, members); err != nil {
		return err
	}
	if len(members) == 0 {
		return nil
	}
	var err error
	if add {
		err = c.sdk.AddAlbumMembers(ctx, id, members)
	} else {
		err = c.sdk.RemoveAlbumMembers(ctx, id, members)
	}
	return uncertainWrite(err, false)
}

// reconcileVerifyMembers validates every member independently with bounded
// concurrency and returns the first failure in member order, so one large
// album change does not serialize on one remote read per member.
func (c *Client) reconcileVerifyMembers(ctx context.Context, members []string) error {
	if len(members) == 0 {
		return nil
	}
	errs := make([]error, len(members))
	indices := make(chan int)
	var wg sync.WaitGroup
	for range min(reconcileWorkers, len(members)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range indices {
				_, errs[i] = c.GetNode(ctx, members[i])
			}
		}()
	}
feed:
	for i := range members {
		select {
		case indices <- i:
		case <-ctx.Done():
			for j := i; j < len(members); j++ {
				if errs[j] == nil {
					errs[j] = ctx.Err()
				}
			}
			break feed
		}
	}
	close(indices)
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}
