// Package storetest runs every query against a real SQLite database: runner
// transitions, the scheduler's sums, agents' watches, retention. Opening the
// store prepares every query, so a query that doesn't match the schema fails
// here even when no test calls it.
package storetest

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pipelineorbit/fc-scaleset/internal/store"
	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
)

var start = time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)

type fixture struct {
	t   *testing.T
	ctx context.Context
	s   *store.Store
	now time.Time
}

func newFixture(t *testing.T) *fixture {
	f := &fixture{t: t, ctx: context.Background(), now: start}
	s, err := store.Open(f.ctx, t.TempDir(), store.Options{Now: func() time.Time { return f.now }})
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
	f.s = s
	return f
}

func (f *fixture) ms() int64 { return f.now.UnixMilli() }

func (f *fixture) advance(d time.Duration) { f.now = f.now.Add(d) }

func ptr[T any](v T) *T { return &v }

// write runs fn in a write transaction.
func (f *fixture) write(fn func(q *db.Queries) error) {
	f.t.Helper()
	require.NoError(f.t, f.s.Tx(f.ctx, fn))
}

// rows runs one conditional update in a transaction that takes a revision
// first, as every change agents see does, and returns the rows it changed.
func (f *fixture) rows(fn func(q *db.Queries, rev int64) (int64, error)) int64 {
	f.t.Helper()
	var n int64
	f.write(func(q *db.Queries) error {
		rev, err := q.NextRevision(f.ctx)
		if err != nil {
			return err
		}
		n, err = fn(q, rev)
		return err
	})
	return n
}

func (f *fixture) runner(name string) db.Runner {
	f.t.Helper()
	r, err := f.s.Read.GetRunner(f.ctx, name)
	require.NoError(f.t, err)
	return r
}

func (f *fixture) addServer(id string) {
	f.t.Helper()
	f.write(func(q *db.Queries) error {
		return q.InsertServer(f.ctx, db.InsertServerParams{
			ID: id, Name: "name-" + id, TokenHash: []byte("hash-" + id), JoinTokenID: "jt1",
			Labels: "{}", Dedicated: "[]", JoinedAt: f.ms(),
		})
	})
}

func (f *fixture) addRunner(name string, vcpus int64) {
	f.t.Helper()
	// Runners are queued by creation time: each one comes a moment later.
	f.advance(time.Millisecond)
	f.write(func(q *db.Queries) error {
		return q.InsertRunner(f.ctx, db.InsertRunnerParams{
			Name: name, ScaleSet: "linux", Image: "img@sha256:1", VCPUs: vcpus, MemoryMiB: vcpus * 1024, DiskGiB: vcpus * 10, CreatedAt: f.ms(),
		})
	})
}

func (f *fixture) register(name, server string) {
	f.t.Helper()
	require.Equal(f.t, int64(1), f.rows(func(q *db.Queries, rev int64) (int64, error) {
		return q.MarkRegistering(f.ctx, db.MarkRegisteringParams{ServerID: &server, ServerName: "name-" + server, Image: "img@sha256:1", Now: f.ms(), Revision: rev, Name: name})
	}))
}

// place moves a pending runner to starting on server, and returns the
// revision it was assigned at.
func (f *fixture) place(name, server string) int64 {
	f.t.Helper()
	f.register(name, server)
	require.Equal(f.t, int64(1), f.rows(func(q *db.Queries, rev int64) (int64, error) {
		return q.MarkRegistrationRequested(f.ctx, db.MarkRegistrationRequestedParams{NextLookupAt: f.ms() + 60_000, Name: name})
	}))
	var assigned int64
	require.Equal(f.t, int64(1), f.rows(func(q *db.Queries, rev int64) (int64, error) {
		assigned = rev
		return q.MarkStarting(f.ctx, db.MarkStartingParams{GitHubRunnerID: 77, StopAt: ptr(f.ms() + 3_600_000), Revision: rev, Now: f.ms(), Name: name})
	}))
	return assigned
}

func (f *fixture) busy(name string) int64 {
	return f.rows(func(q *db.Queries, rev int64) (int64, error) {
		return q.MarkBusy(f.ctx, db.MarkBusyParams{Now: f.ms(), Revision: rev, Name: name})
	})
}

func (f *fixture) stop(name, reason string) int64 {
	return f.rows(func(q *db.Queries, rev int64) (int64, error) {
		return q.StopRunner(f.ctx, db.StopRunnerParams{EndReason: reason, Now: f.ms(), Revision: rev, Name: name})
	})
}

func (f *fixture) vmGone(name string) int64 {
	var n int64
	f.write(func(q *db.Queries) error {
		var err error
		n, err = q.MarkVMGone(f.ctx, db.MarkVMGoneParams{Now: f.ms(), Name: name})
		return err
	})
	return n
}

func (f *fixture) registrationRemoved(name string) int64 {
	var n int64
	f.write(func(q *db.Queries) error {
		var err error
		n, err = q.MarkRegistrationRemoved(f.ctx, name)
		return err
	})
	return n
}

func (f *fixture) terminate(name string) int64 {
	return f.rows(func(q *db.Queries, rev int64) (int64, error) {
		return q.TerminateRunner(f.ctx, db.TerminateRunnerParams{Now: f.ms(), Revision: rev, Name: name})
	})
}

func names(rs []db.Runner) []string {
	out := []string{}
	for _, r := range rs {
		out = append(out, r.Name)
	}
	return out
}

