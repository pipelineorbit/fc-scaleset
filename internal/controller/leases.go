package controller

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/pipelineorbit/fc-scaleset/internal/store"
	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
)

// leaseWatch notices servers becoming lost and coming back
// (docs/design/07-failures.md#a-server-goes-away). It logs and records each
// change, and wakes the workers when a server is lost, so they act on its
// runners at once. The workers decide what happens to the runners; this
// only says so.
type leaseWatch struct {
	store    *store.Store
	srv      *agentServer
	after    time.Duration
	afterNow func() time.Duration
	logger   *slog.Logger
	// wake wakes every worker.
	wake func()
	// lost is which servers were lost at the last check.
	lost map[string]bool
}

func (l *leaseWatch) run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if err := l.check(ctx); err != nil && ctx.Err() == nil {
			l.logger.Error("failed to check servers' leases", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (l *leaseWatch) check(ctx context.Context) error {
	after := l.after
	if l.afterNow != nil {
		after = l.afterNow()
	}
	servers, err := l.store.Read.ListServers(ctx)
	if err != nil {
		return err
	}
	if l.lost == nil {
		l.lost = map[string]bool{}
	}
	present := map[string]bool{}
	newlyLost := false
	for _, s := range servers {
		present[s.ID] = true
		lost := l.srv.lost(s.ID, after)
		if lost == l.lost[s.ID] {
			continue
		}
		e := event{severity: "info", kind: "server-back", object: "server/" + s.Name, message: "reporting again after being lost"}
		if lost {
			e = event{severity: "warning", kind: "server-lost", object: "server/" + s.Name,
				message: fmt.Sprintf("no report for over %s: its idle and starting runners are replaced elsewhere", leaseDuration+after)}
		}
		now := l.srv.now()
		if err := l.store.Tx(ctx, func(q *db.Queries) error { return recordEvent(ctx, q, now, e) }); err != nil {
			return err
		}
		l.lost[s.ID] = lost
		if lost {
			newlyLost = true
			l.logger.Warn("a server is lost", "server", s.Name, "notReadyFor", after)
		} else {
			l.logger.Info("a lost server is back", "server", s.Name)
		}
	}
	for id := range l.lost {
		if !present[id] {
			delete(l.lost, id)
		}
	}
	if newlyLost && l.wake != nil {
		l.wake()
	}
	return nil
}
