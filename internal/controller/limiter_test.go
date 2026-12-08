package controller

import (
	"net/http"
	"testing"
	"time"
)

func TestLimiterRefillsAndBoundsItsKeys(t *testing.T) {
	now := time.Now()
	l := newLimiter(1, 2, 2)
	for _, key := range []string{"a", "a", "b"} {
		if ok, _ := l.allow(key, now); !ok {
			t.Fatalf("%s refused within its burst", key)
		}
	}
	if ok, wait := l.allow("a", now); ok || wait != time.Second {
		t.Fatalf("a over its burst: %v, wait %s", ok, wait)
	}
	// Two keys are held, neither refilled: a third is refused.
	if ok, _ := l.allow("c", now); ok {
		t.Fatal("a key beyond the bound was let in")
	}
	// Once they've refilled they're swept, and c gets in.
	now = now.Add(2 * time.Second)
	if ok, _ := l.allow("c", now); !ok {
		t.Fatal("refilled buckets weren't swept")
	}
	if ok, _ := l.allow("a", now); !ok {
		t.Fatal("a didn't refill")
	}
}

func TestClientKey(t *testing.T) {
	for addr, want := range map[string]string{
		"192.0.2.7:4431":             "192.0.2.7",
		"[::ffff:192.0.2.7]:4431":    "192.0.2.7",
		"[2001:db8:1:2:3::4]:4431":   "2001:db8:1:2::/64",
		"[2001:db8:1:2:ffff::]:4431": "2001:db8:1:2::/64",
	} {
		if got := clientKey(&http.Request{RemoteAddr: addr}); got != want {
			t.Errorf("%s: %s, want %s", addr, got, want)
		}
	}
}
