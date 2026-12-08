package controller

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestEventIDsAreULIDsThatSortByTime(t *testing.T) {
	start := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	var ids []string
	for i := range 100 {
		id := newEventID(start.Add(time.Duration(i) * time.Millisecond))
		if len(id) != 26 || strings.Trim(id, crockford) != "" {
			t.Fatalf("%q isn't a ULID", id)
		}
		ids = append(ids, id)
	}
	if !slices.IsSorted(ids) {
		t.Fatal("IDs don't sort by time")
	}
	// The ULID spec's example: 1469918176385 ms encodes as 01ARYZ6S41.
	if got := newEventID(time.UnixMilli(1469918176385))[:10]; got != "01ARYZ6S41" {
		t.Fatalf("time part %s, want 01ARYZ6S41", got)
	}
}
