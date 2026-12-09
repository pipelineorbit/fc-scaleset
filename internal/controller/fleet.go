package controller

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
	"github.com/pipelineorbit/fc-scaleset/internal/store"
	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
)

// Why runners end (docs/design/02-controller.md#runner-lifecycle). exited
// is settled later: a job message within 10 minutes makes it completed,
// otherwise it becomes early-exit.
const (
	endCompleted      = "completed"
	endExited         = "exited"
	endEarlyExit      = "early-exit"
	endBootFailed     = "boot-failed"
	endRefused        = "refused"
	endInterrupted    = "interrupted"
	endAgentRestarted = "agent-restarted"
)

// stopInRounding is how early an agent can stop a runner, against its
// stop time here: stopIn is sent in whole seconds, rounded down.
const stopInRounding = time.Second

// fleet compares what agents report with the runners placed on their
// servers, and moves the runners on (docs/design/02-controller.md#servers).
type fleet struct {
	store  *store.Store
	jit    *jitCache
	notify *notifier
	logger *slog.Logger
	now    func() time.Time
	// instance is the agent server's: a runner missing from a report only
	// counts as gone if the agent applied a full list from this instance.
	instance string

	// breakers, if set, count runners' failures and successes.
	breakers     *breakers
	metricEvents *webMetricEvents

	// beforeApply, if set, runs before a report's changes are written, and
	// afterCommit once they're committed, before the breakers hear: for
	// tests.
	beforeApply func()
	afterCommit func()
	// failDiagnostics, if set, makes storing diagnostics fail, and
	// diagnosticTxs counts the transactions that store them: for tests.
	failDiagnostics func() bool
	diagnosticTxs   atomic.Int64

	// wake, if set, is told about a change that may free room or need a
	// scale set's worker: a runner that stopped or whose microVM is gone.
	// It's called once the report is published, so a pass it starts sees
	// the report's figures and hold.
	wake func(scaleSet string)

	mu sync.Mutex
	// unstored are diagnostics that couldn't be stored, by server and
	// runner, tried again with the server's next reports: the agent sends
	// each only once.
	unstored map[string]map[string]diagnostics
}

// maxUnstoredBytes bounds the diagnostics kept for retry per server: a
// few reports' worth.
const maxUnstoredBytes = 4 * agentapi.MaxDiagnosticsBytes

// unstoredCost is what keeping a diagnostic for retry costs: its text, its
// runner's name, and the map entry, so many small ones are bounded too.
func unstoredCost(d diagnostics) int {
	const entry = 64
	return entry + len(d.name) + len(d.err) + len(d.tail)
}

func newFleet(srv *agentServer) *fleet {
	f := &fleet{
		store: srv.store, jit: srv.jit, notify: srv.notify, logger: srv.logger,
		// The agent server's clock, as tests set it.
		now:      func() time.Time { return srv.now() },
		instance: srv.instance, unstored: map[string]map[string]diagnostics{},
	}
	srv.fleet = f
	return f
}

// change is what a report does to one runner.
type change struct {
	runner db.Runner
	// idle: the runner is listening. Otherwise its microVM is gone: state
	// is how it ended, or empty if the agent no longer reports it.
	idle             bool
	state, exit, err string
	reportedOver     bool
	listening        bool // an exit report can be the first evidence it listened
}

// diagnostics are an ended microVM's error and console tail, cleaned.
type diagnostics struct {
	name, err, tail string
}

// assigned reports whether the agent can know a runner: it's from starting
// on, so it has been in an assignments answer.
func assigned(phase string) bool {
	switch phase {
	case agentapi.PhaseStarting, agentapi.PhaseIdle, agentapi.PhaseBusy, agentapi.PhaseStopping:
		return true
	}
	return false
}

