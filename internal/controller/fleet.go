package controller

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"sync"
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
	endBootFailed     = "boot-failed"
	endRefused        = "refused"
	endInterrupted    = "interrupted"
	endAgentRestarted = "agent-restarted"
)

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

	// beforeApply, if set, runs before a report's changes are written: for
	// tests.
	beforeApply func()
	// failDiagnostics, if set, makes storing diagnostics fail: for tests.
	failDiagnostics func() bool

	// wake, if set, is told about a change that may free room or need a
	// scale set's worker: a runner that stopped or whose microVM is gone.
	wake func(scaleSet string)

	mu sync.Mutex
	// held are the servers that refused a runner, until their next report,
	// which carries fresh figures.
	held map[string]bool
	// unstored are diagnostics that couldn't be stored, by server and
	// runner, tried again with the server's next reports: the agent sends
	// each only once.
	unstored map[string]map[string]diagnostics
}

// maxUnstoredBytes bounds the diagnostics kept for retry per server: a
// few reports' worth.
const maxUnstoredBytes = 4 * agentapi.MaxDiagnosticsBytes

func newFleet(srv *agentServer) *fleet {
	f := &fleet{
		store: srv.store, jit: srv.jit, notify: srv.notify, logger: srv.logger,
		// The agent server's clock, as tests set it.
		now:      func() time.Time { return srv.now() },
		instance: srv.instance, held: map[string]bool{}, unstored: map[string]map[string]diagnostics{},
	}
	srv.fleet = f
	return f
}

// isHeld reports whether a server refused a runner since its last report.
func (f *fleet) isHeld(serverID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.held[serverID]
}

// change is what a report does to one runner.
type change struct {
	runner db.Runner
	// idle: the runner is listening. Otherwise its microVM is gone: state
	// is how it ended, or empty if the agent no longer reports it.
	idle         bool
	state, err   string
	reportedOver bool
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

// report applies one accepted report from a server. Reports from a server
// are applied one at a time (the agent server's apply lock).
func (f *fleet) report(ctx context.Context, server db.Server, st agentapi.Status) (agentapi.StatusResponse, error) {
	f.mu.Lock()
	delete(f.held, server.ID)
	f.mu.Unlock()

	runners, err := f.store.Read.ListServerRunners(ctx, &server.ID)
	if err != nil {
		return agentapi.StatusResponse{}, err
	}
	placed := make(map[string]db.Runner, len(runners))
	for _, rn := range runners {
		if assigned(rn.Phase) {
			placed[rn.Name] = rn
		}
	}

	resp := agentapi.StatusResponse{Done: []string{}}
	var changes []change
	var diags []diagnostics
	// over are the ended microVMs: done once nothing is left to wait for,
	// true if that's already so.
	over := map[string]bool{}
	reported := make(map[string]bool, len(st.MicroVMs))
	refused := false
	for _, m := range st.MicroVMs {
		reported[m.Name] = true
		rn, ok := placed[m.Name]
		ended := agentapi.Over(m.State)
		if ended {
			over[m.Name] = !ok
			// An agent sends diagnostics once, maybe in a later report than
			// the end, so they're kept whatever the runner's phase.
			if m.Error != "" || m.ConsoleTail != "" {
				diags = append(diags, diagnostics{
					name: m.Name,
					err:  agentapi.Sanitize(m.Error, agentapi.MaxErrorBytes),
					tail: agentapi.Sanitize(m.ConsoleTail, agentapi.MaxConsoleTailBytes),
				})
			}
		}
		switch {
		case !ok && ended:
			// Unknown, terminated, or placed elsewhere: nothing to do.
		case !ok:
			// Running here, but not expected here: the agent's next full
			// list leaves it out, so it stops it.
			resp.Resync = true
		case !ended:
			if rn.Phase == agentapi.PhaseStarting && m.State == agentapi.VMRunning && m.Listening {
				changes = append(changes, change{runner: rn, idle: true})
			}
		case rn.VMGoneAt == nil:
			c := change{runner: rn, reportedOver: true, state: m.State, err: agentapi.Sanitize(m.Error, agentapi.MaxErrorBytes)}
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

	if refused {
		f.mu.Lock()
		f.held[server.ID] = true
		f.mu.Unlock()
	}
	if len(changes) > 0 {
		terminated, err := f.apply(ctx, changes)
		if err != nil {
			return agentapi.StatusResponse{}, err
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
	if len(changes) == 0 {
		return resp, nil
	}
	f.notify.changed(server.ID)
	if f.wake != nil {
		woken := map[string]bool{}
		for _, c := range changes {
			if !c.idle && !woken[c.runner.ScaleSet] {
				woken[c.runner.ScaleSet] = true
				f.wake(c.runner.ScaleSet)
			}
		}
	}
	return resp, nil
}

// endReason is why a runner ends when its microVM is reported over.
func (f *fleet) endReason(rn db.Runner, state string) string {
	switch {
	case rn.Phase == agentapi.PhaseStopping:
		return ""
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
	var terminated map[string]bool
	err := f.store.Tx(ctx, func(q *db.Queries) error {
		terminated = map[string]bool{}
		rev, err := q.NextRevision(ctx)
		if err != nil {
			return err
		}
		now := f.now().UnixMilli()
		for _, c := range changes {
			name := c.runner.Name
			if c.idle {
				if _, err := q.MarkIdle(ctx, db.MarkIdleParams{Now: now, Revision: rev, Name: name}); err != nil {
					return err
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
				reason = f.endReason(cur, c.state)
			}
			if reason != "" {
				if _, err := q.StopRunner(ctx, db.StopRunnerParams{EndReason: reason, Error: c.err, Now: now, Revision: rev, Name: name}); err != nil {
					return err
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

	stored := map[string]bool{}
	failed := map[string]diagnostics{}
	size := 0
	for _, name := range slices.Sorted(maps.Keys(todo)) {
		d := todo[name]
		err := f.store.Tx(ctx, func(q *db.Queries) error {
			if f.failDiagnostics != nil && f.failDiagnostics() {
				return errors.New("the disk is full")
			}
			_, err := q.SetRunnerDiagnostics(ctx, db.SetRunnerDiagnosticsParams{Error: d.err, ConsoleTail: d.tail, Name: d.name, ServerID: &serverID})
			return err
		})
		stored[name] = err == nil
		if err == nil {
			continue
		}
		if size += len(d.err) + len(d.tail); size > maxUnstoredBytes {
			f.logger.Warn("dropped a microVM's diagnostics that couldn't be stored", "runner", name, "error", err)
			continue
		}
		f.logger.Warn("failed to store a microVM's diagnostics; will try again", "runner", name, "error", err)
		failed[name] = d
	}
	if len(failed) > 0 {
		f.mu.Lock()
		f.unstored[serverID] = failed
		f.mu.Unlock()
	}
	return stored
}
