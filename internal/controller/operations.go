package controller

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/actions/scaleset"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
	"github.com/pipelineorbit/fc-scaleset/internal/store"
	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
)

// endStopped is a runner an operator stopped.
const (
	endStopped   = "stopped"
	endForgotten = "forgotten"
)

// errNotFound is a server or runner that isn't there; errConflict an
// operation its state doesn't allow.
var (
	errNotFound = errors.New("not found")
	errConflict = errors.New("conflict")
)

// errMoved is a runner placed on a server after the caller read it, so
// the caller holds the wrong server's lock.
var errMoved = errors.New("the runner moved to a server")

// deleteServer forgets a server and revokes its token
// (docs/design/02-controller.md#servers): its agent's next request gets
// identity_revoked, so it stops its microVMs and exits. A server with
// runners is refused unless force; then its runners are stopped, and
// their registrations are cleaned up by their workers. It returns the
// runners it stopped.
func (s *agentServer) deleteServer(ctx context.Context, name string, force bool) (int, error) {
	server, err := s.store.Read.GetServerByName(ctx, name)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("%w: no server %s", errNotFound, name)
	}
	if err != nil {
		return 0, err
	}
	// Under its lock no runner is placed on it. Its runners are read in
	// the transaction, so a worker publishing one meanwhile is seen.
	unlock := s.lockServers([]string{server.ID})
	defer unlock()
	var runners []db.Runner
	var ended []db.Runner
	err = s.store.Tx(ctx, func(q *db.Queries) error {
		var err error
		ended = ended[:0]
		if runners, err = q.ListServerRunners(ctx, &server.ID); err != nil {
			return err
		}
		if len(runners) > 0 && !force {
			return fmt.Errorf("%w: %s has %d runners: drain it first, or use --force to stop them", errConflict, name, len(runners))
		}
		rev, err := q.NextRevision(ctx)
		if err != nil {
			return err
		}
		now := s.now().UnixMilli()
		for _, rn := range runners {
			n, err := stopRunnerTx(ctx, q, rn, now, rev, endStopped)
			if err != nil {
				return err
			}
			if n > 0 && rn.Phase != agentapi.PhaseStopping {
				ended = append(ended, rn)
			}
			// Its agent stops its microVMs once it's refused.
			if _, err := q.MarkVMGone(ctx, db.MarkVMGoneParams{Now: now, Name: rn.Name}); err != nil {
				return err
			}
			if _, err := q.TerminateRunner(ctx, db.TerminateRunnerParams{Now: now, Revision: rev, Name: rn.Name}); err != nil {
				return err
			}
		}
		if n, err := q.DeleteServer(ctx, server.ID); err != nil || n == 0 {
			if err == nil {
				err = fmt.Errorf("%w: no server %s", errNotFound, name)
			}
			return err
		}
		return recordEvent(ctx, q, s.now(), event{severity: "info", kind: "server-deleted", object: "server/" + name,
			message: fmt.Sprintf("by an operator, with %d runners stopped", len(runners))})
	})
	if err != nil {
		return 0, err
	}
	for _, rn := range ended {
		s.fleet.metricEvents.runnerEnded(rn.ScaleSet, endStopped)
	}
	for _, rn := range runners {
		s.jit.drop(rn.Name)
		if s.fleet.breakers != nil {
			s.fleet.breakers.forget(rn.Name)
		}
	}
	if s.fleet.breakers != nil {
		s.fleet.breakers.forgetServer(server.ID)
	}
	s.mu.Lock()
	delete(s.servers, server.ID)
	s.mu.Unlock()
	// Its waiting poll wakes, finds the server gone and is refused.
	s.notify.changed(server.ID)
	s.logger.Info("a server was deleted by an operator", "server", name, "runnersStopped", len(runners))
	return len(runners), nil
}