// applied is what applying a report did.
type applied struct {
	resp agentapi.StatusResponse
	// refused says the server refused a runner: it's held until its next
	// report.
	refused bool
	// woken are the scale sets whose runners stopped or freed room, to wake
	// once the report is published.
	woken []string
	// strays is how many running microVMs the server has that the
	// controller gave up on: not its runners, or ones taken as gone when
	// it was lost. Its agent stops them; until it has, they take room
	// placement doesn't see.
	strays int
}

// report applies one accepted report from a server. Reports from a server
// are applied one at a time (the agent server's apply lock).
func (f *fleet) report(ctx context.Context, server db.Server, st agentapi.Status) (applied, error) {
	runners, err := f.store.Read.ListServerRunners(ctx, &server.ID)
	if err != nil {
		return applied{}, err
	}
	placed := make(map[string]db.Runner, len(runners))
	for _, rn := range runners {
		if assigned(rn.Phase) {
			placed[rn.Name] = rn
		}
	}

	resp := agentapi.StatusResponse{Done: []string{}}
	refused, strays := false, 0
	var changes []change
	var diags []diagnostics
	// over are the ended microVMs: done once nothing is left to wait for,
	// true if that's already so.
	over := map[string]bool{}
	reported := make(map[string]bool, len(st.MicroVMs))
	for _, m := range st.MicroVMs {
		reported[m.Name] = true
		rn, ok := placed[m.Name]
		ended := agentapi.Over(m.State)
		// Listening shows the server and the image work, whatever phase
		// job messages moved the runner to meanwhile: before its exit, if
		// it's over, counts.
		if ok && m.Listening && rn.VMGoneAt == nil && f.breakers != nil {
			f.breakers.listening(rn)
		}
		if ended {
			over[m.Name] = !ok
			// An agent sends diagnostics once, maybe in a later report than
			// the end, so they're kept whatever the runner's phase.
			d := diagnostics{
				name: m.Name,
				err:  agentapi.Sanitize(m.Error, agentapi.MaxErrorBytes),
				tail: agentapi.Sanitize(m.ConsoleTail, agentapi.MaxConsoleTailBytes),
			}
			// Nothing left once cleaned is nothing to store.
			if d.err != "" || d.tail != "" {
				diags = append(diags, d)
			}
		}
		switch {
		case !ok && ended:
			// Unknown, terminated, or placed elsewhere: nothing to do.
		case !ok:
			// Running here, but not expected here: the agent's next full
			// list leaves it out, so it stops it.
			resp.Resync = true
			strays++
		case rn.VMGoneAt != nil && !ended:
			// Taken as gone when its server was lost: its agent stops it.
			strays++
		case !ended:
			if rn.Phase == agentapi.PhaseStarting && m.State == agentapi.VMRunning && f.breakers != nil {
				f.breakers.vmRunning(rn.Name)
			}
			if rn.Phase == agentapi.PhaseStarting && m.State == agentapi.VMRunning && m.Listening {
				changes = append(changes, change{runner: rn, idle: true})
			}
		case rn.VMGoneAt == nil:
			c := change{runner: rn, reportedOver: true, listening: m.Listening, state: m.State, exit: m.Exit, err: agentapi.Sanitize(m.Error, agentapi.MaxErrorBytes)}
			refused = refused || (m.State == agentapi.VMRefused && rn.Phase == agentapi.PhaseStarting)
			changes = append(changes, c)
		}
	}

	// A runner the agent has seen but doesn't report is gone, as if it
	// exited. Seen: the report follows a full list from this instance, and
	// the agent had read the revision the runner was assigned at.
	seenUpTo := int64(-1)
	if st.ObservedController == f.instance {
		seenUpTo = st.ObservedRevision
	}
	for _, rn := range placed {
		if reported[rn.Name] || rn.VMGoneAt != nil || rn.AssignedRevision > seenUpTo {
			continue
		}
		changes = append(changes, change{runner: rn})
	}

	if len(changes) > 0 {
		terminated, err := f.apply(ctx, changes)
		if err != nil {
			return applied{}, err
		}
		for _, c := range changes {
			if c.reportedOver && terminated[c.runner.Name] {
				over[c.runner.Name] = true
			}
		}
	}
	// Done: ended, nothing left of its runner, and its diagnostics, if
	// any, stored, since the agent drops them once it hears done.
	for name, ok := range f.storeDiagnostics(ctx, server.ID, diags) {
		over[name] = over[name] && ok
	}
	for _, m := range st.MicroVMs {
		if over[m.Name] {
			resp.Done = append(resp.Done, m.Name)
		}
	}
	out := applied{resp: resp, refused: refused, strays: strays}
	if len(changes) == 0 {
		return out, nil
	}
	f.notify.changed(server.ID)
	for _, c := range changes {
		if !c.idle && !slices.Contains(out.woken, c.runner.ScaleSet) {
			out.woken = append(out.woken, c.runner.ScaleSet)
		}
	}
	return out, nil
}

