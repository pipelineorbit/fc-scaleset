package controller

import (
	"context"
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

	require.False(t, b.fail("r1", now))
	require.False(t, b.fail("r2", now))
	require.True(t, b.fail("r3", now), "three in a row open it")
	ok, _ := allows()
	require.False(t, ok)
	now = now.Add(breakerFirstWait)
	ok, trial := allows()
	require.True(t, ok)
	require.True(t, trial, "one runner through")

	// The runner let through fails: open again, with twice the wait.
	b.trial, b.trialAt = "t1", now
	ok, _ = allows()
	require.False(t, ok, "only one runner at a time")
	require.False(t, b.fail("old", now), "a runner placed before it opened doesn't count")
	require.True(t, b.fail("t1", now))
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
	require.True(t, b.fail("r4", now))
	require.Equal(t, 4*breakerFirstWait, b.wait)

	// The waits stop at the maximum.
	for range 10 {
		b.trial = "t"
		b.fail("t", now)
	}
	require.Equal(t, breakerMaxWait, b.wait)

	// After its probation, it starts over.
	b.succeed(now, now)
	now = now.Add(breakerProbation)
	require.False(t, b.fail("r5", now))
	require.False(t, b.fail("r6", now))
	require.True(t, b.fail("r7", now))
	require.Equal(t, breakerFirstWait, b.wait)
}

func TestABreakerTakesBackAShortJob(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	b := &breaker{}
	b.fail("r1", now)
	b.fail("r2", now)
	b.fail("r3", now)
	require.True(t, b.open)
	require.True(t, b.takeBack("r2"), "the third failure in a row is undone")
	require.False(t, b.open)
	require.Equal(t, []string{"r1", "r3"}, b.fails, "two in a row are left")
	require.True(t, b.fail("r4", now))

	// A failure that isn't what opened it changes nothing.
	require.False(t, b.takeBack("other"))
	require.True(t, b.open)
}

func TestRefusalsOpenAServersBreaker(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	b := &breaker{}
	require.False(t, b.refuse("r1", now))
	require.False(t, b.refuse("r2", now))
	require.True(t, b.refuse("r3", now))
	require.True(t, b.open)
}

func TestFailuresCountAgainstWhatTheyAreTheFaultOf(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	bs := newBreakers(slog.New(slog.DiscardHandler), func() time.Time { return now })
	server := "s1"
	rn := func(name string) db.Runner {
		return db.Runner{Name: name, ScaleSet: "linux", ServerID: &server, ServerName: "fsn1-01"}
	}
	ok := func() bool { ok, _ := bs.allows("linux", server, false); return ok }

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
	other, _ := bs.allows("windows", server, false)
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
	bs.takeBack("h")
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
	h.registering(a, "fc-4")
	h.reconcile()
	listening := vm("fc-4", agentapi.VMRunning)
	listening.Listening = true
	r.send(listening)
	require.Equal(t, agentapi.PhaseIdle, h.runner("fc-4").Phase)
	require.Empty(t, brk.sets[breakerKey{"linux", a.id}].fails)
}