// stopRunnerTx ends a runner however far it got, with the supplied reason,
// and returns the rows changed: none if it had ended already. A runner
// whose job completed is told to stop now. rn must have been read in the
// same transaction.
func stopRunnerTx(ctx context.Context, q *db.Queries, rn db.Runner, now, rev int64, reason string) (int64, error) {
	switch rn.Phase {
	case "pending":
		return q.CancelPendingRunner(ctx, db.CancelPendingRunnerParams{EndReason: reason, Now: now, Revision: rev, Name: rn.Name})
	case "registering":
		return q.StopRegisteringRunner(ctx, db.StopRegisteringRunnerParams{EndReason: reason, Now: now, Revision: rev, Name: rn.Name})
	case agentapi.PhaseStarting, agentapi.PhaseIdle, agentapi.PhaseBusy:
		return q.StopRunner(ctx, db.StopRunnerParams{EndReason: reason, Now: now, Revision: rev, Name: rn.Name})
	case agentapi.PhaseStopping:
		return q.StopOverrunRunner(ctx, db.StopOverrunRunnerParams{Revision: rev, Name: rn.Name})
	}
	return 0, nil
}

// stopRunner stops a runner at once, busy or not: its agent stops its
// microVM, and its worker removes its registration.
func (s *agentServer) stopRunner(ctx context.Context, name string) (db.Runner, error) {
	// A pending runner can be placed between reading it and stopping it:
	// then it's stopped again under its new server's lock.
	for range 3 {
		rn, err := s.store.Read.GetRunner(ctx, name)
		if errors.Is(err, sql.ErrNoRows) {
			return db.Runner{}, fmt.Errorf("%w: no runner %s", errNotFound, name)
		}
		if err != nil {
			return db.Runner{}, err
		}
		rn, err = s.stopRunnerOn(ctx, name, rn.ServerID)
		if !errors.Is(err, errMoved) {
			return rn, err
		}
	}
	return db.Runner{}, fmt.Errorf("%w: runner %s kept moving: try again", errConflict, name)
}

// stopRunnerOn stops a runner expected on server (nil for none), holding
// that server's lock so no report or exit is applied to it meanwhile.
func (s *agentServer) stopRunnerOn(ctx context.Context, name string, server *string) (db.Runner, error) {
	if server != nil {
		defer s.lockServers([]string{*server})()
	}
	var rn db.Runner
	err := s.store.Tx(ctx, func(q *db.Queries) error {
		var err error
		rn, err = q.GetRunner(ctx, name)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: no runner %s", errNotFound, name)
		}
		if err != nil {
			return err
		}
		if (rn.ServerID == nil) != (server == nil) || (server != nil && *rn.ServerID != *server) {
			return errMoved
		}
		rev, err := q.NextRevision(ctx)
		if err != nil {
			return err
		}
		n, err := stopRunnerTx(ctx, q, rn, s.now().UnixMilli(), rev, endStopped)
		if err != nil {
			return err
		}
		if n == 0 {
			state := "stopping"
			if rn.Phase == "terminated" {
				state = "ended"
			}
			return fmt.Errorf("%w: runner %s is already %s", errConflict, name, state)
		}
		return recordEvent(ctx, q, s.now(), event{severity: "info", kind: "runner-stopped", object: "runner/" + name, message: "by an operator"})
	})
	if err != nil {
		return rn, err
	}
	s.jit.drop(name)
	// Its end is counted now: its exit report finds it stopping already.
	// One whose job completed was counted then.
	if rn.Phase != agentapi.PhaseStopping {
		s.fleet.metricEvents.runnerEnded(rn.ScaleSet, endStopped)
	}
	if rn.Phase != agentapi.PhaseStopping && s.fleet.breakers != nil {
		s.fleet.breakers.ended(rn, endStopped)
	}
	if rn.ServerID != nil {
		s.notify.changed(*rn.ServerID)
	}
	s.logger.Info("a runner was stopped by an operator", "runner", name, "phase", rn.Phase)
	return rn, nil
}