// endReason is why a runner ends when its microVM is reported over.
func (f *fleet) endReason(rn db.Runner, state, exit string) string {
	switch {
	case rn.Phase == agentapi.PhaseStopping:
		return ""
	case state == agentapi.VMExited && exit == agentapi.ExitStopped && rn.StopAt != nil && f.now().Add(stopInRounding).UnixMilli() >= *rn.StopAt:
		// Its agent stopped it at its stop time, which stopIn, in whole
		// seconds rounded down, can bring up to a second early.
		return endLifetime
	case rn.Phase == agentapi.PhaseBusy:
		return endCompleted
	case rn.Phase == agentapi.PhaseStarting && state == agentapi.VMFailed:
		return endBootFailed
	case rn.Phase == agentapi.PhaseStarting && state == agentapi.VMRefused:
		return endRefused
	default:
		// The microVM started, and ended before a job: settled later.
		return endExited
	}
}

// missingReason is why a runner ends when the agent has seen it but no
// longer reports it.
func (f *fleet) missingReason(rn db.Runner) string {
	switch rn.Phase {
	case agentapi.PhaseStopping:
		return ""
	case agentapi.PhaseBusy:
		return endCompleted
	case agentapi.PhaseIdle:
		return endExited
	}
	// Starting: if the controller restarted before the agent got the JIT
	// config, nobody is to blame.
	if jit, _ := f.jit.get(rn.Name); jit == "" {
		return endInterrupted
	}
	return endBootFailed
}

