package controller

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/stretchr/testify/require"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
)

func TestABreakerOpensWaitsAndCloses(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	b := &breaker{}
	allows := func() (bool, bool) { return b.allows(now) }

	require.False(t, b.fail("r1", now, now))
	require.False(t, b.fail("r2", now, now))
	require.True(t, b.fail("r3", now, now), "three in a row open it")
	ok, _ := allows()
	require.False(t, ok)
	now = now.Add(breakerFirstWait)
	ok, trial := allows()
	require.True(t, ok)
	require.True(t, trial, "one runner through")

	// The runner let through fails: open again, with twice the wait.
	b.trial = "t1"
	ok, _ = allows()
	require.False(t, ok, "only one runner at a time")
	require.False(t, b.fail("old", now.Add(-time.Hour), now), "a runner placed before it opened doesn't count")
	require.True(t, b.fail("t1", now, now))
	require.Equal(t, 2*breakerFirstWait, b.wait)

	// A runner placed before it opened getting to listening doesn't close
	// it; one placed after does, on probation.
	require.False(t, b.succeed(now.Add(-time.Second), now))
	require.True(t, b.succeed(now, now))
	ok, trial = allows()
	require.True(t, ok)
	require.False(t, trial)

	// One failure on probation opens it again, with a longer wait.
	now = now.Add(time.Minute)
	require.True(t, b.fail("r4", now, now))
	require.Equal(t, 4*breakerFirstWait, b.wait)

	// The waits stop at the maximum.
	for range 10 {
		b.trial = "t"
		b.fail("t", now, now)
	}
	require.Equal(t, breakerMaxWait, b.wait)

	// After its probation, it starts over.
	b.succeed(now, now)
	now = now.Add(breakerProbation)
	require.False(t, b.fail("r5", now, now))
	require.False(t, b.fail("r6", now, now))
	require.True(t, b.fail("r7", now, now))
	require.Equal(t, breakerFirstWait, b.wait)
}

func TestABreakerTakesBackAShortJob(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	b := &breaker{}
	b.fail("r1", now, now)
	b.fail("r2", now, now)
	b.fail("r3", now, now)
	require.True(t, b.open)
	require.True(t, b.takeBack("r2", now), "the third failure in a row is undone")
	require.False(t, b.open)
	require.Equal(t, []string{"r3"}, b.fails, "a short job is a success: only what failed after it counts")
	require.False(t, b.fail("r4", now, now), "not on probation: its opening was undone")
	require.True(t, b.fail("r5", now, now))

	// On a closed breaker, the failures before the short job stop counting
	// too.
	c := &breaker{}
	c.fail("x", now, now)
	c.fail("y", now, now)
	require.False(t, c.takeBack("y", now))
	require.Empty(t, c.fails)

	// A failure that isn't what opened it changes nothing.
	require.False(t, b.takeBack("other", now))
	require.True(t, b.open)
}

func TestRefusalsOpenAServersBreaker(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	b := &breaker{}
	require.False(t, b.refuse("r1", now, now))
	require.False(t, b.refuse("r2", now, now))
	require.True(t, b.refuse("r3", now, now))
	require.True(t, b.open)
}

func TestFailuresCountAgainstWhatTheyAreTheFaultOf(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	bs := newBreakers(slog.New(slog.DiscardHandler), func() time.Time { return now })
	server := "s1"
	rn := func(name string) db.Runner {
		return db.Runner{Name: name, ScaleSet: "linux", ServerID: &server, ServerName: "fsn1-01"}
	}
	ok := func() bool { ok, _, _ := bs.allows("linux", server, false); return ok }

	// The server couldn't start them, or they never ran.
	bs.ended(rn("a"), endBootFailed)
	bs.ended(rn("b"), endBootTimeout)
	bs.ended(rn("c"), endBootFailed)
	require.True(t, bs.servers[server].open)
	require.Empty(t, bs.openOn("linux"))
	require.False(t, ok())

	// They ran, and ended or never listened: the scale set's fault there.
	bs = newBreakers(slog.New(slog.DiscardHandler), func() time.Time { return now })
	bs.vmRunning("d")
	bs.ended(rn("d"), endBootTimeout)
	bs.ended(rn("e"), endExited)
	bs.ended(rn("f"), endExited)
	require.Nil(t, bs.servers[server], "nothing against the server")
	require.Equal(t, map[string]bool{server: true}, bs.openOn("linux"))
	require.False(t, ok())
	other, _, _ := bs.allows("windows", server, false)
	require.True(t, other, "other scale sets carry on there")

	// Ends that aren't failures count for nothing.
	bs = newBreakers(slog.New(slog.DiscardHandler), func() time.Time { return now })
	for _, reason := range []string{endCompleted, endScaledDown, endLifetime, endLost, endInterrupted, endAgentRestarted} {
		bs.ended(rn(reason), reason)
		bs.ended(rn(reason+"2"), reason)
		bs.ended(rn(reason+"3"), reason)
	}
	require.True(t, ok())

	// A job message for an exit takes its failure back.
	bs.ended(rn("g"), endExited)
	bs.ended(rn("h"), endExited)
	bs.ended(rn("i"), endExited)
	require.False(t, ok())
	bs.takeBack(rn("h"))
	require.True(t, ok())
}