func TestRunnerLifecycle(t *testing.T) {
	f := newFixture(t)
	f.addServer("s1")
	f.addRunner("fc-1", 2)

	r := f.runner("fc-1")
	assert.Equal(t, "pending", r.Phase)
	assert.Equal(t, "none", r.Registration)
	assert.Nil(t, r.ServerID)

	assigned := f.place("fc-1", "s1")
	r = f.runner("fc-1")
	assert.Equal(t, "starting", r.Phase)
	assert.Equal(t, "registered", r.Registration)
	assert.Equal(t, int64(77), r.GitHubRunnerID)
	assert.Nil(t, r.NextLookupAt, "a registered runner needs no lookup")
	assert.Equal(t, assigned, r.AssignedRevision)
	assert.Equal(t, assigned, r.Revision)

	f.advance(time.Second)
	assert.Equal(t, int64(1), f.rows(func(q *db.Queries, rev int64) (int64, error) {
		return q.MarkIdle(f.ctx, db.MarkIdleParams{Now: f.ms(), Revision: rev, Name: "fc-1"})
	}))
	r = f.runner("fc-1")
	assert.Equal(t, "idle", r.Phase)
	assert.Greater(t, r.Revision, assigned, "every change agents see takes a new revision")

	assert.Equal(t, int64(1), f.busy("fc-1"))
	assert.Equal(t, int64(1), f.stop("fc-1", "operator"))
	r = f.runner("fc-1")
	assert.Equal(t, "stopping", r.Phase)
	assert.Equal(t, "stopped", r.Desired)
	assert.Equal(t, "operator", r.EndReason)

	assert.Zero(t, f.terminate("fc-1"), "its microVM is still there")
	assert.Equal(t, int64(1), f.vmGone("fc-1"))
	assert.Zero(t, f.vmGone("fc-1"), "the first report of the exit counts")
	assert.Zero(t, f.terminate("fc-1"), "its registration may still run a job")
	assert.Equal(t, int64(1), f.registrationRemoved("fc-1"))
	assert.Equal(t, int64(1), f.terminate("fc-1"))

	r = f.runner("fc-1")
	assert.Equal(t, "terminated", r.Phase)
	for name, at := range map[string]*int64{"registering": r.RegisteringAt, "starting": r.StartingAt, "idle": r.IdleAt, "busy": r.BusyAt, "stopping": r.StoppingAt, "terminated": r.TerminatedAt} {
		assert.NotNil(t, at, name)
	}
}

func TestJobCompletedGivesTheGuestTimeToExit(t *testing.T) {
	f := newFixture(t)
	f.addServer("s1")
	f.addRunner("fc-1", 2)
	f.place("fc-1", "s1")
	require.Equal(t, int64(1), f.busy("fc-1"))
	before := f.runner("fc-1").Revision

	complete := func(stopAt int64) int64 {
		return f.rows(func(q *db.Queries, rev int64) (int64, error) {
			return q.CompleteRunner(f.ctx, db.CompleteRunnerParams{StopAt: stopAt, Now: f.ms(), Revision: rev, Name: "fc-1"})
		})
	}
	require.Equal(t, int64(1), complete(f.ms()+30_000))
	r := f.runner("fc-1")
	assert.Equal(t, "stopping", r.Phase)
	assert.Equal(t, "running", r.Desired, "the agent doesn't stop it before its stop time")
	assert.Equal(t, "removed", r.Registration)
	assert.Equal(t, "completed", r.EndReason)
	assert.Equal(t, f.ms()+30_000, *r.StopAt, "30 seconds, sooner than its lifetime")
	assert.Greater(t, r.Revision, before, "agents see the new stop time")
	assert.Zero(t, complete(f.ms()+10_000), "a repeated JobCompleted changes nothing")

	// A stop time that's already sooner stands.
	f.addRunner("fc-2", 2)
	f.place("fc-2", "s1")
	f.write(func(q *db.Queries) error {
		_, err := q.SetStopAt(f.ctx, db.SetStopAtParams{StopAt: f.ms() + 5_000, Revision: f.runner("fc-2").Revision, Name: "fc-2"})
		return err
	})
	require.Equal(t, int64(1), f.rows(func(q *db.Queries, rev int64) (int64, error) {
		return q.CompleteRunner(f.ctx, db.CompleteRunnerParams{StopAt: f.ms() + 30_000, Now: f.ms(), Revision: rev, Name: "fc-2"})
	}))
	assert.Equal(t, f.ms()+5_000, *f.runner("fc-2").StopAt)
}

func TestLateJobMessagesSettleAnEarlyExit(t *testing.T) {
	f := newFixture(t)
	f.addServer("s1")
	window := 10 * time.Minute
	exit := func(name string) {
		f.addRunner(name, 1)
		f.place(name, "s1")
		// The guest rebooted before any job message arrived.
		require.Equal(t, int64(1), f.stop(name, "exited"))
		require.Equal(t, int64(1), f.vmGone(name))
		require.Equal(t, int64(1), f.registrationRemoved(name))
		require.Equal(t, int64(1), f.terminate(name))
	}
	settle := func(name string) int64 {
		var n int64
		f.write(func(q *db.Queries) error {
			var err error
			n, err = q.SettleExit(f.ctx, db.SettleExitParams{Name: name, Since: f.ms() - window.Milliseconds()})
			return err
		})
		return n
	}
	expire := func() []db.ExpireExitsRow {
		var rows []db.ExpireExitsRow
		f.write(func(q *db.Queries) error {
			var err error
			rows, err = q.ExpireExits(f.ctx, f.ms()-window.Milliseconds())
			return err
		})
		return rows
	}

	exit("fc-late")
	before := f.runner("fc-late")
	f.advance(time.Minute)
	// Its JobStarted arrives after it was terminated: the phase can't move,
	// but the end reason settles.
	assert.Zero(t, f.busy("fc-late"))
	assert.Equal(t, int64(1), settle("fc-late"))
	after := f.runner("fc-late")
	assert.Equal(t, "completed", after.EndReason)
	assert.Equal(t, "terminated", after.Phase)
	assert.Equal(t, before.TerminatedAt, after.TerminatedAt)
	assert.Equal(t, before.Revision, after.Revision, "agents see nothing")
	assert.Zero(t, settle("fc-late"), "a second message changes nothing")

	exit("fc-early")
	f.advance(window + time.Second)
	expired := expire()
	require.Len(t, expired, 1, "only one is unsettled")
	assert.Equal(t, "fc-early", expired[0].Name)
	assert.Equal(t, "s1", *expired[0].ServerID, "for the breaker of the scale set on that server")
	assert.Equal(t, "early-exit", f.runner("fc-early").EndReason)
	assert.Equal(t, "completed", f.runner("fc-late").EndReason)
	assert.Zero(t, settle("fc-early"), "a message after the window changes nothing")
	assert.Empty(t, expire())
}

