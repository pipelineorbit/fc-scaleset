package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
)

// reporter sends reports as an agent that has applied every assignment so
// far from this controller.
type reporter struct {
	h   *harness
	c   *agentapi.Client
	seq int64
}

func (h *harness) reporter(a agent) *reporter {
	return &reporter{h: h, c: h.connect(a, run1)}
}

func (r *reporter) send(vms ...agentapi.MicroVM) agentapi.StatusResponse {
	r.h.t.Helper()
	rev, err := r.h.st.Read.CurrentRevision(context.Background())
	if err != nil {
		r.h.t.Fatal(err)
	}
	return r.sendAt(r.h.srv.instance, rev, vms...)
}

func (r *reporter) sendAt(instance string, rev int64, vms ...agentapi.MicroVM) agentapi.StatusResponse {
	r.h.t.Helper()
	r.seq++
	resp, _, err := r.c.Status(context.Background(), agentapi.Status{
		Seq: r.seq, ObservedController: instance, ObservedRevision: rev,
		Host: hostJSON(r.h.t, 8), Images: json.RawMessage(`[]`), MicroVMs: vms,
	})
	if err != nil {
		r.h.t.Fatal(err)
	}
	return resp
}

func (h *harness) tx(fn func(q *db.Queries, rev int64) error) {
	h.t.Helper()
	ctx := context.Background()
	if err := h.st.Tx(ctx, func(q *db.Queries) error {
		rev, err := q.NextRevision(ctx)
		if err != nil {
			return err
		}
		return fn(q, rev)
	}); err != nil {
		h.t.Fatal(err)
	}
}

func vm(name, state string) agentapi.MicroVM {
	return agentapi.MicroVM{Name: name, State: state, Since: time.Now()}
}