func TestAScaleSetFailingOnTwoServersIsHeldEverywhere(t *testing.T) {
	h := newSchedHarness(t, "spread")
	h.s.breakers = newBreakers(slog.New(slog.DiscardHandler), func() time.Time { return h.srv.now() })
	h.scaleSet("linux", nil, "sha256:1")
	a, _ := h.server("fsn1-01", roomy(), "sha256:1")
	b, _ := h.server("fsn1-02", roomy(), "sha256:1")
	h.server("fsn1-03", roomy(), "sha256:1")
	fail := func(on agent) {
		for _, name := range []string{"x", "y", "z"} {
			h.s.breakers.ended(db.Runner{Name: on.name + name, ScaleSet: "linux", ServerID: &on.id, ServerName: on.name}, endExited)
		}
	}

	fail(a)
	h.pending("linux", "fc-1", 4096)
	h.pass()
	server, _ := h.placedOn("fc-1")
	require.NotEqual(t, "fsn1-01", server, "not where it failed")
	require.NotEmpty(t, server, "but elsewhere: one server isn't enough to hold it")

	fail(b)
	h.pending("linux", "fc-2", 4096)
	h.pass()
	server, why := h.placedOn("fc-2")
	require.Empty(t, server, "held everywhere")
	require.Contains(t, why, "breaker")

	// After the wait, one runner through on a server it failed on.
	h.advance(breakerFirstWait)
	h.pass()
	server, _ = h.placedOn("fc-2")
	require.Contains(t, []string{"fsn1-01", "fsn1-02"}, server)
}

func TestAScaleSetFailingOnItsOnlyServerIsHeld(t *testing.T) {
	h := newSchedHarness(t, "spread")
	h.s.breakers = newBreakers(slog.New(slog.DiscardHandler), func() time.Time { return h.srv.now() })
	h.scaleSet("linux", func(c *ScaleSetConfig) { c.ServerLabels = map[string]string{"zone": "fsn1"} }, "sha256:1")
	h.scaleSet("other", nil, "sha256:1")
	a, _ := h.server("fsn1-01", roomy(), "sha256:1")
	b, _ := h.server("fsn1-02", roomy(), "sha256:1")
	require.NoError(t, h.st.Tx(t.Context(), func(q *db.Queries) error {
		_, err := q.SetServerLabels(t.Context(), db.SetServerLabelsParams{Labels: `{"zone":"hel1"}`, Dedicated: "[]", Name: b.name})
		return err
	}))
	for _, name := range []string{"x", "y", "z"} {
		h.s.breakers.ended(db.Runner{Name: name, ScaleSet: "linux", ServerID: &a.id, ServerName: a.name}, endExited)
	}
	h.pending("linux", "fc-1", 4096)
	h.pending("other", "fc-2", 4096)
	h.pass()
	server, _ := h.placedOn("fc-1")
	require.Empty(t, server)
	server, _ = h.placedOn("fc-2")
	require.NotEmpty(t, server, "other scale sets carry on")
}