func TestPhasesOnlyMoveForward(t *testing.T) {
	f := newFixture(t)
	f.addServer("s1")
	f.addRunner("fc-1", 2)

	assert.Zero(t, f.rows(func(q *db.Queries, rev int64) (int64, error) {
		return q.MarkIdle(f.ctx, db.MarkIdleParams{Now: f.ms(), Revision: rev, Name: "fc-1"})
	}), "idle from pending")
	assert.Zero(t, f.busy("fc-1"), "busy from pending")
	assert.Zero(t, f.rows(func(q *db.Queries, rev int64) (int64, error) {
		return q.MarkStarting(f.ctx, db.MarkStartingParams{Revision: rev, Now: f.ms(), Name: "fc-1"})
	}), "starting from pending")
	assert.Zero(t, f.stop("fc-1", "completed"), "stopping from pending")
	assert.Equal(t, "pending", f.runner("fc-1").Phase)

	f.place("fc-1", "s1")
	assert.Equal(t, int64(1), f.busy("fc-1"), "JobStarted can come before the agent reports the runner listening")
	assert.Zero(t, f.rows(func(q *db.Queries, rev int64) (int64, error) {
		return q.MarkIdle(f.ctx, db.MarkIdleParams{Now: f.ms(), Revision: rev, Name: "fc-1"})
	}), "a late listening report can't take a busy runner back to idle")
	assert.Zero(t, f.rows(func(q *db.Queries, rev int64) (int64, error) {
		return q.StopUnbusyRunner(f.ctx, db.StopUnbusyRunnerParams{EndReason: "scaled-down", Now: f.ms(), Revision: rev, Name: "fc-1"})
	}), "a busy runner is never ended by a scale-down")
	assert.Zero(t, f.rows(func(q *db.Queries, rev int64) (int64, error) {
		return q.CancelPendingRunner(f.ctx, db.CancelPendingRunnerParams{EndReason: "scaled-down", Now: f.ms(), Revision: rev, Name: "fc-1"})
	}))
	assert.Equal(t, "busy", f.runner("fc-1").Phase)

	assert.Equal(t, int64(1), f.stop("fc-1", "completed"))
	assert.Zero(t, f.stop("fc-1", "completed"), "a repeated message changes nothing")
}

func TestStopUnbusyRunnerRemovesRegistration(t *testing.T) {
	f := newFixture(t)
	f.addServer("s1")
	f.addRunner("fc-1", 2)
	f.place("fc-1", "s1")

	assert.Equal(t, int64(1), f.rows(func(q *db.Queries, rev int64) (int64, error) {
		return q.StopUnbusyRunner(f.ctx, db.StopUnbusyRunnerParams{EndReason: "boot-timeout", Now: f.ms(), Revision: rev, Name: "fc-1"})
	}))
	r := f.runner("fc-1")
	assert.Equal(t, "stopping", r.Phase)
	assert.Equal(t, "removed", r.Registration, "it was removed through GitHub first")
	assert.Equal(t, "boot-timeout", r.EndReason)
}

func TestRegistrationThatFailsIsNeverForgotten(t *testing.T) {
	f := newFixture(t)
	f.addServer("s1")
	f.addRunner("fc-1", 2)
	f.register("fc-1", "s1")
	lookup := f.ms() + 60_000
	assert.Equal(t, int64(1), f.rows(func(q *db.Queries, rev int64) (int64, error) {
		return q.MarkRegistrationRequested(f.ctx, db.MarkRegistrationRequestedParams{NextLookupAt: lookup, Name: "fc-1"})
	}))
	assert.Equal(t, int64(1), f.rows(func(q *db.Queries, rev int64) (int64, error) {
		return q.StopRegisteringRunner(f.ctx, db.StopRegisteringRunnerParams{EndReason: "registration-failed", Error: "timeout", Now: f.ms(), Revision: rev, Name: "fc-1"})
	}))

	r := f.runner("fc-1")
	assert.Equal(t, "stopping", r.Phase)
	assert.Equal(t, "unknown", r.Registration, "the request may have reached GitHub")
	assert.NotNil(t, r.VMGoneAt, "a registering runner never had a microVM, so its room is free")

	due, err := f.s.Read.LookupsDue(f.ctx, lookup-1)
	require.NoError(t, err)
	assert.Empty(t, due)
	due, err = f.s.Read.LookupsDue(f.ctx, lookup)
	require.NoError(t, err)
	assert.Equal(t, []string{"fc-1"}, names(due))

	f.write(func(q *db.Queries) error {
		return q.ScheduleLookup(f.ctx, db.ScheduleLookupParams{NextLookupAt: ptr(lookup + 540_000), Name: "fc-1"})
	})
	assert.Equal(t, int64(1), f.runner("fc-1").Lookups)

	assert.Zero(t, f.terminate("fc-1"), "an unknown registration keeps its row")
	assert.Equal(t, int64(1), f.registrationRemoved("fc-1"))
	assert.Equal(t, int64(1), f.terminate("fc-1"))
	assert.Nil(t, f.runner("fc-1").NextLookupAt)
}