// labelServer sets and removes a server's labels, and sets which are
// dedicated if dedicated isn't nil. Runners already there stay.
func (s *agentServer) labelServer(ctx context.Context, name string, set map[string]string, remove []string, dedicated *[]string) (map[string]string, []string, error) {
	for k, v := range set {
		if !validLabel.MatchString(k) || !validLabel.MatchString(v) {
			return nil, nil, fmt.Errorf("%w: labels are key=value, each 1 to 64 letters, digits, dots, underscores and hyphens", errConflict)
		}
	}
	var labels map[string]string
	var ded []string
	var n int64
	err := s.store.Tx(ctx, func(q *db.Queries) error {
		server, err := q.GetServerByName(ctx, name)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: no server %s", errNotFound, name)
		}
		if err != nil {
			return err
		}
		labels = labelsOf(server.Labels)
		for _, k := range remove {
			delete(labels, k)
		}
		for k, v := range set {
			labels[k] = v
		}
		ded = nil
		_ = json.Unmarshal([]byte(server.Dedicated), &ded)
		if dedicated != nil {
			ded = slices.Clone(*dedicated)
		}
		slices.Sort(ded)
		ded = slices.Compact(ded)
		for _, k := range ded {
			if _, ok := labels[k]; !ok {
				return fmt.Errorf("%w: dedicated label %q isn't one of the server's labels", errConflict, k)
			}
		}
		rawLabels, _ := json.Marshal(labels)
		rawDedicated, _ := json.Marshal(append([]string{}, ded...))
		n, err = q.SetServerLabels(ctx, db.SetServerLabelsParams{Labels: string(rawLabels), Dedicated: string(rawDedicated), Name: name})
		if err != nil || n == 0 {
			return err
		}
		return recordEvent(ctx, q, s.now(), event{severity: "info", kind: "server-labeled", object: "server/" + name,
			message: "labels now" + labelsText(labels)})
	})
	if err != nil {
		return nil, nil, err
	}
	s.logger.Info("a server's labels were changed by an operator", "server", name, "labels", labels, "dedicated", ded)
	return labels, ded, nil
}

// pauseScaleSet pauses or resumes a scale set
// (docs/design/02-controller.md#scale-set-workers), and reports whether
// that changed anything. Its worker closes or opens the message session.
func pauseScaleSet(ctx context.Context, st *store.Store, now time.Time, name string, paused bool) (bool, error) {
	var changed bool
	err := st.Tx(ctx, func(q *db.Queries) error {
		changed = false
		row, err := q.GetScaleSet(ctx, name)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: no scale set %s", errNotFound, name)
		}
		if err != nil {
			return err
		}
		if row.RemovedAt != nil {
			return fmt.Errorf("%w: scale set %s was removed from the configuration, and drains", errConflict, name)
		}
		if (row.Paused != 0) == paused {
			return nil
		}
		value, kind := int64(0), "scale-set-resumed"
		if paused {
			value, kind = 1, "scale-set-paused"
		}
		if _, err := q.SetScaleSetPaused(ctx, db.SetScaleSetPausedParams{Paused: value, Name: name}); err != nil {
			return err
		}
		changed = true
		return recordEvent(ctx, q, now, event{severity: "info", kind: kind, object: "scaleset/" + name, message: "by an operator"})
	})
	return changed, err
}

type scaleSetOps struct {
	workers   *workerSupervisor
	agents    *agentServer
	githubs   map[string]GitHubConfig
	newGitHub func(GitHubConfig, string) (gitHubAPI, string, error)
}

