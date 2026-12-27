package amazon

import "sync"

// xferNodeCache remembers which parent folders already proved kind, status and
// ownership for this client. Entries are dropped on any write-path error so a
// mutated or trashed folder is never trusted past its first failure.
type xferNodeCache struct {
	mu      sync.RWMutex
	parents map[string]bool
}

func newXferNodeCache() xferNodeCache {
	return xferNodeCache{parents: map[string]bool{}}
}

func (c *xferNodeCache) verified(parent string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.parents[parent]
}

func (c *xferNodeCache) store(parent string) {
	c.mu.Lock()
	c.parents[parent] = true
	c.mu.Unlock()
}

func (c *xferNodeCache) drop(parent string) {
	if parent == "" {
		return
	}
	c.mu.Lock()
	delete(c.parents, parent)
	c.mu.Unlock()
}