func TestCancelPendingRunner(t *testing.T) {
	f := newFixture(t)
	f.addRunner("fc-1", 2)
	assert.Equal(t, int64(1), f.rows(func(q *db.Queries, rev int64) (int64, error) {
		return q.CancelPendingRunner(f.ctx, db.CancelPendingRunnerParams{EndReason: "scaled-down", Now: f.ms(), Revision: rev, Name: "fc-1"})
	}))
	r := f.runner("fc-1")
	assert.Equal(t, "terminated", r.Phase)
	assert.Equal(t, "scaled-down", r.EndReason)
}

func TestServerAllocations(t *testing.T) {
	f := newFixture(t)
	f.addServer("s1")
	f.addServer("s2")
	f.addRunner("starting", 2)
	f.place("starting", "s1")
	f.addRunner("busy", 4)
	f.place("busy", "s1")
	f.busy("busy")
	f.addRunner("exited", 8)
	f.place("exited", "s1")
	f.stop("exited", "early-exit")
	f.vmGone("exited")
	f.addRunner("registering", 2)
	f.register("registering", "s2")
	f.addRunner("pending", 16)

	got, err := f.s.Read.ServerAllocations(f.ctx)
	require.NoError(t, err)
	byServer := map[string]db.ServerAllocationsRow{}
	for _, a := range got {
		byServer[*a.ServerID] = a
	}
	assert.Equal(t, map[string]db.ServerAllocationsRow{
		// The exited runner's microVM is gone: it holds nothing.
		"s1": {ServerID: ptr("s1"), MicroVMs: 2, VCPUs: 6, MemoryMiB: 6144, DiskGiB: 60, Launching: 1},
		"s2": {ServerID: ptr("s2"), MicroVMs: 1, VCPUs: 2, MemoryMiB: 2048, DiskGiB: 20, Launching: 1},
	}, byServer)

	pending, err := f.s.Read.PendingRunners(f.ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{"pending"}, names(pending))

	counts, err := f.s.Read.CountRunnersByPhase(f.ctx)
	require.NoError(t, err)
	byPhase := map[string]int64{}
	for _, c := range counts {
		byPhase[c.Phase] = c.Runners
	}
	assert.Equal(t, map[string]int64{"pending": 1, "registering": 1, "starting": 1, "busy": 1, "stopping": 1}, byPhase)

	list, err := f.s.Read.ListRunners(f.ctx, "linux")
	require.NoError(t, err)
	assert.Len(t, list, 5)
	onS1, err := f.s.Read.ListServerRunners(f.ctx, ptr("s1"))
	require.NoError(t, err)
	assert.Equal(t, []string{"starting", "busy", "exited"}, names(onS1))
}

func TestAssignments(t *testing.T) {
	f := newFixture(t)
	f.addServer("s1")
	f.addServer("s2")
	for _, n := range []string{"fc-a", "fc-b", "fc-other", "fc-reg"} {
		f.addRunner(n, 2)
	}
	revA := f.place("fc-a", "s1")
	f.place("fc-b", "s1")
	f.place("fc-other", "s2")
	f.register("fc-reg", "s1")

	all, err := f.s.Read.AllAssignments(f.ctx, ptr("s1"))
	require.NoError(t, err)
	assert.Equal(t, []string{"fc-a", "fc-b"}, names(all), "a registering runner has no JIT config yet, and other servers' runners aren't listed")

	since, err := f.s.Read.AssignmentsSince(f.ctx, db.AssignmentsSinceParams{ServerID: ptr("s1"), Since: revA})
	require.NoError(t, err)
	assert.Equal(t, []string{"fc-b"}, names(since))

	// An end reaches the watch even once the runner is terminated.
	cur, err := f.s.Read.CurrentRevision(f.ctx)
	require.NoError(t, err)
	f.stop("fc-a", "completed")
	f.vmGone("fc-a")
	f.registrationRemoved("fc-a")
	f.terminate("fc-a")
	since, err = f.s.Read.AssignmentsSince(f.ctx, db.AssignmentsSinceParams{ServerID: ptr("s1"), Since: cur})
	require.NoError(t, err)
	require.Len(t, since, 1)
	assert.Equal(t, "terminated", since[0].Phase)

	all, err = f.s.Read.AllAssignments(f.ctx, ptr("s1"))
	require.NoError(t, err)
	assert.Equal(t, []string{"fc-b"}, names(all), "a full list leaves ended runners out")
}

func TestSetStopAtOnlyMovesEarlier(t *testing.T) {
	f := newFixture(t)
	f.addServer("s1")
	f.addRunner("fc-1", 2)
	f.place("fc-1", "s1")
	stopAt := *f.runner("fc-1").StopAt

	set := func(at int64) int64 {
		return f.rows(func(q *db.Queries, rev int64) (int64, error) {
			return q.SetStopAt(f.ctx, db.SetStopAtParams{StopAt: at, Revision: rev, Name: "fc-1"})
		})
	}
	assert.Zero(t, set(stopAt+1), "a later stop time never replaces an earlier one")
	assert.Equal(t, int64(1), set(stopAt-1000))
	assert.Equal(t, stopAt-1000, *f.runner("fc-1").StopAt)
}