func TestRunnersFromReportsAndJobMessagesWorkTheBreakers(t *testing.T) {
	h := newWorkerHarness(t, nil)
	brk := newBreakers(slog.New(slog.DiscardHandler), func() time.Time { return h.now })
	h.srv.fleet.breakers, h.w.breakers = brk, brk
	h.srv.now = func() time.Time { return h.now }
	a := h.join("fsn1-01")
	r := h.reporter(a)
	open := func() bool { return brk.openOn("linux")[a.id] }
	names := []string{"fc-1", "fc-2", "fc-3"}
	for _, name := range names {
		h.registering(a, name)
	}
	h.live(3)
	h.reconcile()

	// Three guests that exited before a job, then a short job's message
	// for one of them.
	r.send(vm("fc-1", agentapi.VMExited), vm("fc-2", agentapi.VMExited), vm("fc-3", agentapi.VMExited))
	require.True(t, open())
	require.NoError(t, h.w.Scale(context.Background(), &scaleset.RunnerScaleSetMessage{
		JobCompletedMessages: []*scaleset.JobCompleted{{RunnerName: "fc-2", JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 1}}},
	}))
	require.False(t, open(), "its failure is taken back")

	// A runner placed now that gets to listening keeps it closed and
	// clears the count.
	h.tx(func(q *db.Queries, rev int64) error {
		ctx := context.Background()
		if err := q.InsertRunner(ctx, db.InsertRunnerParams{Name: "fc-4", ScaleSet: "linux", VCPUs: 2, MemoryMiB: 4096, DiskGiB: 20, CreatedAt: 1}); err != nil {
			return err
		}
		_, err := q.MarkRegistering(ctx, db.MarkRegisteringParams{ServerID: &a.id, ServerName: a.name, Image: repo + "@sha256:1", Now: h.now.UnixMilli(), Revision: rev, Name: "fc-4"})
		return err
	})
	h.reconcile()
	listening := vm("fc-4", agentapi.VMRunning)
	listening.Listening = true
	r.send(listening)
	require.Equal(t, agentapi.PhaseIdle, h.runner("fc-4").Phase)
	require.Empty(t, brk.sets[breakerKey{"linux", a.id}].fails)
}

func TestAnExitSettledBeforeItsEndIsntAFailure(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	bs := newBreakers(slog.New(slog.DiscardHandler), func() time.Time { return now })
	server := "s1"
	rn := func(name string) db.Runner { return db.Runner{Name: name, ScaleSet: "linux", ServerID: &server} }
	// The job message's settlement committed before the exit was counted.
	bs.takeBack(db.Runner{Name: "b", ScaleSet: "linux", ServerID: &server})
	for _, name := range []string{"a", "b", "c"} {
		bs.ended(rn(name), endExited)
	}
	require.Empty(t, bs.openOn("linux"))
	require.Equal(t, []string{"c"}, bs.sets[breakerKey{"linux", server}].fails, "the short job was a success")
}

func TestAShortJobCountsTheSameWhicheverMessageComesFirst(t *testing.T) {
	server := "s1"
	start := time.Unix(1_000_000, 0)
	for _, settleFirst := range []bool{false, true} {
		now := start
		bs := newBreakers(slog.New(slog.DiscardHandler), func() time.Time { return now })
		rn := func(name string) db.Runner {
			return db.Runner{Name: name, ScaleSet: "linux", ServerID: &server, RegisteringAt: new(now.UnixMilli())}
		}
		shortJob := func(name string) {
			if settleFirst {
				bs.takeBack(rn(name))
				bs.ended(rn(name), endExited)
			} else {
				bs.ended(rn(name), endExited)
				bs.takeBack(rn(name))
			}
		}
		b := bs.set("linux", server)

		// Closed: the failures before it stop counting.
		bs.ended(rn("a"), endExited)
		shortJob("b")
		bs.ended(rn("c"), endExited)
		require.Equal(t, []string{"c"}, b.fails, "settle first: %v", settleFirst)
		require.False(t, b.open)

		// Open: the runner let through ran a short job, which closes it,
		// on probation.
		bs.ended(rn("d"), endExited)
		bs.ended(rn("e"), endExited)
		require.True(t, b.open)
		now = now.Add(breakerFirstWait)
		bs.placed("linux", server, "t")
		shortJob("t")
		require.False(t, b.open, "settle first: %v", settleFirst)
		require.Empty(t, b.trial)
		require.True(t, now.Before(b.probation), "settle first: %v", settleFirst)
	}
}

func TestRunnersPlacedBeforeABreakerOpenedDontCountAfterItCloses(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	before := now.Add(-time.Minute)
	b := &breaker{}
	b.fail("r1", before, now)
	b.fail("r2", before, now)
	b.fail("r3", before, now)
	now = now.Add(breakerFirstWait)
	b.trial = "t"
	require.True(t, b.succeed(now, now))

	// On probation, a late failure of a runner placed before it opened.
	require.False(t, b.fail("late", before, now))
	require.False(t, b.open)
	// And a late success of one doesn't clear what counts.
	require.False(t, b.fail("new", now, now.Add(breakerProbation)))
	b.succeed(before, now)
	require.Equal(t, []string{"new"}, b.fails)
}

func TestARefusedTrialOpensTheBreakerAgain(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	b := &breaker{}
	b.refuse("r1", now, now)
	b.refuse("r2", now, now)
	b.refuse("r3", now, now)
	require.True(t, b.open)
	now = now.Add(breakerFirstWait)
	b.trial = "t"
	require.True(t, b.refuse("t", now, now))
	require.Empty(t, b.trial)
	require.Equal(t, 2*breakerFirstWait, b.wait)
	now = now.Add(2 * breakerFirstWait)
	ok, trial := b.allows(now)
	require.True(t, ok && trial, "another runner through after the longer wait")
}

