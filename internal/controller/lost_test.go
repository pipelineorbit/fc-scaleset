package controller

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/stretchr/testify/require"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
)

func TestAServerIsLostOnceItsLeaseRanOutLongEnough(t *testing.T) {
	h := newHarness(t)
	advance := h.fakeClock()
	h.srv.started = h.srv.now()
	a := h.join("fsn1-01")
	r := h.reporter(a)

	// A restart gives every server its full lease, then the time to lose.
	require.False(t, h.srv.lost(a.id, 5*time.Minute))
	advance(leaseDuration + 5*time.Minute - time.Second)
	require.False(t, h.srv.lost(a.id, 5*time.Minute))
	advance(time.Second)
	require.True(t, h.srv.lost(a.id, 5*time.Minute))

	require.Equal(t, healthLost, h.srv.health(a.id, 5*time.Minute))

	// A report renews the lease.
	r.send()
	require.False(t, h.srv.lost(a.id, 5*time.Minute))
	require.Equal(t, healthReady, h.srv.health(a.id, 5*time.Minute))
	advance(leaseDuration)
	require.Equal(t, healthNotReady, h.srv.health(a.id, 5*time.Minute))
	advance(5 * time.Minute)
	require.True(t, h.srv.lost(a.id, 5*time.Minute))
	require.Equal(t, healthLost, h.srv.health(a.id, 5*time.Minute))
}

func TestTheRunnersOfALostServer(t *testing.T) {
	h := newWorkerHarness(t, nil)
	ctx := context.Background()
	a := h.join("fsn1-01")
	for _, name := range []string{"fc-idle", "fc-taken", "fc-busy", "fc-done", "fc-starting"} {
		h.registering(a, name)
	}
	h.live(5)
	h.reconcile() // registers them all
	h.tx(func(q *db.Queries, rev int64) error {
		for _, name := range []string{"fc-idle", "fc-taken"} {
			if _, err := q.MarkIdle(ctx, db.MarkIdleParams{Now: h.now.UnixMilli(), Revision: rev, Name: name}); err != nil {
				return err
			}
		}
		for _, name := range []string{"fc-busy", "fc-done"} {
			if _, err := q.MarkBusy(ctx, db.MarkBusyParams{Now: h.now.UnixMilli(), Revision: rev, Name: name}); err != nil {
				return err
			}
		}
		_, err := q.CompleteRunner(ctx, db.CompleteRunnerParams{StopAt: h.now.Add(completedGrace).UnixMilli(), Now: h.now.UnixMilli(), Revision: rev, Name: "fc-done"})
		return err
	})
	// Placed, not registered yet, when the server was lost.
	h.registering(a, "fc-registering")
	// fc-taken took a job meanwhile: GitHub refuses to remove it.
	h.gh.removeErr[h.gh.runners["fc-taken"]] = scaleset.JobStillRunningError

	lost := true
	h.w.serverLost = func(id string) bool { return id == a.id && lost }
	for range 3 {
		h.reconcile()
	}
	for name, want := range map[string]string{"fc-idle": endLost, "fc-starting": endLost, "fc-registering": endLost, "fc-done": endCompleted} {
		rn := h.runner(name)
		require.Equal(t, "terminated", rn.Phase, name)
		require.Equal(t, want, rn.EndReason, name)
		require.NotNil(t, rn.VMGoneAt, name)
		require.Contains(t, []string{"none", "removed"}, rn.Registration, name)
	}
	require.Equal(t, agentapi.PhaseIdle, h.runner("fc-taken").Phase, "GitHub refused: it stays and takes its job")
	require.Equal(t, agentapi.PhaseBusy, h.runner("fc-busy").Phase, "a busy runner is left to its job")
	require.NotZero(t, h.phases()["pending"], "replacements are added")

	// A busy runner is looked up every 15 minutes, and ends once GitHub
	// no longer has it.
	h.gh.lookups = nil
	h.now = h.now.Add(lostBusyCheckEvery)
	h.reconcile()
	require.Contains(t, h.gh.lookups, "fc-busy")
	require.Equal(t, agentapi.PhaseBusy, h.runner("fc-busy").Phase)
	h.gh.lookups = nil
	h.reconcile()
	require.NotContains(t, h.gh.lookups, "fc-busy", "not again until 15 minutes later")

	h.gh.mu.Lock()
	delete(h.gh.runners, "fc-busy")
	h.gh.mu.Unlock()
	h.now = h.now.Add(lostBusyCheckEvery)
	h.reconcile()
	rn := h.runner("fc-busy")
	require.Equal(t, "terminated", rn.Phase)
	require.Equal(t, endLost, rn.EndReason)

	// Once the server is back, nothing more is given up.
	lost = false
	h.reconcile()
	require.Equal(t, agentapi.PhaseIdle, h.runner("fc-taken").Phase)
}