func TestReportsMoveRunnersOn(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	var mu sync.Mutex
	var woken []string
	h.srv.fleet.wake = func(scaleSet string) {
		mu.Lock()
		woken = append(woken, scaleSet)
		mu.Unlock()
	}
	a := h.join("fsn1-01")
	r := h.reporter(a)
	for _, name := range []string{"fc-listen", "fc-fail", "fc-exit", "fc-busy"} {
		h.place(a, name, nil)
	}
	h.tx(func(q *db.Queries, rev int64) error {
		_, err := q.MarkBusy(ctx, db.MarkBusyParams{Now: 1, Revision: rev, Name: "fc-busy"})
		return err
	})
	// As the worker that marks it busy does.
	h.srv.jit.drop("fc-busy")

	// Booting isn't listening yet.
	r.send(vm("fc-listen", agentapi.VMBooting), vm("fc-fail", agentapi.VMBooting), vm("fc-exit", agentapi.VMRunning), vm("fc-busy", agentapi.VMRunning))
	if rn := h.runner("fc-listen"); rn.Phase != agentapi.PhaseStarting {
		t.Fatalf("booting made it %s", rn.Phase)
	}

	listening := vm("fc-listen", agentapi.VMRunning)
	listening.Listening = true
	failed := vm("fc-fail", agentapi.VMFailed)
	failed.Error, failed.ConsoleTail = "copy root file system: \x1b[31mno space\x1b[0m", "kernel panic\r\n"
	resp := r.send(listening, failed, vm("fc-exit", agentapi.VMExited), vm("fc-busy", agentapi.VMExited))
	if len(resp.Done) != 0 || resp.Resync {
		t.Fatalf("answer: %+v", resp)
	}

	if rn := h.runner("fc-listen"); rn.Phase != agentapi.PhaseIdle {
		t.Fatalf("listening made it %s", rn.Phase)
	}
	for name, want := range map[string]string{"fc-fail": endBootFailed, "fc-exit": endExited, "fc-busy": endCompleted} {
		rn := h.runner(name)
		if rn.Phase != agentapi.PhaseStopping || rn.EndReason != want || rn.VMGoneAt == nil {
			t.Errorf("%s: %s, ended %q, gone %v", name, rn.Phase, rn.EndReason, rn.VMGoneAt)
		}
	}
	rn := h.runner("fc-fail")
	if rn.Error != "copy root file system: no space" || rn.ConsoleTail != "kernel panic\n" {
		t.Fatalf("diagnostics weren't cleaned: %q, %q", rn.Error, rn.ConsoleTail)
	}
	if h.srv.jit.size() != 0 {
		t.Fatal("JIT configs were kept for runners past starting")
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(woken, []string{"firecracker"}) {
		t.Fatalf("woke %v, want the scale set once", woken)
	}
}

func TestAnEndedRunnerIsDoneOnceNothingIsLeft(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.join("fsn1-01")
	r := h.reporter(a)
	h.place(a, "fc-1", nil)
	exited := vm("fc-1", agentapi.VMExited)

	// Its registration is still on GitHub: not done yet.
	if resp := r.send(exited); len(resp.Done) != 0 {
		t.Fatalf("done before its registration was removed: %v", resp.Done)
	}
	h.tx(func(q *db.Queries, rev int64) error {
		_, err := q.MarkRegistrationRemoved(ctx, "fc-1")
		if err != nil {
			return err
		}
		_, err = q.TerminateRunner(ctx, db.TerminateRunnerParams{Now: 1, Revision: rev, Name: "fc-1"})
		return err
	})
	if resp := r.send(exited); !slices.Equal(resp.Done, []string{"fc-1"}) {
		t.Fatalf("done = %v", resp.Done)
	}
}

func TestARefusalHoldsTheServerUntilItsNextReport(t *testing.T) {
	h := newHarness(t)
	a := h.join("fsn1-01")
	r := h.reporter(a)
	h.place(a, "fc-1", nil)
	refused := vm("fc-1", agentapi.VMRefused)
	refused.Error = "needs 16384 MiB of memory, 9216 MiB free"
	r.send(refused)
	if rn := h.runner("fc-1"); rn.Phase != agentapi.PhaseStopping || rn.EndReason != endRefused || rn.VMGoneAt == nil {
		t.Fatalf("refused runner: %s, %q", rn.Phase, rn.EndReason)
	}
	if l, _ := h.srv.latest(a.id); !l.held {
		t.Fatal("the server isn't held after a refusal")
	}
	r.send()
	if l, _ := h.srv.latest(a.id); l.held {
		t.Fatal("the server is still held after a fresh report")
	}
}

func TestAMissingRunnerIsGoneOnlyOnceSeen(t *testing.T) {
	h := newHarness(t)
	a := h.join("fsn1-01")
	r := h.reporter(a)
	h.place(a, "fc-1", nil)
	assignedAt := h.runner("fc-1").AssignedRevision

	// Written before the agent read the assignment, or from another
	// controller instance: not missing.
	r.sendAt(h.srv.instance, assignedAt-1)
	r.sendAt("another-instance", assignedAt+100)
	if rn := h.runner("fc-1"); rn.Phase != agentapi.PhaseStarting {
		t.Fatalf("an unseen runner was taken for gone: %s", rn.Phase)
	}
	r.sendAt(h.srv.instance, assignedAt)
	if rn := h.runner("fc-1"); rn.Phase != agentapi.PhaseStopping || rn.EndReason != endBootFailed || rn.VMGoneAt == nil {
		t.Fatalf("a seen, missing runner: %s, %q", rn.Phase, rn.EndReason)
	}
}

func TestAMissingStartingRunnerWithoutItsJITConfigWasInterrupted(t *testing.T) {
	h := newHarness(t)
	a := h.join("fsn1-01")
	r := h.reporter(a)
	h.place(a, "fc-1", nil)
	// As after a controller restart.
	h.srv.jit.drop("fc-1")
	r.send()
	if rn := h.runner("fc-1"); rn.EndReason != endInterrupted {
		t.Fatalf("ended %q, want %q", rn.EndReason, endInterrupted)
	}
}

func TestAMicroVMThatIsntExpectedHereIsResynced(t *testing.T) {
	h := newHarness(t)
	a, b := h.join("fsn1-01"), h.join("fsn1-02")
	r := h.reporter(a)
	h.reporter(b)
	h.placeOnly(a, "fc-registering", nil, false)
	h.place(b, "fc-theirs", nil)
	for _, name := range []string{"fc-registering", "fc-theirs", "fc-unknown"} {
		if resp := r.send(vm(name, agentapi.VMRunning)); !resp.Resync {
			t.Errorf("%s: no resync", name)
		}
		if resp := r.send(vm(name, agentapi.VMExited)); !slices.Equal(resp.Done, []string{name}) {
			t.Errorf("%s ended: done = %v", name, resp.Done)
		}
	}
	if rn := h.runner("fc-theirs"); rn.Phase != agentapi.PhaseStarting {
		t.Fatalf("another server's report moved fc-theirs to %s", rn.Phase)
	}
}

func TestDiagnosticsSentAfterTheEndAreKept(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.join("fsn1-01")
	r := h.reporter(a)
	h.place(a, "fc-ended", nil)
	h.place(a, "fc-stopping", nil)
	// fc-ended has no registration left, so it terminates at once.
	h.tx(func(q *db.Queries, _ int64) error {
		_, err := q.MarkRegistrationRemoved(ctx, "fc-ended")
		return err
	})
	resp := r.send(vm("fc-ended", agentapi.VMFailed), vm("fc-stopping", agentapi.VMFailed))
	if !slices.Equal(resp.Done, []string{"fc-ended"}) {
		t.Fatalf("done = %v", resp.Done)
	}
	// The agent's diagnostics budget ran out: they come with the next
	// report.
	late := func(name string) agentapi.MicroVM {
		m := vm(name, agentapi.VMFailed)
		m.Error, m.ConsoleTail = "jailer: exit status 1", "the tail\n"
		return m
	}
	r.send(late("fc-ended"), late("fc-stopping"))
	for _, name := range []string{"fc-ended", "fc-stopping"} {
		if rn := h.runner(name); rn.Error != "jailer: exit status 1" || rn.ConsoleTail != "the tail\n" {
			t.Errorf("%s (%s): error %q, tail %q", name, rn.Phase, rn.Error, rn.ConsoleTail)
		}
	}
	// Another server's agent can't write them.
	b := h.join("fsn1-02")
	forged := late("fc-ended")
	forged.Error = "forged"
	h.reporter(b).send(forged)
	if rn := h.runner("fc-ended"); rn.Error != "jailer: exit status 1" {
		t.Fatalf("another server overwrote the error: %q", rn.Error)
	}
}

func TestDiagnosticsThatFailToStoreAreTriedAgain(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.join("fsn1-01")
	r := h.reporter(a)
	h.place(a, "fc-1", nil)
	h.tx(func(q *db.Queries, _ int64) error {
		_, err := q.MarkRegistrationRemoved(ctx, "fc-1")
		return err
	})
	failing := true
	h.srv.fleet.failDiagnostics = func() bool { return failing }
	m := vm("fc-1", agentapi.VMFailed)
	m.Error, m.ConsoleTail = "boot failed", "the tail\n"
	if resp := r.send(m); len(resp.Done) != 0 {
		t.Fatalf("done before its diagnostics were stored: %v", resp.Done)
	}
	// The agent sent them once; the next report doesn't have them.
	failing = false
	if resp := r.send(vm("fc-1", agentapi.VMFailed)); !slices.Equal(resp.Done, []string{"fc-1"}) {
		t.Fatalf("done = %v", resp.Done)
	}
	if rn := h.runner("fc-1"); rn.Error != "boot failed" || rn.ConsoleTail != "the tail\n" {
		t.Fatalf("error %q, tail %q", rn.Error, rn.ConsoleTail)
	}
}

func TestAnEndFollowsThePhaseWhenItsWritten(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.join("fsn1-01")
	r := h.reporter(a)
	h.place(a, "fc-1", nil)
	// JobStarted lands after the report was read, before it's applied.
	h.srv.fleet.beforeApply = func() {
		h.tx(func(q *db.Queries, rev int64) error {
			_, err := q.MarkBusy(ctx, db.MarkBusyParams{Now: 1, Revision: rev, Name: "fc-1"})
			return err
		})
	}
	r.send(vm("fc-1", agentapi.VMExited))
	if rn := h.runner("fc-1"); rn.EndReason != endCompleted {
		t.Fatalf("a busy runner ended %q, want %q", rn.EndReason, endCompleted)
	}
}

func TestDiagnosticsTakeOneTransactionAReportAtMost(t *testing.T) {
	h := newHarness(t)
	a := h.join("fsn1-01")
	r := h.reporter(a)
	r.send(vm("fc-quiet", agentapi.VMRunning))
	if n := h.srv.fleet.diagnosticTxs.Load(); n != 0 {
		t.Fatalf("%d transactions for a report without diagnostics", n)
	}
	var vms []agentapi.MicroVM
	for _, name := range []string{"fc-1", "fc-2", "fc-3"} {
		h.place(a, name, nil)
		m := vm(name, agentapi.VMFailed)
		m.Error = "failed"
		vms = append(vms, m)
	}
	r.send(vms...)
	if n := h.srv.fleet.diagnosticTxs.Load(); n != 1 {
		t.Fatalf("%d transactions for one report's diagnostics", n)
	}
}

func TestUnstoredDiagnosticsAreBounded(t *testing.T) {
	h := newHarness(t)
	a := h.join("fsn1-01")
	r := h.reporter(a)
	h.srv.fleet.failDiagnostics = func() bool { return true }
	// Diagnostics that clean to nothing aren't kept at all.
	blank := vm("fc-blank", agentapi.VMFailed)
	blank.Error = "\r"
	r.send(blank)
	if n := len(h.srv.fleet.unstored[a.id]); n != 0 {
		t.Fatalf("%d empty diagnostics kept", n)
	}
	// Many tiny ones still count against the budget.
	var vms []agentapi.MicroVM
	for i := range 20000 {
		m := vm(fmt.Sprintf("fc-%05d", i), agentapi.VMFailed)
		m.Error = "x"
		vms = append(vms, m)
	}
	r.send(vms...)
	h.srv.fleet.mu.Lock()
	n := len(h.srv.fleet.unstored[a.id])
	h.srv.fleet.mu.Unlock()
	if n == 0 || n*64 > maxUnstoredBytes {
		t.Fatalf("%d tiny diagnostics kept, beyond the budget", n)
	}
}

func TestARunnerItsAgentStoppedAtItsStopTimeEndsAsLifetime(t *testing.T) {
	h := newHarness(t)
	a := h.join("fsn1-01")
	r := h.reporter(a)
	past := time.Now().Add(-time.Second).UnixMilli()
	h.place(a, "fc-1", &past)
	stopped := vm("fc-1", agentapi.VMExited)
	stopped.Exit = agentapi.ExitStopped
	r.send(stopped)
	if rn := h.runner("fc-1"); rn.EndReason != endLifetime {
		t.Fatalf("ended %q, want %q", rn.EndReason, endLifetime)
	}
}

func TestAStopJustBeforeTheStopTimeIsStillLifetime(t *testing.T) {
	for _, tc := range []struct {
		early time.Duration
		want  string
	}{{900 * time.Millisecond, endLifetime}, {1500 * time.Millisecond, endExited}} {
		h := newHarness(t)
		a := h.join("fsn1-01")
		r := h.reporter(a)
		now := time.Now()
		h.srv.now = func() time.Time { return now }
		stopAt := now.Add(tc.early).UnixMilli()
		h.place(a, "fc-1", &stopAt)
		stopped := vm("fc-1", agentapi.VMExited)
		stopped.Exit = agentapi.ExitStopped
		r.send(stopped)
		if rn := h.runner("fc-1"); rn.EndReason != tc.want {
			t.Errorf("stopped %s before its stop time: %q, want %q", tc.early, rn.EndReason, tc.want)
		}
	}
}