func TestServers(t *testing.T) {
	f := newFixture(t)
	f.addServer("s1")

	s, err := f.s.Read.GetServerByTokenHash(f.ctx, []byte("hash-s1"))
	require.NoError(t, err)
	assert.Equal(t, "name-s1", s.Name)
	_, err = f.s.Read.GetServerByTokenHash(f.ctx, []byte("nope"))
	require.ErrorIs(t, err, sql.ErrNoRows)

	connect := func(number int64, id string) int64 {
		var n int64
		f.write(func(q *db.Queries) error {
			var err error
			n, err = q.ConnectServer(f.ctx, db.ConnectServerParams{RunNumber: number, RunID: id, Now: f.ms(), ID: "s1"})
			return err
		})
		return n
	}
	assert.Equal(t, int64(1), connect(1, "a"))
	assert.Zero(t, connect(1, "b"), "the same run number from another process changes nothing")
	assert.Zero(t, connect(0, "c"), "an older run changes nothing")
	assert.Equal(t, int64(1), connect(2, "d"))
	s, err = f.s.Read.GetServer(f.ctx, "s1")
	require.NoError(t, err)
	assert.Equal(t, int64(2), s.RunNumber)
	assert.Equal(t, "d", s.RunID)

	f.write(func(q *db.Queries) error {
		if err := q.UpdateServerReport(f.ctx, db.UpdateServerReportParams{Facts: `{"cpus":16}`, Capacity: `{"vcpus":16}`, Checks: "[]", Images: "[]", ID: "s1"}); err != nil {
			return err
		}
		if err := q.TouchServer(f.ctx, db.TouchServerParams{LastSeenAt: f.ms(), ID: "s1"}); err != nil {
			return err
		}
		if _, err := q.SetServerDraining(f.ctx, db.SetServerDrainingParams{Draining: 1, Name: "name-s1"}); err != nil {
			return err
		}
		_, err := q.SetServerLabels(f.ctx, db.SetServerLabelsParams{Labels: `{"pool":"a"}`, Dedicated: `["pool"]`, Name: "name-s1"})
		return err
	})
	s, err = f.s.Read.GetServerByName(f.ctx, "name-s1")
	require.NoError(t, err)
	assert.Equal(t, int64(1), s.Draining)
	assert.Equal(t, int64(1), s.Cordoned, "draining cordons too")
	assert.Equal(t, `{"pool":"a"}`, s.Labels)
	assert.Equal(t, `{"cpus":16}`, s.Facts)
	assert.Equal(t, f.ms(), s.LastSeenAt)

	f.write(func(q *db.Queries) error {
		_, err := q.UncordonServer(f.ctx, "name-s1")
		return err
	})
	s, err = f.s.Read.GetServer(f.ctx, "s1")
	require.NoError(t, err)
	assert.Zero(t, s.Draining)
	assert.Zero(t, s.Cordoned)

	f.write(func(q *db.Queries) error {
		n, err := q.SetServerCordoned(f.ctx, db.SetServerCordonedParams{Cordoned: 1, Name: "name-s1"})
		assert.Equal(t, int64(1), n)
		return err
	})
	list, err := f.s.Read.ListServers(f.ctx)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, int64(1), list[0].Cordoned)
}

func TestDeletingAServerKeepsHistory(t *testing.T) {
	f := newFixture(t)
	f.addServer("s1")
	f.addRunner("fc-1", 2)
	f.place("fc-1", "s1")
	f.write(func(q *db.Queries) error {
		if err := q.InsertServerSample(f.ctx, db.InsertServerSampleParams{ServerID: "s1", At: f.ms(), CpuPercent: 1, MemoryUsedMiB: 1, DiskFreeGiB: 1, Load1: 1, MicroVMs: 1}); err != nil {
			return err
		}
		n, err := q.DeleteServer(f.ctx, "s1")
		assert.Equal(t, int64(1), n)
		return err
	})
	r := f.runner("fc-1")
	assert.Nil(t, r.ServerID)
	assert.Equal(t, "name-s1", r.ServerName, "the runner's history still names its server")
	samples, err := f.s.Read.ServerSamples(f.ctx, db.ServerSamplesParams{ServerID: "s1", At: 0, At_2: f.ms() + 1})
	require.NoError(t, err)
	assert.Empty(t, samples)
}

func TestJoinTokens(t *testing.T) {
	f := newFixture(t)
	f.write(func(q *db.Queries) error {
		return q.InsertJoinToken(f.ctx, db.InsertJoinTokenParams{
			ID: "jt1", SecretHash: []byte("secret"), Labels: `{"pool":"a"}`, Dedicated: "[]", UsesLeft: 2, CreatedAt: f.ms(), ExpiresAt: f.ms() + 3_600_000,
		})
	})
	tok, err := f.s.Read.GetJoinTokenByHash(f.ctx, []byte("secret"))
	require.NoError(t, err)
	assert.Equal(t, "jt1", tok.ID)

	use := func() int64 {
		var n int64
		f.write(func(q *db.Queries) error {
			var err error
			n, err = q.UseJoinToken(f.ctx, db.UseJoinTokenParams{ID: "jt1", Now: f.ms()})
			return err
		})
		return n
	}
	assert.Equal(t, int64(1), use())
	f.advance(time.Hour)
	assert.Zero(t, use(), "expired")
	f.now = start
	assert.Equal(t, int64(1), use())
	assert.Zero(t, use(), "used up")

	tokens, err := f.s.Read.ListJoinTokens(f.ctx)
	require.NoError(t, err)
	require.Len(t, tokens, 1, "a used-up token stays until it expires, so a lost answer to its last join can be retried")

	f.advance(2 * time.Hour)
	f.write(func(q *db.Queries) error {
		n, err := q.DeleteExpiredJoinTokens(f.ctx, f.ms())
		assert.Equal(t, int64(1), n)
		return err
	})
	f.write(func(q *db.Queries) error {
		if n, err := q.DeleteJoinToken(f.ctx, "jt1"); err != nil || n != 0 {
			return fmt.Errorf("deleted %d: %w", n, err)
		}
		return q.DeleteJoinTokens(f.ctx)
	})
}