func TestAServerBackWithMicroVMsTheControllerGaveUpOnIsHeld(t *testing.T) {
	h := newHarness(t)
	a := h.join("fsn1-01")
	r := h.reporter(a)
	h.place(a, "fc-kept", nil)
	h.place(a, "fc-given-up", nil)
	// Taken as gone while the server was lost, and one the controller
	// never had.
	h.tx(func(q *db.Queries, rev int64) error {
		_, err := q.MarkVMGone(context.Background(), db.MarkVMGoneParams{Now: 1, Name: "fc-given-up"})
		return err
	})
	running := func(name string) agentapi.MicroVM {
		return agentapi.MicroVM{Name: name, State: agentapi.VMRunning, Since: time.Now()}
	}
	r.send(running("fc-kept"), running("fc-given-up"), running("fc-unknown"))
	latest, ok := h.srv.latest(a.id)
	require.True(t, ok)
	require.Equal(t, 2, latest.strays)

	s := newScheduler(h.srv, "spread")
	views, err := s.serverViews(context.Background())
	require.NoError(t, err)
	require.Len(t, views, 1)
	require.Equal(t, "stopping 2 microVMs the controller gave up on", views[0].excluded)

	// Once its agent stopped them, it's used again.
	r.send(running("fc-kept"))
	views, err = s.serverViews(context.Background())
	require.NoError(t, err)
	require.Empty(t, views[0].excluded)
}

func TestLostServersAreRecordedAndWakeTheWorkers(t *testing.T) {
	h := newHarness(t)
	advance := h.fakeClock()
	h.srv.started = h.srv.now()
	a := h.join("fsn1-01")
	r := h.reporter(a)
	wakes := 0
	l := &leaseWatch{store: h.st, srv: h.srv, after: 5 * time.Minute, logger: slog.New(slog.DiscardHandler), wake: func() { wakes++ }}
	ctx := context.Background()

	require.NoError(t, l.check(ctx))
	require.Zero(t, wakes)
	advance(leaseDuration + 5*time.Minute)
	require.NoError(t, l.check(ctx))
	require.NoError(t, l.check(ctx))
	require.Equal(t, 1, wakes, "once, when it's lost")
	advance(time.Second)
	r.send()
	require.NoError(t, l.check(ctx))
	require.Equal(t, 1, wakes)

	events, err := h.st.Read.ListEvents(ctx, db.ListEventsParams{Before: strings.Repeat("Z", 26), Object: "server/fsn1-01", PageSize: 10})
	require.NoError(t, err)
	var kinds []string
	for _, e := range events {
		kinds = append(kinds, e.Kind)
	}
	require.Equal(t, []string{"server-back", "server-lost"}, kinds)
}