func TestARunnerThatTookAJobClosesItsBreaker(t *testing.T) {
	h := newWorkerHarness(t, nil)
	brk := newBreakers(slog.New(slog.DiscardHandler), func() time.Time { return h.now })
	h.srv.fleet.breakers, h.w.breakers = brk, brk
	a := h.join("fsn1-01")
	h.registering(a, "fc-1")
	h.live(1)
	h.reconcile()
	b := brk.set("linux", a.id)
	b.open, b.openedAt, b.wait = true, time.UnixMilli(0), breakerFirstWait

	// JobStarted arrives before any report shows it listening.
	require.NoError(t, h.w.Scale(context.Background(), &scaleset.RunnerScaleSetMessage{
		JobStartedMessages: []*scaleset.JobStarted{{RunnerName: "fc-1", JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 1}}},
	}))
	require.Equal(t, agentapi.PhaseBusy, h.runner("fc-1").Phase)
	require.False(t, b.open)
}

func TestAPlacementThatDidntCommitLeavesTheBreakersTrialFree(t *testing.T) {
	h := newSchedHarness(t, "spread")
	h.s.breakers = newBreakers(slog.New(slog.DiscardHandler), func() time.Time { return h.srv.now() })
	h.scaleSet("linux", nil, "sha256:1")
	a, r := h.server("fsn1-01", roomy(), "sha256:1")
	for _, name := range []string{"x", "y", "z"} {
		h.s.breakers.ended(db.Runner{Name: name, ScaleSet: "linux", ServerID: &a.id, ServerName: a.name}, endExited)
	}
	h.advance(breakerFirstWait)

	// The server reports while the pass places a runner: the placement
	// is dropped, and the breaker isn't left waiting for it.
	h.s.afterRead = func(string) {
		h.s.afterRead = nil
		h.report(r, roomy(), nil, "sha256:1")
	}
	h.pending("linux", "fc-1", 4096)
	h.pass()
	server, _ := h.placedOn("fc-1")
	require.Empty(t, server)
	require.Empty(t, h.s.breakers.sets[breakerKey{"linux", a.id}].trial)

	h.pending("linux", "fc-2", 4096)
	h.pass()
	one, _ := h.placedOn("fc-1")
	two, _ := h.placedOn("fc-2")
	require.Equal(t, 1, btoi(one != "")+btoi(two != ""), "one runner through, no more")
	require.NotEmpty(t, h.s.breakers.sets[breakerKey{"linux", a.id}].trial)
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

func TestABreakerThatOpensWhileARunnerIsPlacedStopsIt(t *testing.T) {
	h := newSchedHarness(t, "spread")
	h.s.breakers = newBreakers(slog.New(slog.DiscardHandler), func() time.Time { return h.srv.now() })
	h.scaleSet("linux", nil, "sha256:1")
	a, _ := h.server("fsn1-01", roomy(), "sha256:1")
	// Boot timeouts counted by a worker between the choice and the commit.
	h.s.beforeCommit = func() {
		for _, name := range []string{"x", "y", "z"} {
			h.s.breakers.ended(db.Runner{Name: name, ScaleSet: "linux", ServerID: &a.id, ServerName: a.name}, endBootTimeout)
		}
	}
	h.pending("linux", "fc-1", 4096)
	h.pass()
	server, why := h.placedOn("fc-1")
	require.Empty(t, server)
	require.Contains(t, why, "breaker")
}

func TestARefusalOnProbationOpensTheBreaker(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	b := &breaker{}
	b.refuse("r1", now, now)
	b.refuse("r2", now, now)
	b.refuse("r3", now, now)
	now = now.Add(breakerFirstWait)
	require.True(t, b.succeed(now, now))
	require.True(t, b.refuse("r4", now, now))
	require.Equal(t, 2*breakerFirstWait, b.wait)
}

func TestAnEndedRunnerStillReportedListeningCountsOnce(t *testing.T) {
	h := newWorkerHarness(t, nil)
	brk := newBreakers(slog.New(slog.DiscardHandler), func() time.Time { return h.now })
	h.srv.fleet.breakers, h.w.breakers = brk, brk
	h.srv.now = func() time.Time { return h.now }
	a := h.join("fsn1-01")
	r := h.reporter(a)
	h.registering(a, "fc-1")
	h.live(1)
	h.reconcile()

	// It listened, then exited before a job: one success, then a failure.
	exited := vm("fc-1", agentapi.VMExited)
	exited.Listening = true
	r.send(exited)
	b := brk.set("linux", a.id)
	require.Equal(t, []string{"fc-1"}, b.fails)
	// Its agent reports it until it's done: no second success.
	r.send(exited)
	require.Equal(t, []string{"fc-1"}, b.fails)

	// Once it's terminated, nothing of it is kept.
	h.reconcile()
	require.Equal(t, "terminated", h.runner("fc-1").Phase)
	brk.mu.Lock()
	defer brk.mu.Unlock()
	require.NotContains(t, brk.listened, "fc-1")
}

func TestATrialThatEndsWithoutFailingFreesItsBreaker(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	bs := newBreakers(slog.New(slog.DiscardHandler), func() time.Time { return now })
	server := "s1"
	rn := func(name string) db.Runner {
		return db.Runner{Name: name, ScaleSet: "linux", ServerID: &server, RegisteringAt: new(now.UnixMilli())}
	}
	for _, name := range []string{"a", "b", "c"} {
		bs.ended(rn(name), endExited)
	}
	now = now.Add(breakerFirstWait)
	bs.placed("linux", server, "t1")
	ok, _, _ := bs.allows("linux", server, false)
	require.False(t, ok, "one at a time")

	// Scaled down before it could show anything.
	bs.ended(rn("t1"), endScaledDown)
	ok, tr, _ := bs.allows("linux", server, false)
	require.True(t, ok && tr.set, "the next runner goes through at once")

	// A trial that fails still opens it again.
	bs.placed("linux", server, "t2")
	bs.ended(rn("t2"), endExited)
	b := bs.sets[breakerKey{"linux", server}]
	require.Equal(t, 2*breakerFirstWait, b.wait)
	require.Empty(t, b.trial)

	// And one that's terminated without an end counted frees it too.
	now = now.Add(2 * breakerFirstWait)
	bs.placed("linux", server, "t3")
	bs.forget("t3")
	require.Empty(t, b.trial)
}

func TestAHoldLiftsWhenTheServersItFailedOnGoAway(t *testing.T) {
	h := newSchedHarness(t, "spread")
	h.s.breakers = newBreakers(slog.New(slog.DiscardHandler), func() time.Time { return h.srv.now() })
	h.scaleSet("linux", nil, "sha256:1")
	a, _ := h.server("fsn1-01", roomy(), "sha256:1")
	b, _ := h.server("fsn1-02", roomy(), "sha256:1")
	_, c := h.server("fsn1-03", roomy(), "sha256:1")
	for _, on := range []agent{a, b} {
		for _, name := range []string{"x", "y", "z"} {
			h.s.breakers.ended(db.Runner{Name: on.name + name, ScaleSet: "linux", ServerID: &on.id, ServerName: on.name}, endExited)
		}
	}
	h.pending("linux", "fc-1", 4096)
	h.pass()
	server, _ := h.placedOn("fc-1")
	require.Empty(t, server, "held")

	// The two servers stop reporting; the third carries on.
	h.advance(readyWithin + time.Second)
	h.report(c, roomy(), nil, "sha256:1")
	h.pass()
	server, _ = h.placedOn("fc-1")
	require.Equal(t, "fsn1-03", server)
}

func TestATrialHoldsItsBreakerUntilItsRunnerEnds(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	bs := newBreakers(slog.New(slog.DiscardHandler), func() time.Time { return now })
	server := "s1"
	rn := func(name string) db.Runner {
		return db.Runner{Name: name, ScaleSet: "linux", ServerID: &server, RegisteringAt: new(now.UnixMilli())}
	}
	for _, name := range []string{"a", "b", "c"} {
		bs.ended(rn(name), endExited)
	}
	now = now.Add(breakerFirstWait)
	bs.placed("linux", server, "t")
	// However long it takes to register and boot.
	now = now.Add(time.Hour)
	ok, _, _ := bs.allows("linux", server, false)
	require.False(t, ok)
	// Its failure, when it comes, still counts.
	bs.vmRunning("t")
	bs.ended(rn("t"), endBootTimeout)
	require.Equal(t, 2*breakerFirstWait, bs.sets[breakerKey{"linux", server}].wait)
}

func TestABootTimeoutIsCountedBeforeAReportCanEndItsRunner(t *testing.T) {
	h := newWorkerHarness(t, nil)
	brk := newBreakers(slog.New(slog.DiscardHandler), func() time.Time { return h.now })
	h.srv.fleet.breakers, h.w.breakers = brk, brk
	h.w.lockServer = func(id string) func() { return h.srv.lockServers([]string{id}) }
	h.srv.now = func() time.Time { return h.now }
	a := h.join("fsn1-01")
	r := h.reporter(a)
	h.registering(a, "fc-1")
	h.live(1)
	h.reconcile()
	r.send(vm("fc-1", agentapi.VMRunning)) // running, never listening
	h.now = h.now.Add(bootTimeout)

	// Its exit is reported while the worker ends it for its boot timeout.
	done := make(chan error, 1)
	h.w.afterStopUnbusy = func() {
		h.w.afterStopUnbusy = nil
		go func() {
			rev, _ := h.st.Read.CurrentRevision(context.Background())
			r.seq++
			_, _, err := r.c.Status(context.Background(), agentapi.Status{
				Seq: r.seq, ObservedController: h.srv.instance, ObservedRevision: rev,
				Host: hostJSON(t, 8), Images: []byte(`[]`), MicroVMs: []agentapi.MicroVM{vm("fc-1", agentapi.VMExited)},
			})
			done <- err
		}()
		select {
		case err := <-done:
			done <- err
			t.Error("the report was applied before the boot timeout was counted")
		case <-time.After(200 * time.Millisecond):
		}
	}
	h.reconcile()
	require.NoError(t, <-done)
	require.Equal(t, "terminated", h.runner("fc-1").Phase)
	require.Equal(t, []string{"fc-1"}, brk.sets[breakerKey{"linux", a.id}].fails, "the image's fault: it ran")
	require.Nil(t, brk.servers[a.id])
}

func TestAHoldIgnoresServersThatTakeNoRunners(t *testing.T) {
	h := newSchedHarness(t, "spread")
	h.s.breakers = newBreakers(slog.New(slog.DiscardHandler), func() time.Time { return h.srv.now() })
	h.scaleSet("linux", nil, "sha256:1")
	a, _ := h.server("fsn1-01", roomy(), "sha256:1")
	b, _ := h.server("fsn1-02", roomy(), "sha256:1")
	h.server("fsn1-03", roomy(), "sha256:1")
	for _, on := range []agent{a, b} {
		for _, name := range []string{"x", "y", "z"} {
			h.s.breakers.ended(db.Runner{Name: on.name + name, ScaleSet: "linux", ServerID: &on.id, ServerName: on.name}, endExited)
		}
		h.tx(func(q *db.Queries, _ int64) error {
			_, err := q.SetServerCordoned(context.Background(), db.SetServerCordonedParams{Cordoned: 1, Name: on.name})
			return err
		})
	}
	h.pending("linux", "fc-1", 4096)
	h.pass()
	server, _ := h.placedOn("fc-1")
	require.Equal(t, "fsn1-03", server, "the cordoned servers can't take a runner to close their breakers")
}

func TestAnAgentRestartFreesATrialItEnded(t *testing.T) {
	h := newHarness(t)
	brk := newBreakers(slog.New(slog.DiscardHandler), func() time.Time { return h.srv.now() })
	h.srv.fleet.breakers = brk
	advance := h.fakeClock()
	a := h.join("fsn1-01")
	h.connect(a, run1)
	for _, name := range []string{"x", "y", "z"} {
		brk.ended(db.Runner{Name: name, ScaleSet: "linux", ServerID: &a.id, ServerName: a.name}, endBootFailed)
	}
	advance(breakerFirstWait)
	// The runner let through is still registering when the agent restarts.
	h.tx(func(q *db.Queries, rev int64) error {
		ctx := context.Background()
		if err := q.InsertRunner(ctx, db.InsertRunnerParams{Name: "fc-trial", ScaleSet: "linux", VCPUs: 2, MemoryMiB: 4096, DiskGiB: 20, CreatedAt: 1}); err != nil {
			return err
		}
		_, err := q.MarkRegistering(ctx, db.MarkRegisteringParams{ServerID: &a.id, ServerName: a.name, Image: repo + "@sha256:1", Now: h.srv.now().UnixMilli(), Revision: rev, Name: "fc-trial"})
		return err
	})
	brk.placed("linux", a.id, "fc-trial")
	ok, _, _ := brk.allows("linux", a.id, false)
	require.False(t, ok)

	h.connect(a, agentapi.Run{Number: 2, ID: "bbbb"})
	require.Equal(t, "terminated", h.runner("fc-trial").Phase)
	ok, tr, _ := brk.allows("linux", a.id, false)
	require.True(t, ok && tr.server, "the next runner goes through")
}

func TestUndoingAnOpeningRestoresItsWait(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	b := &breaker{}
	b.fail("a", now, now)
	b.fail("b", now, now)
	b.fail("c", now, now)
	b.trial = "t"
	b.fail("t", now, now)
	require.Equal(t, 2*breakerFirstWait, b.wait)
	b.succeed(now, now)

	// On probation, a failure that turns out to be a short job.
	b.fail("x", now, now)
	require.Equal(t, 4*breakerFirstWait, b.wait)
	b.takeBack("x", now)
	require.Equal(t, 2*breakerFirstWait, b.wait)
	b.fail("y", now, now)
	require.Equal(t, 4*breakerFirstWait, b.wait, "not eight times: the undone opening doesn't count")
}

func TestATrialWhoseRegistrationFailsFreesItsBreaker(t *testing.T) {
	h := newWorkerHarness(t, nil)
	brk := newBreakers(slog.New(slog.DiscardHandler), func() time.Time { return h.now })
	h.w.breakers = brk
	a := h.join("fsn1-01")
	for _, name := range []string{"x", "y", "z"} {
		brk.ended(db.Runner{Name: name, ScaleSet: "linux", ServerID: &a.id, ServerName: a.name}, endBootFailed)
	}
	h.now = h.now.Add(breakerFirstWait)
	h.registering(a, "fc-trial")
	brk.placed("linux", a.id, "fc-trial")
	h.gh.mu.Lock()
	h.gh.jitErr = errors.New("GitHub is down")
	h.gh.mu.Unlock()
	h.live(1)
	h.reconcile()
	require.Equal(t, endRegistrationFailed, h.runner("fc-trial").EndReason)
	ok, tr, _ := brk.allows("linux", a.id, false)
	require.True(t, ok && tr.server, "the next runner goes through at once")
}

func TestAShortJobSettledFirstFreesTheServersTrialToo(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	bs := newBreakers(slog.New(slog.DiscardHandler), func() time.Time { return now })
	server := "s1"
	rn := func(name string) db.Runner {
		return db.Runner{Name: name, ScaleSet: "linux", ServerID: &server, RegisteringAt: new(now.UnixMilli())}
	}
	for _, name := range []string{"a", "b", "c"} {
		bs.ended(rn(name), endBootFailed)
	}
	now = now.Add(breakerFirstWait)
	bs.placed("linux", server, "t")
	bs.takeBack(rn("t"))
	bs.ended(rn("t"), endExited)
	require.Empty(t, bs.servers[server].trial)
}

func TestALateCallbackAboutATerminatedRunnerKeepsNothing(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	bs := newBreakers(slog.New(slog.DiscardHandler), func() time.Time { return now })
	server := "s1"
	rn := db.Runner{Name: "r", ScaleSet: "linux", ServerID: &server}
	// Terminated by a report while a JobStarted for it was being handled.
	bs.forget("r")
	bs.listening(rn)
	bs.vmRunning("r")
	require.Empty(t, bs.listened)
	require.Empty(t, bs.running)
	require.True(t, bs.gone["r"].listened, "its success counted, once")
	// And what's kept of terminations doesn't grow either.
	now = now.Add(settleWindow + time.Second)
	bs.forget("other")
	require.NotContains(t, bs.gone, "r")
}

func TestASuccessAfterItsRunnerWasTerminatedStillCountsOnce(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	bs := newBreakers(slog.New(slog.DiscardHandler), func() time.Time { return now })
	server := "s1"
	rn := func(name string) db.Runner {
		return db.Runner{Name: name, ScaleSet: "linux", ServerID: &server, RegisteringAt: new(now.UnixMilli())}
	}
	for _, name := range []string{"a", "b", "c"} {
		bs.ended(rn(name), endExited)
	}
	now = now.Add(breakerFirstWait)
	bs.placed("linux", server, "t")
	// JobStarted and JobCompleted committed together; its exit report
	// terminated it before the success was counted.
	bs.forget("t")
	bs.listening(rn("t"))
	b := bs.sets[breakerKey{"linux", server}]
	require.False(t, b.open, "the probe succeeded")

	// A second report of the same success counts for nothing.
	b.fail("d", now, now.Add(breakerProbation))
	bs.listening(rn("t"))
	require.Equal(t, []string{"d"}, b.fails)
}

func TestAShortJobClosesTheServersBreakerItWasLetThrough(t *testing.T) {
	server := "s1"
	start := time.Unix(1_000_000, 0)
	for _, settleFirst := range []bool{false, true} {
		now := start
		bs := newBreakers(slog.New(slog.DiscardHandler), func() time.Time { return now })
		rn := func(name string) db.Runner {
			return db.Runner{Name: name, ScaleSet: "linux", ServerID: &server, RegisteringAt: new(now.UnixMilli())}
		}
		for _, name := range []string{"a", "b", "c"} {
			bs.ended(rn(name), endBootFailed)
		}
		now = now.Add(breakerFirstWait)
		bs.placed("linux", server, "t")
		// Its job was so short the guest exited before JobStarted came.
		if settleFirst {
			bs.takeBack(rn("t"))
			bs.ended(rn("t"), endExited)
		} else {
			bs.ended(rn("t"), endExited)
			bs.takeBack(rn("t"))
		}
		require.False(t, bs.servers[server].open, "settle first: %v", settleFirst)
		if b := bs.sets[breakerKey{"linux", server}]; b != nil {
			require.Empty(t, b.fails, "settle first: %v", settleFirst)
		}
	}
}

// trialHarness is a worker harness whose scale set's breaker on a server
// is open and has let fc-trial through, which is starting.
func trialHarness(t *testing.T) (*workerHarness, *breakers, agent, *reporter) {
	h := newWorkerHarness(t, nil)
	brk := newBreakers(slog.New(slog.DiscardHandler), func() time.Time { return h.now })
	h.srv.fleet.breakers, h.w.breakers = brk, brk
	h.w.lockServer = func(id string) func() { return h.srv.lockServers([]string{id}) }
	h.srv.now = func() time.Time { return h.now }
	a := h.join("fsn1-01")
	r := h.reporter(a)
	for _, name := range []string{"x", "y", "z"} {
		brk.ended(db.Runner{Name: name, ScaleSet: "linux", ServerID: &a.id, ServerName: a.name}, endExited)
	}
	h.now = h.now.Add(breakerFirstWait)
	h.tx(func(q *db.Queries, rev int64) error {
		ctx := context.Background()
		if err := q.InsertRunner(ctx, db.InsertRunnerParams{Name: "fc-trial", ScaleSet: "linux", VCPUs: 2, MemoryMiB: 4096, DiskGiB: 20, CreatedAt: 1}); err != nil {
			return err
		}
		_, err := q.MarkRegistering(ctx, db.MarkRegisteringParams{ServerID: &a.id, ServerName: a.name, Image: repo + "@sha256:1", Now: h.now.UnixMilli(), Revision: rev, Name: "fc-trial"})
		return err
	})
	brk.placed("linux", a.id, "fc-trial")
	h.live(1)
	h.reconcile()
	require.Equal(t, agentapi.PhaseStarting, h.runner("fc-trial").Phase)
	return h, brk, a, r
}

func TestATrialsFailureCountsBeforeItsRunnerCanBeForgotten(t *testing.T) {
	h, brk, a, r := trialHarness(t)
	// The worker terminates it between the exit's commit and its count.
	done := make(chan error, 1)
	h.srv.fleet.afterCommit = func() {
		h.srv.fleet.afterCommit = nil
		h.tx(func(q *db.Queries, _ int64) error {
			_, err := q.MarkRegistrationRemoved(context.Background(), "fc-trial")
			return err
		})
		rn := h.runner("fc-trial")
		go func() { done <- h.w.terminate(context.Background(), rn) }()
		select {
		case err := <-done:
			done <- err
			t.Error("terminated before the exit was counted")
		case <-time.After(200 * time.Millisecond):
		}
	}
	r.send(vm("fc-trial", agentapi.VMExited))
	require.NoError(t, <-done)
	b := brk.sets[breakerKey{"linux", a.id}]
	require.True(t, b.open)
	require.Equal(t, 2*breakerFirstWait, b.wait, "its failure opened it again")
}

func TestARunnerWhoseJobCompletedBeforeItStartedCountsAsListening(t *testing.T) {
	h, brk, a, _ := trialHarness(t)
	require.NoError(t, h.w.Scale(context.Background(), &scaleset.RunnerScaleSetMessage{
		JobCompletedMessages: []*scaleset.JobCompleted{{RunnerName: "fc-trial", Result: "succeeded", JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 1}}},
	}))
	require.Equal(t, agentapi.PhaseStopping, h.runner("fc-trial").Phase)
	require.False(t, brk.sets[breakerKey{"linux", a.id}].open)
}

func TestARunnerPlacedBeforeItsListenerWentDownFreesItsTrial(t *testing.T) {
	h := newWorkerHarness(t, nil)
	brk := newBreakers(slog.New(slog.DiscardHandler), func() time.Time { return h.now })
	h.w.breakers = brk
	a := h.join("fsn1-01")
	for _, name := range []string{"x", "y", "z"} {
		brk.ended(db.Runner{Name: name, ScaleSet: "other", ServerID: &a.id, ServerName: a.name}, endBootFailed)
	}
	h.now = h.now.Add(breakerFirstWait)
	// Placed as the server's trial, then the listener went down before
	// it was registered.
	h.registering(a, "fc-trial")
	brk.placed("linux", a.id, "fc-trial")
	h.reconcile()
	require.Equal(t, endInterrupted, h.runner("fc-trial").EndReason)
	ok, tr, _ := brk.allows("other", a.id, false)
	require.True(t, ok && tr.server, "other scale sets can use the server again")
}
