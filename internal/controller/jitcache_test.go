package controller

import (
	"testing"
	"time"
)

func TestJITConfigsExpire(t *testing.T) {
	now := time.Now()
	c := newJITCache()
	c.now = func() time.Time { return now }
	c.put("fc-1", "jit", "ca")
	if jit, ca := c.get("fc-1"); jit != "jit" || ca != "ca" {
		t.Fatalf("got %q, %q", jit, ca)
	}
	now = now.Add(jitTTL + time.Second)
	if jit, _ := c.get("fc-1"); jit != "" || c.size() != 0 {
		t.Fatal("an expired JIT config was handed out or kept")
	}
	c.put("fc-2", "jit", "")
	c.drop("fc-2")
	if jit, _ := c.get("fc-2"); jit != "" || c.size() != 0 {
		t.Fatal("a dropped JIT config was handed out or kept")
	}
}

// The design caps how long a JIT config, a credential, is kept.
func TestJITConfigsAreKeptTenMinutesAtMost(t *testing.T) {
	now := time.Now()
	c := newJITCache()
	c.now = func() time.Time { return now }
	c.put("fc-1", "jit", "")
	now = now.Add(10*time.Minute - time.Second)
	if jit, _ := c.get("fc-1"); jit != "jit" {
		t.Fatal("dropped before 10 minutes")
	}
	now = now.Add(2 * time.Second)
	if jit, _ := c.get("fc-1"); jit != "" {
		t.Fatal("kept past 10 minutes")
	}
}

// A JIT config nobody asks for again is still forgotten on time.
func TestJITConfigsAreForgottenUnasked(t *testing.T) {
	c := newJITCache()
	c.ttl = 10 * time.Millisecond
	c.put("fc-1", "jit", "")
	deadline := time.Now().Add(5 * time.Second)
	for c.size() > 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if c.size() != 0 {
		t.Fatal("a JIT config outlived its TTL")
	}
}

// Replacing an entry stops the old one's timer, so it can't drop the new
// one early.
func TestReplacingAJITConfigStopsTheOldTimer(t *testing.T) {
	c := newJITCache()
	c.put("fc-1", "old", "")
	c.mu.Lock()
	old := c.entries["fc-1"]
	c.mu.Unlock()
	c.put("fc-1", "new", "")
	if old.timer.Stop() {
		t.Fatal("the replaced entry's timer was still running")
	}
	if jit, _ := c.get("fc-1"); jit != "new" {
		t.Fatalf("got %q", jit)
	}
	c.drop("fc-1")
}