func TestScaleSets(t *testing.T) {
	f := newFixture(t)
	upsert := func(config string) {
		f.write(func(q *db.Queries) error {
			return q.UpsertScaleSet(f.ctx, db.UpsertScaleSetParams{Name: "linux", Config: config, Now: f.ms()})
		})
	}
	get := func() db.ScaleSet {
		ss, err := f.s.Read.GetScaleSet(f.ctx, "linux")
		require.NoError(t, err)
		return ss
	}
	remove := func() {
		f.write(func(q *db.Queries) error {
			_, err := q.MarkScaleSetRemoved(f.ctx, db.MarkScaleSetRemovedParams{Now: f.ms(), Name: "linux"})
			return err
		})
	}
	del := func() int64 {
		var n int64
		f.write(func(q *db.Queries) error {
			var err error
			n, err = q.DeleteScaleSet(f.ctx, "linux")
			return err
		})
		return n
	}

	upsert(`{"maxRunners":2}`)
	f.write(func(q *db.Queries) error {
		if err := q.SetScaleSetGitHubID(f.ctx, db.SetScaleSetGitHubIDParams{GitHubID: 42, Name: "linux"}); err != nil {
			return err
		}
		if err := q.SetScaleSetRejectedDigest(f.ctx, db.SetScaleSetRejectedDigestParams{RejectedDigest: `{"digest":"sha256:bad"}`, Name: "linux"}); err != nil {
			return err
		}
		return q.SetScaleSetImage(f.ctx, db.SetScaleSetImageParams{ImageDigest: "sha256:2", RecentDigests: `["sha256:2","sha256:1"]`, Name: "linux"})
	})
	ss := get()
	assert.Equal(t, int64(42), ss.GitHubID)
	assert.Equal(t, "sha256:2", ss.ImageDigest)
	assert.Equal(t, "{}", ss.RejectedDigest, "a digest that rolls out clears the last rejection")
	assert.Zero(t, del(), "a configured scale set's row stays")

	remove()
	upsert(`{"maxRunners":3}`)
	ss = get()
	assert.Nil(t, ss.RemovedAt, "added back before it drained")
	assert.Equal(t, int64(42), ss.GitHubID, "it keeps its identity on GitHub")
	assert.Equal(t, `{"maxRunners":3}`, ss.Config)

	f.write(func(q *db.Queries) error {
		if _, err := q.SetScaleSetPaused(f.ctx, db.SetScaleSetPausedParams{Paused: 1, Name: "linux"}); err != nil {
			return err
		}
		return q.SetScaleSetStatus(f.ctx, db.SetScaleSetStatusParams{Status: `{"listener":"up"}`, Name: "linux"})
	})
	ss = get()
	assert.Equal(t, int64(1), ss.Paused)
	assert.Equal(t, `{"listener":"up"}`, ss.Status)

	remove()
	assert.Equal(t, int64(1), del())
	list, err := f.s.Read.ListScaleSets(f.ctx)
	require.NoError(t, err)
	assert.Empty(t, list)
}

func TestJobMessagesMergeInAnyOrder(t *testing.T) {
	f := newFixture(t)
	upsert := func(p db.UpsertJobParams) {
		p.ScaleSet, p.RunnerRequestID, p.Now = "linux", 9, f.ms()
		f.write(func(q *db.Queries) error { return q.UpsertJob(f.ctx, p) })
		f.advance(time.Second)
	}
	first := f.ms()
	// JobCompleted arrives first, then JobAvailable, then JobStarted.
	upsert(db.UpsertJobParams{Result: "succeeded", RunnerName: "fc-1", FinishedAt: ptr(f.ms() + 3000)})
	upsert(db.UpsertJobParams{JobID: "j", Repository: "acme/app", WorkflowRef: "acme/app/.github/workflows/ci.yml@refs/heads/main", JobDisplayName: "build", EventName: "push", RunURL: "https://github.com/acme/app/actions/runs/1", QueuedAt: ptr(f.ms())})
	upsert(db.UpsertJobParams{RunnerName: "fc-1", RunnerAssignedAt: ptr(f.ms() + 1000)})

	j, err := f.s.Read.GetJob(f.ctx, db.GetJobParams{ScaleSet: "linux", RunnerRequestID: 9})
	require.NoError(t, err)
	assert.Equal(t, "succeeded", j.Result)
	assert.Equal(t, "acme/app", j.Repository)
	assert.Equal(t, "https://github.com/acme/app/actions/runs/1", j.RunURL)
	assert.Equal(t, "fc-1", j.RunnerName)
	assert.Equal(t, first+1000, *j.QueuedAt)
	assert.Equal(t, first+3000, *j.RunnerAssignedAt)
	assert.Equal(t, first+3000, *j.FinishedAt)
	assert.Equal(t, first, j.SeenAt, "when the first message arrived")

	byRunner, err := f.s.Read.GetJobByRunner(f.ctx, "fc-1")
	require.NoError(t, err)
	assert.Equal(t, int64(9), byRunner.RunnerRequestID)

	for scaleSet, want := range map[string]int{"": 1, "linux": 1, "other": 0} {
		jobs, err := f.s.Read.ListJobs(f.ctx, db.ListJobsParams{ScaleSet: scaleSet, AfterSeenAt: math.MaxInt64, PageSize: 10})
		require.NoError(t, err)
		assert.Len(t, jobs, want, scaleSet)
	}
}

