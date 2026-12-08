package controller

import (
	"sync"
	"time"
)

// jitTTL is how long a JIT config is kept at most
// (docs/design/02-controller.md#inside-the-controller): it's a credential,
// and a runner that hasn't left starting by then has failed to boot.
const jitTTL = 10 * time.Minute

// jitCache holds the JIT configs of starting runners in memory only: they
// are secrets, so they never reach the database. After a restart they're
// gone, and agents leave such runners alone
// (docs/design/07-failures.md#the-controller-restarts).
type jitCache struct {
	mu      sync.Mutex
	now     func() time.Time
	ttl     time.Duration
	entries map[string]*jitEntry
}

type jitEntry struct {
	config, caCerts string
	added           time.Time
	timer           *time.Timer
}

func newJITCache() *jitCache {
	return &jitCache{now: time.Now, ttl: jitTTL, entries: map[string]*jitEntry{}}
}

// put keeps a runner's JIT config, and forgets it after the TTL even if
// nothing asks for it again.
func (c *jitCache) put(runner, config, caCerts string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dropLocked(runner)
	e := &jitEntry{config: config, caCerts: caCerts, added: c.now()}
	e.timer = time.AfterFunc(c.ttl, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.entries[runner] == e {
			delete(c.entries, runner)
		}
	})
	c.entries[runner] = e
}

// get returns a runner's JIT config and CA certificates, if the cache has
// them.
func (c *jitCache) get(runner string) (config, caCerts string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[runner]
	if !ok {
		return "", ""
	}
	if c.now().Sub(e.added) >= c.ttl {
		c.dropLocked(runner)
		return "", ""
	}
	return e.config, e.caCerts
}

// drop forgets a runner's JIT config once it's no longer starting.
func (c *jitCache) drop(runner string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dropLocked(runner)
}

func (c *jitCache) dropLocked(runner string) {
	if e, ok := c.entries[runner]; ok {
		e.timer.Stop()
		delete(c.entries, runner)
	}
}

func (c *jitCache) size() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}
