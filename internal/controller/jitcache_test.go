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
