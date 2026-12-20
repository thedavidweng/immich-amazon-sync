package syncer

import (
	"context"
	"sync"
)

// reconcileWorkers bounds remote mutation concurrency inside one
// reconciliation batch. The durable ledger stays serialized through the
// store's single connection; only independent remote calls overlap.
const reconcileWorkers = 8

// reconcileParallel runs fn once per item with bounded concurrency and
// attributes every outcome to its input index, so callers keep deterministic
// result ordering. Items never dispatched because the context ended carry the
// context error; in-flight items keep their own outcome.
func reconcileParallel[T any](ctx context.Context, items []T, workers int, fn func(context.Context, T) error) []error {
	errs := make([]error, len(items))
	if len(items) == 0 {
		return errs
	}
	if workers < 1 {
		workers = 1
	}
	indices := make(chan int)
	var wg sync.WaitGroup
	for range min(workers, len(items)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range indices {
				errs[i] = fn(ctx, items[i])
			}
		}()
	}
	dispatched := 0
feed:
	for i := range items {
		select {
		case indices <- i:
			dispatched = i + 1
		case <-ctx.Done():
			break feed
		}
	}
	close(indices)
	for i := dispatched; i < len(items); i++ {
		errs[i] = ctx.Err()
	}
	wg.Wait()
	return errs
}

// reconcileParallelOutcomes is reconcileParallel for rich per-item outcomes:
// the input order is preserved and items never dispatched because the context
// ended carry their zero value.
func reconcileParallelOutcomes[T any, R any](ctx context.Context, items []T, workers int, fn func(context.Context, T) R) []R {
	outcomes := make([]R, len(items))
	if len(items) == 0 {
		return outcomes
	}
	if workers < 1 {
		workers = 1
	}
	indices := make(chan int)
	var wg sync.WaitGroup
	for range min(workers, len(items)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range indices {
				outcomes[i] = fn(ctx, items[i])
			}
		}()
	}
feed:
	for i := range items {
		select {
		case indices <- i:
		case <-ctx.Done():
			break feed
		}
	}
	close(indices)
	wg.Wait()
	return outcomes
}
