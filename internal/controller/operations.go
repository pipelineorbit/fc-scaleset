package controller

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
)

// endStopped is a runner an operator stopped.
const endStopped = "stopped"

// errNotFound is a server or runner that isn't there; errConflict an
// operation its state doesn't allow.
var (
	errNotFound = errors.New("not found")
	errConflict = errors.New("conflict")
)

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
	unlock := s.lockServers([]string{server.ID})
	defer unlock()
	runners, err := s.store.Read.ListServerRunners(ctx, &server.ID)
	if err != nil {
		return 0, err
	}
	if len(runners) > 0 && !force {
		return 0, fmt.Errorf("%w: %s has %d runners: drain it first, or use --force to stop them", errConflict, name, len(runners))
	}
	err = s.store.Tx(ctx, func(q *db.Queries) error {
		rev, err := q.NextRevision(ctx)
		if err != nil {
			return err
		}
		now := s.now().UnixMilli()
		for _, rn := range runners {
			if err := stopRunnerTx(ctx, q, rn, now, rev); err != nil {
				return err
			}
			// Its agent stops its microVMs once it's refused.
			if _, err := q.MarkVMGone(ctx, db.MarkVMGoneParams{Now: now, Name: rn.Name}); err != nil {
				return err
			}
			if _, err := q.TerminateRunner(ctx, db.TerminateRunnerParams{Now: now, Revision: rev, Name: rn.Name}); err != nil {
				return err
			}
		}
		if _, err := q.DeleteServer(ctx, server.ID); err != nil {
			return err
		}
		return recordEvent(ctx, q, s.now(), event{severity: "info", kind: "server-deleted", object: "server/" + name,
			message: fmt.Sprintf("by an operator, with %d runners stopped", len(runners))})
	})
	if err != nil {
		return 0, err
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

// stopRunnerTx ends a runner however far it got, as an operator's stop.
// A runner whose job completed is told to stop now; one that's ended
// already is left alone.
func stopRunnerTx(ctx context.Context, q *db.Queries, rn db.Runner, now, rev int64) error {
	var err error
	switch rn.Phase {
	case "pending":
		_, err = q.CancelPendingRunner(ctx, db.CancelPendingRunnerParams{EndReason: endStopped, Now: now, Revision: rev, Name: rn.Name})
	case "registering":
		_, err = q.StopRegisteringRunner(ctx, db.StopRegisteringRunnerParams{EndReason: endStopped, Now: now, Revision: rev, Name: rn.Name})
	case agentapi.PhaseStarting, agentapi.PhaseIdle, agentapi.PhaseBusy:
		_, err = q.StopRunner(ctx, db.StopRunnerParams{EndReason: endStopped, Now: now, Revision: rev, Name: rn.Name})
	case agentapi.PhaseStopping:
		_, err = q.StopOverrunRunner(ctx, db.StopOverrunRunnerParams{Revision: rev, Name: rn.Name})
	}
	return err
}

// stopRunner stops a runner at once, busy or not: its agent stops its
// microVM, and its worker removes its registration.
func (s *agentServer) stopRunner(ctx context.Context, name string) (db.Runner, error) {
	rn, err := s.store.Read.GetRunner(ctx, name)
	if errors.Is(err, sql.ErrNoRows) {
		return db.Runner{}, fmt.Errorf("%w: no runner %s", errNotFound, name)
	}
	if err != nil {
		return db.Runner{}, err
	}
	if rn.ServerID != nil {
		defer s.lockServers([]string{*rn.ServerID})()
		// Read again under the lock: a report may have moved it on.
		if rn, err = s.store.Read.GetRunner(ctx, name); err != nil {
			return db.Runner{}, err
		}
	}
	if rn.Phase == "terminated" || (rn.Phase == agentapi.PhaseStopping && rn.Desired == agentapi.DesiredStopped) {
		return rn, fmt.Errorf("%w: runner %s is already %s", errConflict, name, map[bool]string{true: "ended", false: "stopping"}[rn.Phase == "terminated"])
	}
	if err := s.store.Tx(ctx, func(q *db.Queries) error {
		rev, err := q.NextRevision(ctx)
		if err != nil {
			return err
		}
		if err := stopRunnerTx(ctx, q, rn, s.now().UnixMilli(), rev); err != nil {
			return err
		}
		return recordEvent(ctx, q, s.now(), event{severity: "info", kind: "runner-stopped", object: "runner/" + name, message: "by an operator"})
	}); err != nil {
		return rn, err
	}
	s.jit.drop(name)
	if rn.Phase == "registering" && s.fleet.breakers != nil {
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
