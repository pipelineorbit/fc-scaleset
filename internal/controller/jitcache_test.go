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
	if jit, _ := c.get("fc-1"); jit != "" {
		t.Fatal("an expired JIT config was handed out")
	}
	c.expire()
	if len(c.entries) != 0 {
		t.Fatal("expire kept an old entry")
	}
	c.put("fc-2", "jit", "")
	c.drop("fc-2")
	if jit, _ := c.get("fc-2"); jit != "" {
		t.Fatal("a dropped JIT config was handed out")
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
