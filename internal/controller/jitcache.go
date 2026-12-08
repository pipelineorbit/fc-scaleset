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
	entries map[string]jitEntry
}

type jitEntry struct {
	config, caCerts string
	added           time.Time
}

func newJITCache() *jitCache {
	return &jitCache{now: time.Now, entries: map[string]jitEntry{}}
}

func (c *jitCache) put(runner, config, caCerts string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[runner] = jitEntry{config: config, caCerts: caCerts, added: c.now()}
}

// get returns a runner's JIT config and CA certificates, if the cache has
// them.
func (c *jitCache) get(runner string) (config, caCerts string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[runner]
	if !ok || c.now().Sub(e.added) > jitTTL {
		return "", ""
	}
	return e.config, e.caCerts
}

// drop forgets a runner's JIT config once it's no longer starting.
func (c *jitCache) drop(runner string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, runner)
}

// expire forgets JIT configs older than the TTL.
func (c *jitCache) expire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for name, e := range c.entries {
		if c.now().Sub(e.added) > jitTTL {
			delete(c.entries, name)
		}
	}
}