// apply makes the changes in one transaction, and returns the runners it
// terminated. Each runner is read again inside it: a job message may have
// moved it on since the report was read, and its end reason follows the
// phase it's in now.
func (f *fleet) apply(ctx context.Context, changes []change) (map[string]bool, error) {
	if f.beforeApply != nil {
		f.beforeApply()
	}
	type end struct {
		runner db.Runner
		reason string
	}
	var terminated map[string]bool
	var ended []end
	var booted []db.Runner
	var observedAt int64
	err := f.store.Tx(ctx, func(q *db.Queries) error {
		terminated = map[string]bool{}
		ended = ended[:0]
		booted = booted[:0]
		rev, err := q.NextRevision(ctx)
		if err != nil {
			return err
		}
		now := f.now().UnixMilli()
		observedAt = now
		for _, c := range changes {
			name := c.runner.Name
			if c.idle {
				n, err := q.MarkIdle(ctx, db.MarkIdleParams{Now: now, Revision: rev, Name: name})
				if err != nil {
					return err
				}
				if n > 0 && f.metricEvents != nil {
					booted = append(booted, c.runner)
				}
				continue
			}
			cur, err := q.GetRunner(ctx, name)
			if err != nil {
				return err
			}
			if cur.ServerID == nil || *cur.ServerID != *c.runner.ServerID || !assigned(cur.Phase) {
				continue
			}
			reason := f.missingReason(cur)
			if c.reportedOver {
				reason = f.endReason(cur, c.state, c.exit)
			}
			if reason != "" {
				n, err := q.StopRunner(ctx, db.StopRunnerParams{EndReason: reason, Error: c.err, Now: now, Revision: rev, Name: name})
				if err != nil {
					return err
				}
				if n > 0 {
					ended = append(ended, end{cur, reason})
					if f.metricEvents != nil && c.listening && cur.Phase == agentapi.PhaseStarting {
						booted = append(booted, cur)
					}
				}
			}
			if _, err := q.MarkVMGone(ctx, db.MarkVMGoneParams{Now: now, Name: name}); err != nil {
				return err
			}
			// Only once no registration of it can run a job: otherwise
			// its worker removes the registration first.
			n, err := q.TerminateRunner(ctx, db.TerminateRunnerParams{Now: now, Revision: rev, Name: name})
			if err != nil {
				return err
			}
			terminated[name] = n > 0
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if f.afterCommit != nil {
		f.afterCommit()
	}
	for _, rn := range booted {
		f.metricEvents.runnerListening(rn, observedAt)
	}
	for _, e := range ended {
		f.metricEvents.runnerEnded(e.runner.ScaleSet, e.reason)
		f.logger.Info("a runner ended", "runner", e.runner.Name, "reason", e.reason)
		if f.breakers != nil {
			f.breakers.ended(e.runner, e.reason)
		}
	}

	if f.breakers != nil {
		for name, done := range terminated {
			if done {
				f.breakers.forget(name)
			}
		}
	}
	// JIT configs go as soon as their runner leaves starting.
	for _, c := range changes {
		if c.runner.Phase == agentapi.PhaseStarting {
			f.jit.drop(c.runner.Name)
		}
	}
	return terminated, nil
}

// storeDiagnostics keeps errors and console tails apart from the report's
// other changes, so one that can't be stored never fails a report. Only
// runners placed on this server take them. Ones that fail are kept and
// tried again with the server's next report. It says which runners have
// nothing left to store.
func (f *fleet) storeDiagnostics(ctx context.Context, serverID string, diags []diagnostics) map[string]bool {
	f.mu.Lock()
	todo := f.unstored[serverID]
	delete(f.unstored, serverID)
	f.mu.Unlock()
	if todo == nil {
		todo = map[string]diagnostics{}
	}
	for _, d := range diags {
		old := todo[d.name]
		d.err, d.tail = cmp.Or(d.err, old.err), cmp.Or(d.tail, old.tail)
		todo[d.name] = d
	}

	if len(todo) == 0 {
		return map[string]bool{}
	}
	// One transaction for all of them: the store has one writer, which
	// reports and placements wait for.
	names := slices.Sorted(maps.Keys(todo))
	err := f.store.Tx(ctx, func(q *db.Queries) error {
		f.diagnosticTxs.Add(1)
		if f.failDiagnostics != nil && f.failDiagnostics() {
			return errors.New("the disk is full")
		}
		for _, name := range names {
			d := todo[name]
			if _, err := q.SetRunnerDiagnostics(ctx, db.SetRunnerDiagnosticsParams{Error: d.err, ConsoleTail: d.tail, Name: d.name, ServerID: &serverID}); err != nil {
				return err
			}
		}
		return nil
	})
	stored := map[string]bool{}
	failed := map[string]diagnostics{}
	size := 0
	for _, name := range names {
		stored[name] = err == nil
		if err == nil {
			continue
		}
		d := todo[name]
		if size += unstoredCost(d); size > maxUnstoredBytes {
			f.logger.Warn("dropped a microVM's diagnostics that couldn't be stored", "runner", name, "error", err)
			continue
		}
		failed[name] = d
	}
	if err != nil {
		f.logger.Warn("failed to store microVMs' diagnostics; will try again", "microVMs", len(failed), "error", err)
	}
	if len(failed) > 0 {
		f.mu.Lock()
		f.unstored[serverID] = failed
		f.mu.Unlock()
	}
	return stored
}
