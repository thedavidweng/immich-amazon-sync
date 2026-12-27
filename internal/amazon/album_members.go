package amazon

import (
	"context"
	"sync"
	"sync/atomic"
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

func memberReadIndexes(members []string) ([]int, map[string]int) {
	duplicate := false
	if len(members) <= 128 {
	scan:
		for i, id := range members {
			for j := 0; j < i; j++ {
				if members[j] == id {
					duplicate = true
					break scan
				}
			}
		}
		if !duplicate {
			return nil, nil
		}
	}
	first := make(map[string]int, len(members))
	unique := make([]int, 0, len(members))
	for i, id := range members {
		if _, exists := first[id]; exists {
			continue
		}
		first[id] = i
		unique = append(unique, i)
	}
	if len(unique) == len(members) {
		return nil, nil
	}
	return unique, first
}

// reconcileVerifyMembers validates every member independently with bounded
// concurrency and returns the first failure in member order, so one large
// album change does not serialize on one remote read per member.
func (c *Client) reconcileVerifyMembers(ctx context.Context, members []string) error {
	if len(members) == 0 {
		return nil
	}
	unique, first := memberReadIndexes(members)
	reads := len(members)
	if unique != nil {
		reads = len(unique)
	}
	errs := make([]error, len(members))
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(reconcileWorkers, reads) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				position := int(next.Add(1) - 1)
				if position >= reads {
					return
				}
				i := position
				if unique != nil {
					i = unique[position]
				}
				if err := ctx.Err(); err != nil {
					errs[i] = err
					continue
				}
				_, errs[i] = c.GetNode(ctx, members[i])
			}
		}()
	}
	wg.Wait()
	if first != nil {
		for i, id := range members {
			if first[id] != i {
				errs[i] = errs[first[id]]
			}
		}
	}
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}
