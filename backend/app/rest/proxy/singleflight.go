package proxy

import "sync"

// call is one in-flight or finished singleflight invocation
type call struct {
	wg  sync.WaitGroup
	val []byte
	err error
}

// flightGroup coalesces concurrent invocations with the same key: while one caller runs fn the
// rest wait for its result instead of fetching the same external image themselves. It keeps the
// burst memory bounded even before the per-request semaphore would, with no new dependency.
type flightGroup struct {
	mu sync.Mutex
	m  map[string]*call
	// onWait, when set, is called once a caller for an in-flight key has parked on its WaitGroup.
	// Tests use it to wait deterministically until coalescing actually happens.
	onWait func()
}

// do runs fn once for key while other callers for the same key wait, and gives every caller its
// result. The returned slice is shared, so callers must treat it as read-only.
func (g *flightGroup) do(key string, fn func() ([]byte, error)) ([]byte, error) {
	g.mu.Lock()
	if g.m == nil {
		g.m = map[string]*call{}
	}
	if c, ok := g.m[key]; ok {
		g.mu.Unlock()
		if g.onWait != nil {
			g.onWait()
		}
		c.wg.Wait()
		return c.val, c.err
	}
	c := &call{}
	c.wg.Add(1)
	g.m[key] = c
	g.mu.Unlock()

	c.val, c.err = fn()
	c.wg.Done()

	g.mu.Lock()
	delete(g.m, key)
	g.mu.Unlock()
	return c.val, c.err
}