func TestJobPagesDontSkipTies(t *testing.T) {
	f := newFixture(t)
	f.write(func(q *db.Queries) error {
		for _, id := range []int64{1, 2, 3} {
			if err := q.UpsertJob(f.ctx, db.UpsertJobParams{ScaleSet: "linux", RunnerRequestID: id, Now: f.ms()}); err != nil {
				return err
			}
		}
		return nil
	})
	var got []int64
	after := db.ListJobsParams{AfterSeenAt: math.MaxInt64, PageSize: 2}
	for range 3 {
		page, err := f.s.Read.ListJobs(f.ctx, after)
		require.NoError(t, err)
		for _, j := range page {
			got = append(got, j.RunnerRequestID)
		}
		if len(page) == 0 {
			break
		}
		last := page[len(page)-1]
		after.AfterSeenAt, after.AfterScaleSet, after.AfterRequestID = last.SeenAt, last.ScaleSet, last.RunnerRequestID
	}
	assert.Equal(t, []int64{3, 2, 1}, got, "three jobs in the same millisecond, two to a page")
}

func TestAJobWithOnlyItsCompletionIsDeletedInTime(t *testing.T) {
	f := newFixture(t)
	f.write(func(q *db.Queries) error {
		return q.UpsertJob(f.ctx, db.UpsertJobParams{ScaleSet: "linux", RunnerRequestID: 1, Result: "succeeded", Now: f.ms()})
	})
	f.advance(time.Hour)
	f.write(func(q *db.Queries) error {
		n, err := q.DeleteJobs(f.ctx, db.DeleteJobsParams{Before: f.ms(), Batch: 10})
		assert.Equal(t, int64(1), n, "no queued_at, and still deleted")
		return err
	})
}

func TestEvents(t *testing.T) {
	f := newFixture(t)
	f.write(func(q *db.Queries) error {
		for i, object := range []string{"server/s1", "scaleset/linux", "server/s1"} {
			if err := q.InsertEvent(f.ctx, db.InsertEventParams{ID: fmt.Sprintf("01J%d", i), At: f.ms() + int64(i), Severity: "info", Kind: "k", Object: object}); err != nil {
				return err
			}
		}
		return nil
	})
	all, err := f.s.Read.ListEvents(f.ctx, db.ListEventsParams{Before: "~", PageSize: 10})
	require.NoError(t, err)
	require.Len(t, all, 3)
	assert.Equal(t, "01J2", all[0].ID, "newest first")

	page, err := f.s.Read.ListEvents(f.ctx, db.ListEventsParams{Before: "01J2", Object: "server/s1", PageSize: 10})
	require.NoError(t, err)
	require.Len(t, page, 1)
	assert.Equal(t, "01J0", page[0].ID)

	err = f.s.Tx(f.ctx, func(q *db.Queries) error {
		return q.InsertEvent(f.ctx, db.InsertEventParams{ID: "x", At: 0, Severity: "fatal", Kind: "k"})
	})
	require.Error(t, err, "severity is checked")
}

func TestRetentionDeletesInBatches(t *testing.T) {
	f := newFixture(t)
	f.addServer("s1")
	for i := range 5 {
		name := fmt.Sprintf("fc-%d", i)
		f.addRunner(name, 1)
		f.rows(func(q *db.Queries, rev int64) (int64, error) {
			return q.CancelPendingRunner(f.ctx, db.CancelPendingRunnerParams{EndReason: "scaled-down", Now: f.ms(), Revision: rev, Name: name})
		})
		f.write(func(q *db.Queries) error {
			if err := q.SetConsoleTail(f.ctx, db.SetConsoleTailParams{ConsoleTail: "boot log", Name: name}); err != nil {
				return err
			}
			if err := q.UpsertJob(f.ctx, db.UpsertJobParams{ScaleSet: "linux", RunnerRequestID: int64(i), QueuedAt: ptr(f.ms()), Now: f.ms()}); err != nil {
				return err
			}
			if err := q.InsertEvent(f.ctx, db.InsertEventParams{ID: fmt.Sprintf("e%d", i), At: f.ms(), Severity: "info", Kind: "k"}); err != nil {
				return err
			}
			if err := q.InsertServerSample(f.ctx, db.InsertServerSampleParams{ServerID: "s1", At: f.ms()}); err != nil {
				return err
			}
			return q.InsertScaleSetSample(f.ctx, db.InsertScaleSetSampleParams{ScaleSet: "linux", At: f.ms()})
		})
		f.advance(time.Minute)
	}
	f.addRunner("fc-live", 1)
	cutoff := start.Add(3 * time.Minute).UnixMilli()

	f.write(func(q *db.Queries) error {
		n, err := q.ClearConsoleTails(f.ctx, cutoff)
		assert.Equal(t, int64(3), n)
		return err
	})
	assert.Empty(t, f.runner("fc-0").ConsoleTail)
	assert.Equal(t, "boot log", f.runner("fc-3").ConsoleTail)

	batches := map[string]func(q *db.Queries) (int64, error){
		"runners": func(q *db.Queries) (int64, error) {
			return q.DeleteTerminatedRunners(f.ctx, db.DeleteTerminatedRunnersParams{Before: cutoff, Batch: 2})
		},
		"jobs": func(q *db.Queries) (int64, error) {
			return q.DeleteJobs(f.ctx, db.DeleteJobsParams{Before: cutoff, Batch: 2})
		},
		"events": func(q *db.Queries) (int64, error) {
			return q.DeleteEvents(f.ctx, db.DeleteEventsParams{Before: cutoff, Batch: 2})
		},
		"server samples": func(q *db.Queries) (int64, error) {
			return q.DeleteServerSamples(f.ctx, db.DeleteServerSamplesParams{Before: cutoff, Batch: 2})
		},
		"scale set samples": func(q *db.Queries) (int64, error) {
			return q.DeleteScaleSetSamples(f.ctx, db.DeleteScaleSetSamplesParams{Before: cutoff, Batch: 2})
		},
	}
	for name, del := range batches {
		var got []int64
		for {
			var n int64
			f.write(func(q *db.Queries) error {
				var err error
				n, err = del(q)
				return err
			})
			if n == 0 {
				break
			}
			got = append(got, n)
		}
		assert.Equal(t, []int64{2, 1}, got, name)
	}
	_, err := f.s.Read.GetRunner(f.ctx, "fc-3")
	require.NoError(t, err, "younger than the cutoff")
	_, err = f.s.Read.GetRunner(f.ctx, "fc-live")
	require.NoError(t, err, "a runner that isn't terminated is never deleted")
	_, err = f.s.Read.GetRunner(f.ctx, "fc-0")
	require.ErrorIs(t, err, sql.ErrNoRows)
	samples, err := f.s.Read.ScaleSetSamples(f.ctx, db.ScaleSetSamplesParams{ScaleSet: "linux", At: 0, At_2: f.ms()})
	require.NoError(t, err)
	assert.Len(t, samples, 2)
}