// lostRunners puts runners on a server in the given phases, registered.
func lostRunners(h *workerHarness, a agent, phases map[string]string) {
	h.t.Helper()
	ctx := context.Background()
	for name := range phases {
		h.registering(a, name)
	}
	h.live(len(phases))
	h.reconcile()
	h.tx(func(q *db.Queries, rev int64) error {
		for name, phase := range phases {
			var err error
			switch phase {
			case agentapi.PhaseIdle:
				_, err = q.MarkIdle(ctx, db.MarkIdleParams{Now: h.now.UnixMilli(), Revision: rev, Name: name})
			case agentapi.PhaseBusy:
				_, err = q.MarkBusy(ctx, db.MarkBusyParams{Now: h.now.UnixMilli(), Revision: rev, Name: name})
			case "completed":
				if _, err = q.MarkBusy(ctx, db.MarkBusyParams{Now: h.now.UnixMilli(), Revision: rev, Name: name}); err == nil {
					_, err = q.CompleteRunner(ctx, db.CompleteRunnerParams{StopAt: h.now.Add(completedGrace).UnixMilli(), Now: h.now.UnixMilli(), Revision: rev, Name: name})
				}
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
}

func TestAMicroVMIsntTakenAsGoneOnceItsServerIsBack(t *testing.T) {
	h := newWorkerHarness(t, nil)
	a := h.join("fsn1-01")
	lostRunners(h, a, map[string]string{"fc-done": "completed", "fc-busy": agentapi.PhaseBusy})
	h.w.lockServer = func(id string) func() { return h.srv.lockServers([]string{id}) }

	// Lost when the pass looked, back by the time it would write: its
	// report may have shown the microVM running.
	checks := 0
	h.w.serverLost = func(id string) bool { checks++; return checks <= 2 }
	h.reconcile()
	require.Nil(t, h.runner("fc-done").VMGoneAt)

	// The same while a busy runner is looked up.
	lost := true
	h.w.serverLost = func(string) bool { return lost }
	h.reconcile()
	h.gh.mu.Lock()
	delete(h.gh.runners, "fc-busy")
	h.gh.onLookup = func() { lost = false }
	h.gh.mu.Unlock()
	h.now = h.now.Add(lostBusyCheckEvery)
	h.reconcile()
	rn := h.runner("fc-busy")
	require.Equal(t, agentapi.PhaseBusy, rn.Phase)
	require.Nil(t, rn.VMGoneAt)
}

func TestARunnerStartingOnALostServerEndsAsLost(t *testing.T) {
	h := newWorkerHarness(t, nil)
	a := h.join("fsn1-01")
	lostRunners(h, a, map[string]string{"fc-starting": agentapi.PhaseStarting})
	// By the time a server is lost, a runner starting there is past its
	// boot timeout too.
	h.now = h.now.Add(leaseDuration + 5*time.Minute)
	h.w.serverLost = func(string) bool { return true }
	h.reconcile()
	require.Equal(t, endLost, h.runner("fc-starting").EndReason)
}

func TestAFailedLookupOfABusyRunnerOnALostServerWaitsAMinute(t *testing.T) {
	h := newWorkerHarness(t, nil)
	a := h.join("fsn1-01")
	lostRunners(h, a, map[string]string{"fc-busy": agentapi.PhaseBusy})
	h.w.serverLost = func(string) bool { return true }
	h.reconcile()
	h.gh.mu.Lock()
	h.gh.lookupErr = errors.New("rate limited")
	h.gh.mu.Unlock()
	h.now = h.now.Add(lostBusyCheckEvery)
	count := func() int {
		h.gh.mu.Lock()
		defer h.gh.mu.Unlock()
		return len(h.gh.lookups)
	}
	_ = h.w.reconcile(context.Background())
	require.Equal(t, 1, count())
	_ = h.w.reconcile(context.Background())
	require.Equal(t, 1, count(), "not again on the next pass")
	h.now = h.now.Add(lostBusyRetry)
	_ = h.w.reconcile(context.Background())
	require.Equal(t, 2, count())
}

func TestAServerThatJustJoinedIsntLost(t *testing.T) {
	h := newHarness(t)
	advance := h.fakeClock()
	h.srv.started = h.srv.now()
	// Up longer than a lease and the time to lose, within the token's TTL.
	advance(10 * time.Minute)
	a := h.join("fsn1-01")
	require.False(t, h.srv.lost(a.id, 5*time.Minute))
	require.Equal(t, healthNotReady, h.srv.health(a.id, 5*time.Minute))
	advance(leaseDuration + 5*time.Minute)
	require.True(t, h.srv.lost(a.id, 5*time.Minute))
}

func TestADrainingServerIsEmptied(t *testing.T) {
	h := newWorkerHarness(t, nil)
	a := h.join("fsn1-01")
	b := h.join("fsn1-02")
	lostRunners(h, a, map[string]string{"fc-idle": agentapi.PhaseIdle, "fc-busy": agentapi.PhaseBusy, "fc-starting": agentapi.PhaseStarting})
	lostRunners(h, b, map[string]string{"fc-other": agentapi.PhaseIdle})
	h.registering(a, "fc-registering")
	h.tx(func(q *db.Queries, _ int64) error {
		_, err := q.SetServerDraining(context.Background(), db.SetServerDrainingParams{Draining: 1, Name: a.name})
		return err
	})
	h.reconcile()
	for name, want := range map[string]string{"fc-idle": endDrained, "fc-starting": endDrained, "fc-registering": endDrained} {
		rn := h.runner(name)
		require.NotContains(t, []string{agentapi.PhaseIdle, agentapi.PhaseStarting, "registering"}, rn.Phase, name)
		require.Equal(t, want, rn.EndReason, name)
	}
	require.Equal(t, agentapi.PhaseBusy, h.runner("fc-busy").Phase, "a busy runner finishes its job")
	require.Equal(t, agentapi.PhaseIdle, h.runner("fc-other").Phase, "other servers are left alone")
}

func TestAServerCordonedWhileARunnerIsPlacedGetsNoRunner(t *testing.T) {
	h := newSchedHarness(t, "spread")
	h.scaleSet("linux", nil, "sha256:1")
	a, _ := h.server("fsn1-01", roomy(), "sha256:1")
	h.s.beforeCommit = func() {
		h.tx(func(q *db.Queries, _ int64) error {
			_, err := q.SetServerDraining(context.Background(), db.SetServerDrainingParams{Draining: 1, Name: a.name})
			return err
		})
	}
	h.pending("linux", "fc-1", 4096)
	h.pass()
	server, why := h.placedOn("fc-1")
	require.Empty(t, server)
	require.Contains(t, why, "cordoned")
}

func TestDrainingDoesntScaleDownOtherServersRunners(t *testing.T) {
	h := newWorkerHarness(t, nil)
	a := h.join("fsn1-01")
	b := h.join("fsn1-02")
	// One runner wanted: an idle one on b, idle past its timeout, and one
	// still registering on a, which is drained.
	lostRunners(h, b, map[string]string{"fc-idle": agentapi.PhaseIdle})
	h.now = h.now.Add(20 * time.Minute)
	h.registering(a, "fc-registering")
	h.tx(func(q *db.Queries, _ int64) error {
		_, err := q.SetServerDraining(context.Background(), db.SetServerDrainingParams{Draining: 1, Name: a.name})
		return err
	})
	h.live(1)
	h.reconcile()
	require.Equal(t, endDrained, h.runner("fc-registering").EndReason)
	require.Equal(t, agentapi.PhaseIdle, h.runner("fc-idle").Phase, "still wanted")
}

func TestARunnerOnALostAndDrainingServerEndsAsLost(t *testing.T) {
	h := newWorkerHarness(t, nil)
	a := h.join("fsn1-01")
	h.registering(a, "fc-registering")
	h.tx(func(q *db.Queries, _ int64) error {
		_, err := q.SetServerDraining(context.Background(), db.SetServerDrainingParams{Draining: 1, Name: a.name})
		return err
	})
	h.w.serverLost = func(string) bool { return true }
	h.live(1)
	h.reconcile()
	require.Equal(t, endLost, h.runner("fc-registering").EndReason)
}

func TestAServerRelabeledWhileARunnerIsPlacedGetsNoRunner(t *testing.T) {
	h := newSchedHarness(t, "spread")
	h.scaleSet("linux", nil, "sha256:1")
	a, _ := h.server("fsn1-01", roomy(), "sha256:1")
	h.s.beforeCommit = func() {
		h.tx(func(q *db.Queries, _ int64) error {
			_, err := q.SetServerLabels(context.Background(), db.SetServerLabelsParams{Labels: `{"zone":"fsn1"}`, Dedicated: `["zone"]`, Name: a.name})
			return err
		})
	}
	h.pending("linux", "fc-1", 4096)
	h.pass()
	server, why := h.placedOn("fc-1")
	require.Empty(t, server)
	require.Contains(t, why, "labels changed")
}

func TestADeletedServerGetsNoRunner(t *testing.T) {
	h := newSchedHarness(t, "spread")
	h.scaleSet("linux", nil, "sha256:1")
	a, _ := h.server("fsn1-01", roomy(), "sha256:1")
	h.s.beforeCommit = func() {
		h.tx(func(q *db.Queries, _ int64) error {
			_, err := q.DeleteServer(context.Background(), a.id)
			return err
		})
	}
	h.pending("linux", "fc-1", 4096)
	require.NoError(t, h.s.pass(context.Background()))
	server, why := h.placedOn("fc-1")
	require.Empty(t, server)
	require.Contains(t, why, "deleted")
}