// remove deletes a drained scale set on GitHub, or forgets one whose
// registrations can't be cleaned up. Both require it to be out of config.
func (s *scaleSetOps) remove(ctx context.Context, name string, forget bool) error {
	s.workers.changeMu.Lock()
	defer s.workers.changeMu.Unlock()
	st := s.agents.store
	row, err := st.Read.GetScaleSet(ctx, name)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: no scale set %s", errNotFound, name)
	}
	if err != nil {
		return err
	}
	if row.RemovedAt == nil {
		return fmt.Errorf("%w: remove scale set %s from the configuration first", errConflict, name)
	}
	runners, err := st.Read.ListRunners(ctx, name)
	if err != nil {
		return err
	}
	if !forget && len(runners) != 0 {
		return fmt.Errorf("%w: scale set %s still has %d runners: wait until it drains, or use ctl scaleset forget", errConflict, name, len(runners))
	}

	w := s.workers.stop(name)
	succeeded := false
	defer func() {
		// A failed request mustn't leave its cleanup worker stopped.
		if !succeeded && w != nil {
			s.workers.start(w)
		}
	}()
	if !forget {
		var cfg ScaleSetConfig
		if err := json.Unmarshal([]byte(row.Config), &cfg); err != nil {
			return fmt.Errorf("failed to read the stored configuration: %w", err)
		}
		rows, err := st.Read.ListScaleSets(ctx)
		if err != nil {
			return err
		}
		if err := checkRetainedHosts(rows, nil); err != nil {
			return fmt.Errorf("%w: %w", errConflict, err)
		}
		key, err := remoteScaleSetKey(cfg)
		if err != nil {
			return err
		}
		for _, other := range rows {
			if other.Name == name {
				continue
			}
			var otherCfg ScaleSetConfig
			if err := json.Unmarshal([]byte(other.Config), &otherCfg); err != nil {
				return err
			}
			otherKey, err := remoteScaleSetKey(otherCfg)
			if err != nil {
				return err
			}
			if key == otherKey {
				return fmt.Errorf("%w: scale set %s shares its GitHub identity with %s: forget the removed row instead", errConflict, name, other.Name)
			}
		}
		g, ok := s.githubs[cfg.GitHub]
		if !ok {
			return fmt.Errorf("%w: add github entry %s back to delete the scale set, or use ctl scaleset forget", errConflict, cfg.GitHub)
		}
		gh, _, err := s.newGitHub(g, cfg.URL)
		if err != nil {
			return err
		}
		callCtx, cancel := context.WithTimeout(ctx, gitHubCallTimeout)
		group, err := runnerGroupID(callCtx, gh, cfg.RunnerGroup)
		metrics := s.agents.fleet.metricEvents
		if cfg.RunnerGroup != "" && cfg.RunnerGroup != scaleset.DefaultRunnerGroup {
			metrics.githubCall(name, "get_runner_group", err)
		}
		if errors.Is(err, errRemoteAbsent) {
			// Its group is gone, so the scale set is too.
			err = nil
		} else if err == nil {
			var remote *scaleset.RunnerScaleSet
			remote, err = gh.GetRunnerScaleSet(callCtx, group, cfg.GitHubName())
			metrics.githubCall(name, "get_scale_set", err)
			if err == nil && remote != nil {
				err = gh.DeleteRunnerScaleSet(callCtx, remote.ID)
				metrics.githubCall(name, "delete_scale_set", err)
			}
		}
		cancel()
		if err != nil && !errors.Is(err, errRemoteAbsent) {
			return fmt.Errorf("failed to delete scale set %s from GitHub: %w", name, err)
		}
	}

	ids := []string{}
	for _, rn := range runners {
		if rn.ServerID != nil {
			ids = append(ids, *rn.ServerID)
		}
	}
	defer s.agents.lockServers(ids)()
	kind, message := "scale-set-deleted", "by an operator, after draining and deleting it from GitHub"
	if forget {
		kind, message = "scale-set-forgotten", "by an operator; remaining registrations are left to GitHub"
	}
	var ended int64
	err = st.Tx(ctx, func(q *db.Queries) error {
		// Reports may have advanced the runners while the worker stopped.
		var err error
		ended = 0
		runners, err = q.ListRunners(ctx, name)
		if err != nil {
			return err
		}
		if !forget && len(runners) != 0 {
			return fmt.Errorf("%w: scale set %s still has runners", errConflict, name)
		}
		now := s.agents.now()
		rev, err := q.NextRevision(ctx)
		if err != nil {
			return err
		}
		for _, rn := range runners {
			n, err := stopRunnerTx(ctx, q, rn, now.UnixMilli(), rev, endForgotten)
			if err != nil {
				return err
			}
			if rn.Phase != agentapi.PhaseStopping {
				ended += n
			}
			if _, err := q.MarkRegistrationRemoved(ctx, rn.Name); err != nil {
				return err
			}
			// Room stays held until the agent reports the microVM gone.
			if _, err := q.TerminateRunner(ctx, db.TerminateRunnerParams{Now: now.UnixMilli(), Revision: rev, Name: rn.Name}); err != nil {
				return err
			}
		}
		if n, err := q.DeleteScaleSet(ctx, name); err != nil || n == 0 {
			if err == nil {
				err = fmt.Errorf("%w: scale set %s isn't removed", errConflict, name)
			}
			return err
		}
		return recordEvent(ctx, q, now, event{severity: "info", kind: kind, object: "scaleset/" + name, message: message})
	})
	if err != nil {
		return err
	}
	succeeded = true
	s.agents.fleet.metricEvents.runnerEnds(name, endForgotten, ended)
	for _, rn := range runners {
		s.agents.jit.drop(rn.Name)
		if bs := s.agents.fleet.breakers; bs != nil {
			bs.forget(rn.Name)
		}
	}
	if bs := s.agents.fleet.breakers; bs != nil {
		bs.forgetScaleSet(name)
	}
	for _, id := range ids {
		s.agents.notify.changed(id)
	}
	s.agents.logger.Info(message, "operation", kind, "scaleSet", name)
	return nil
}