func TestSessions(t *testing.T) {
	f := newFixture(t)
	f.write(func(q *db.Queries) error {
		return q.InsertSession(f.ctx, db.InsertSessionParams{IDHash: []byte("s"), PasswordHashID: "pw1", CreatedAt: f.ms(), ExpiresAt: f.ms() + 1000, LastUsedAt: f.ms()})
	})
	get := func(pw string) error {
		_, err := f.s.Read.GetSession(f.ctx, db.GetSessionParams{IDHash: []byte("s"), Now: f.ms(), PasswordHashID: pw})
		return err
	}
	require.NoError(t, get("pw1"))
	require.ErrorIs(t, get("pw2"), sql.ErrNoRows, "a new password ends the session")
	f.write(func(q *db.Queries) error {
		return q.TouchSession(f.ctx, db.TouchSessionParams{LastUsedAt: f.ms() + 1, IDHash: []byte("s")})
	})
	f.advance(time.Second)
	require.ErrorIs(t, get("pw1"), sql.ErrNoRows, "expired")
	f.write(func(q *db.Queries) error {
		n, err := q.DeleteExpiredSessions(f.ctx, f.ms())
		assert.Equal(t, int64(1), n)
		if err != nil {
			return err
		}
		if err := q.DeleteSession(f.ctx, []byte("s")); err != nil {
			return err
		}
		return q.DeleteSessions(f.ctx)
	})
}

func TestRunnerDiagnosticsComeOnlyFromItsServer(t *testing.T) {
	f := newFixture(t)
	f.addServer("s1")
	f.addServer("s2")
	f.addRunner("fc-1", 1)
	f.place("fc-1", "s1")
	set := func(server, errText, tail string) int64 {
		var n int64
		f.write(func(q *db.Queries) error {
			var err error
			n, err = q.SetRunnerDiagnostics(f.ctx, db.SetRunnerDiagnosticsParams{Error: errText, ConsoleTail: tail, Name: "fc-1", ServerID: &server})
			return err
		})
		return n
	}
	assert.Equal(t, int64(0), set("s2", "forged", "forged"), "another server's agent")
	assert.Equal(t, int64(1), set("s1", "boot failed", "panic"))
	// An empty value keeps what's there.
	assert.Equal(t, int64(1), set("s1", "", "later tail"))
	r := f.runner("fc-1")
	assert.Equal(t, "boot failed", r.Error)
	assert.Equal(t, "later tail", r.ConsoleTail)
}

func TestStopOverrunRunnerKeepsTheEndReason(t *testing.T) {
	f := newFixture(t)
	f.addServer("s1")
	f.addRunner("fc-1", 1)
	f.place("fc-1", "s1")
	stop := func() int64 {
		return f.rows(func(q *db.Queries, rev int64) (int64, error) {
			return q.StopOverrunRunner(f.ctx, db.StopOverrunRunnerParams{Revision: rev, Name: "fc-1"})
		})
	}
	assert.Equal(t, int64(0), stop(), "only a stopping runner")
	f.rows(func(q *db.Queries, rev int64) (int64, error) {
		return q.CompleteRunner(f.ctx, db.CompleteRunnerParams{StopAt: f.ms(), Now: f.ms(), Revision: rev, Name: "fc-1"})
	})
	assert.Equal(t, int64(1), stop())
	r := f.runner("fc-1")
	assert.Equal(t, "stopped", r.Desired)
	assert.Equal(t, "completed", r.EndReason)
	assert.Equal(t, int64(0), stop(), "once")
}

func TestRecordRegistrationOnlyFillsAnUnknownOne(t *testing.T) {
	f := newFixture(t)
	f.addServer("s1")
	f.addRunner("fc-1", 1)
	f.register("fc-1", "s1")
	record := func() int64 {
		var n int64
		f.write(func(q *db.Queries) error {
			var err error
			n, err = q.RecordRegistration(f.ctx, db.RecordRegistrationParams{GitHubRunnerID: 77, Name: "fc-1"})
			return err
		})
		return n
	}
	assert.Equal(t, int64(0), record(), "no registration requested yet")
	f.write(func(q *db.Queries) error {
		_, err := q.MarkRegistrationRequested(f.ctx, db.MarkRegistrationRequestedParams{NextLookupAt: f.ms(), Name: "fc-1"})
		return err
	})
	assert.Equal(t, int64(1), record())
	r := f.runner("fc-1")
	assert.Equal(t, "registered", r.Registration)
	assert.Equal(t, int64(77), r.GitHubRunnerID)
	assert.Nil(t, r.NextLookupAt)
}
