package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
)

const testImage = "ghcr.io/pipelineorbit/fc-runner-images/ubuntu-24.04@sha256:3b1f"

type fakeHost struct {
	mu       sync.Mutex
	notReady string
	alloc    Resources
	ready    map[string]bool
}

func (h *fakeHost) NotReady() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.notReady
}

func (h *fakeHost) Allocatable() Resources {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.alloc
}

func (h *fakeHost) ImageReady(ref string, diskGiB int) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.ready[fmt.Sprintf("%s@%d", ref, diskGiB)]
}

func (h *fakeHost) Host() agentapi.Host {
	return agentapi.Host{OS: "test", CPUs: 16, Checks: []agentapi.Check{{Name: "kvm", OK: true}}}
}

func (h *fakeHost) Images() []agentapi.ImageStatus {
	return []agentapi.ImageStatus{{Digest: "sha256:3b1f", DiskGiB: 40, State: agentapi.ImageReady}}
}

type fakeLauncher struct {
	mu        sync.Mutex
	vms       map[string]*fakeVM
	fail      map[string]error
	block     chan struct{}
	active    int
	maxActive int
	// ready makes Launch return a microVM that has already listened and
	// exited.
	ready bool
	// ignoreCancel makes a blocked Launch boot even once it's cancelled.
	ignoreCancel bool
}

func (l *fakeLauncher) Launch(ctx context.Context, spec VMSpec) (VM, error) {
	l.mu.Lock()
	l.active++
	l.maxActive = max(l.maxActive, l.active)
	block, ignoreCancel := l.block, l.ignoreCancel
	l.mu.Unlock()
	if block != nil && ignoreCancel {
		<-block
	} else if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			l.mu.Lock()
			l.active--
			l.mu.Unlock()
			return nil, ctx.Err()
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.active--
	if err := l.fail[spec.Name]; err != nil {
		return nil, err
	}
	v := &fakeVM{spec: spec, listening: make(chan struct{}), done: make(chan struct{}), tail: "booting " + spec.Name + "\x1b[0m\n"}
	if l.ready {
		close(v.listening)
		v.end(agentapi.ExitGuestReboot)
	}
	l.vms[spec.Name] = v
	return v, nil
}

func (l *fakeLauncher) vm(name string) *fakeVM {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.vms[name]
}

type fakeVM struct {
	spec      VMSpec
	listening chan struct{}
	done      chan struct{}
	once      sync.Once
	mu        sync.Mutex
	exit      string
	cleared   bool
	stops     int
	failStops int
	tail      string
}

func (v *fakeVM) Listening() <-chan struct{} { return v.listening }
func (v *fakeVM) Done() <-chan struct{}      { return v.done }
func (v *fakeVM) ConsoleTail() string        { return v.tail }

func (v *fakeVM) Exit() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.exit
}

func (v *fakeVM) ClearMetadata(context.Context) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.cleared = true
	return nil
}

func (v *fakeVM) Stop(context.Context) error {
	v.mu.Lock()
	v.stops++
	if v.failStops > 0 {
		v.failStops--
		v.mu.Unlock()
		return errors.New("still running")
	}
	v.mu.Unlock()
	v.end(agentapi.ExitStopped)
	return nil
}

func (v *fakeVM) end(exit string) {
	v.once.Do(func() {
		v.mu.Lock()
		v.exit = exit
		v.mu.Unlock()
		close(v.done)
	})
}

func (v *fakeVM) wasCleared() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.cleared
}

type harness struct {
	t        *testing.T
	f        *fakeController
	a        *testAgent
	host     *fakeHost
	launcher *fakeLauncher
	session  *Session
	serverID string
	cancel   context.CancelFunc
	result   chan error
}

// start joins and connects an agent, then runs it against the fake
// controller with short intervals.
func start(t *testing.T, alloc Resources, configure ...func(*runtime)) *harness {
	t.Helper()
	f := newFakeController(t)
	a := newTestAgent(t, f, "a1")
	a.cfg.MaxParallelLaunches = 2
	a.writeJoinToken(t, f.newJoinToken(1, nil))
	ctx := context.Background()
	id, err := a.Join(ctx)
	require.NoError(t, err)
	s, err := a.Connect(ctx, id)
	require.NoError(t, err)
	s.ReportInterval = 50 * time.Millisecond
	// The runtime's own waits are real; only joining's backoff is skipped.
	a.sleep = sleep
	h := &harness{
		t: t, f: f, a: a, session: s, serverID: id.ServerID,
		host:     &fakeHost{alloc: alloc, ready: map[string]bool{testImage + "@40": true}},
		launcher: &fakeLauncher{vms: map[string]*fakeVM{}, fail: map[string]error{}},
		result:   make(chan error, 1),
	}
	r := a.newRuntime(s, h.launcher, h.host)
	r.reconcileEvery = 10 * time.Millisecond
	r.emptyWait = 20 * time.Millisecond
	r.pollWait = 200 * time.Millisecond
	r.minReportGap = 0
	for _, c := range configure {
		c(r)
	}
	runCtx, cancel := context.WithCancel(ctx)
	h.cancel = cancel
	go func() { h.result <- r.run(runCtx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-h.result:
		case <-time.After(10 * time.Second):
			t.Error("the agent didn't stop")
		}
	})
	return h
}

var roomy = Resources{VCPUs: 16, MemoryMiB: 65536, DiskGiB: 1000, MicroVMs: 100}

func runner(name string) agentapi.Assignment {
	return agentapi.Assignment{
		Name: name, ScaleSet: "linux", Image: testImage,
		VCPUs: 4, MemoryMiB: 16384, DiskGiB: 40, JITConfig: "jit-" + name,
	}
}

// vmState is how the last report shows a runner, or "" if it doesn't.
func (h *harness) vmState(name string) agentapi.MicroVM {
	st, _ := h.f.lastReport(h.serverID)
	for _, m := range st.MicroVMs {
		if m.Name == name {
			return m
		}
	}
	return agentapi.MicroVM{}
}

// reportedError is the error a report carried for a runner: each is sent
// until a report with it is accepted, then not again.
func (h *harness) reportedError(name string) string {
	for _, st := range h.f.allReports(h.serverID) {
		for _, m := range st.MicroVMs {
			if m.Name == name && m.Error != "" {
				return m.Error
			}
		}
	}
	return ""
}

func (h *harness) eventually(what string, cond func() bool) {
	h.t.Helper()
	require.Eventually(h.t, cond, 5*time.Second, 5*time.Millisecond, what)
}

func (h *harness) reportedAs(name, state string) {
	h.t.Helper()
	h.eventually(name+" reported "+state, func() bool { return h.vmState(name).State == state })
}

func TestARunnerFromAssignmentToExit(t *testing.T) {
	h := start(t, roomy)
	h.f.assign(h.serverID, runner("fc-1"))

	h.eventually("booted", func() bool { return h.launcher.vm("fc-1") != nil })
	v := h.launcher.vm("fc-1")
	assert.Equal(t, "jit-fc-1", v.spec.JITConfig)
	h.reportedAs("fc-1", agentapi.VMRunning)
	assert.False(t, h.vmState("fc-1").Listening)

	close(v.listening)
	h.eventually("listening", func() bool { return h.vmState("fc-1").Listening })
	assert.True(t, v.wasCleared(), "the JIT config is cleared from the metadata once the runner listens")

	// The job is done and the guest reboots.
	v.end(agentapi.ExitGuestReboot)
	h.reportedAs("fc-1", agentapi.VMExited)
	m := h.vmState("fc-1")
	assert.Equal(t, agentapi.ExitGuestReboot, m.Exit)
	assert.Empty(t, m.ConsoleTail, "a runner that was listening ended normally")

	// Once the controller is done with it, it's no longer reported.
	h.f.update("fc-1", func(a *agentapi.Assignment) { a.Phase = agentapi.PhaseTerminated })
	h.eventually("forgotten", func() bool {
		st, _ := h.f.lastReport(h.serverID)
		return h.vmState("fc-1").Name == "" && st.ObservedRevision > 1
	})

	for _, st := range h.f.allReports(h.serverID) {
		for _, m := range st.MicroVMs {
			assert.NotContains(t, fmt.Sprint(m), "jit-", "a JIT config never appears in a report")
		}
	}
}

func TestReportsAreOrderedAndConsistent(t *testing.T) {
	h := start(t, roomy)
	h.f.assign(h.serverID, runner("fc-1"))
	h.reportedAs("fc-1", agentapi.VMRunning)
	reports := h.f.allReports(h.serverID)
	for i, st := range reports {
		assert.Equal(t, int64(i+1), st.Seq)
		// A report that shows the runner has applied the revision it came at.
		for _, m := range st.MicroVMs {
			if m.Name == "fc-1" {
				assert.GreaterOrEqual(t, st.ObservedRevision, int64(1))
				assert.Equal(t, "c1", st.ObservedController)
			}
		}
	}
	last := reports[len(reports)-1]
	assert.JSONEq(t, `{"os":"test","kernel":"","cpus":16,"memoryMiB":0,"network":{"dns":null,"allow":null},"allocatable":{"vcpus":0,"memoryMiB":0,"diskGiB":0,"microVMs":0,"parallelLaunches":0},"usage":{"cpuPercent":0,"memoryUsedMiB":0,"diskFreeGiB":0,"load1":0},"firecracker":{"version":"","installed":null},"checks":[{"name":"kvm","ok":true}]}`, string(last.Host))
}

func TestRefusesWhatDoesntFit(t *testing.T) {
	h := start(t, Resources{VCPUs: 8, MemoryMiB: 24576, DiskGiB: 1000, MicroVMs: 10})
	h.f.assign(h.serverID, runner("fc-1"))
	h.reportedAs("fc-1", agentapi.VMRunning)

	h.f.assign(h.serverID, runner("fc-2"))
	h.reportedAs("fc-2", agentapi.VMRefused)
	assert.Equal(t, "needs 16384 MiB of memory, 8192 free", h.reportedError("fc-2"))

	other := runner("fc-3")
	other.Image = testImage + "-other"
	other.MemoryMiB = 1024
	h.f.assign(h.serverID, other)
	h.reportedAs("fc-3", agentapi.VMRefused)
	assert.Contains(t, h.reportedError("fc-3"), "isn't ready here at 40 GiB")

	h.host.mu.Lock()
	h.host.notReady = "kvm: /dev/kvm is missing"
	h.host.mu.Unlock()
	small := runner("fc-4")
	small.MemoryMiB = 1024
	h.f.assign(h.serverID, small)
	h.reportedAs("fc-4", agentapi.VMRefused)
	assert.Equal(t, "the server isn't ready: kvm: /dev/kvm is missing", h.vmState("fc-4").Error)

	// A repeat of a refused runner doesn't take it.
	h.f.update("fc-2", func(*agentapi.Assignment) {})
	time.Sleep(100 * time.Millisecond)
	assert.Nil(t, h.launcher.vm("fc-2"))
	assert.Nil(t, h.launcher.vm("fc-3"))
}

func TestLeavesARunnerWithoutAJITConfigAlone(t *testing.T) {
	h := start(t, roomy)
	r := runner("fc-1")
	r.JITConfig = ""
	h.f.assign(h.serverID, r)
	h.f.assign(h.serverID, runner("fc-2"))
	h.reportedAs("fc-2", agentapi.VMRunning)
	assert.Empty(t, h.vmState("fc-1").Name, "neither taken nor refused")
	assert.Nil(t, h.launcher.vm("fc-1"))
}

func TestStopsWhatTheControllerStops(t *testing.T) {
	h := start(t, roomy)
	h.f.assign(h.serverID, runner("fc-1"))
	h.reportedAs("fc-1", agentapi.VMRunning)

	h.f.update("fc-1", func(a *agentapi.Assignment) { a.Desired = agentapi.DesiredStopped; a.Phase = agentapi.PhaseStopping })
	h.reportedAs("fc-1", agentapi.VMExited)
	assert.Equal(t, agentapi.ExitStopped, h.vmState("fc-1").Exit)
	assert.Equal(t, 1, h.launcher.vm("fc-1").stops)
	var tail string
	h.eventually("the console tail reported", func() bool {
		for _, st := range h.f.allReports(h.serverID) {
			for _, m := range st.MicroVMs {
				if m.ConsoleTail != "" {
					tail = m.ConsoleTail
				}
			}
		}
		return tail != ""
	})
	assert.Equal(t, "booting fc-1\n", tail, "it ended before it was listening; the tail is cleaned")
}

func TestEnforcesStopTimes(t *testing.T) {
	h := start(t, roomy)
	r := runner("fc-1")
	stopIn := int64(1)
	r.StopIn = &stopIn
	h.f.assign(h.serverID, r)
	h.reportedAs("fc-1", agentapi.VMRunning)
	// A later answer can't push the stop time back.
	h.f.update("fc-1", func(a *agentapi.Assignment) { later := int64(3600); a.StopIn = &later })
	h.reportedAs("fc-1", agentapi.VMExited)
	assert.Equal(t, agentapi.ExitStopped, h.vmState("fc-1").Exit)

	passed := runner("fc-2")
	zero := int64(0)
	passed.StopIn = &zero
	h.f.assign(h.serverID, passed)
	h.reportedAs("fc-2", agentapi.VMFailed)
	assert.Equal(t, "its stop time passed before it booted", h.reportedError("fc-2"))
	assert.Nil(t, h.launcher.vm("fc-2"))
}

func TestBootFailures(t *testing.T) {
	h := start(t, roomy)
	h.launcher.mu.Lock()
	h.launcher.fail["fc-1"] = errors.New("copy root file system: no space left on device\x00")
	h.launcher.mu.Unlock()
	h.f.assign(h.serverID, runner("fc-1"))
	h.reportedAs("fc-1", agentapi.VMFailed)
	assert.Equal(t, "copy root file system: no space left on device", h.reportedError("fc-1"))

	// It's never retried in this run.
	h.f.update("fc-1", func(*agentapi.Assignment) {})
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, agentapi.VMFailed, h.vmState("fc-1").State)
}

func TestLaunchesAtMostMaxParallelLaunches(t *testing.T) {
	h := start(t, roomy)
	block := make(chan struct{})
	h.launcher.mu.Lock()
	h.launcher.block = block
	h.launcher.mu.Unlock()
	for i := range 4 {
		r := runner(fmt.Sprintf("fc-%d", i))
		r.VCPUs, r.MemoryMiB = 1, 1024
		h.f.assign(h.serverID, r)
	}
	h.eventually("two booting, two waiting", func() bool {
		st, _ := h.f.lastReport(h.serverID)
		counts := map[string]int{}
		for _, m := range st.MicroVMs {
			counts[m.State]++
		}
		return counts[agentapi.VMBooting] == 2 && counts[agentapi.VMPreparing] == 2
	})
	close(block)
	for i := range 4 {
		h.reportedAs(fmt.Sprintf("fc-%d", i), agentapi.VMRunning)
	}
	h.launcher.mu.Lock()
	defer h.launcher.mu.Unlock()
	assert.Equal(t, 2, h.launcher.maxActive)
}

func TestAFullListStopsWhatItLeavesOut(t *testing.T) {
	h := start(t, roomy)
	h.f.assign(h.serverID, runner("fc-1"))
	h.f.assign(h.serverID, runner("fc-2"))
	h.reportedAs("fc-1", agentapi.VMRunning)
	h.reportedAs("fc-2", agentapi.VMRunning)

	// The controller restarts and has lost fc-2: the agent applies nothing
	// from the new instance until its full list, which leaves fc-2 out.
	h.f.mu.Lock()
	delete(h.f.runners, "fc-2")
	h.f.mu.Unlock()
	h.f.restart("c2")
	h.f.update("fc-1", func(*agentapi.Assignment) {})
	h.eventually("moved to the new instance", func() bool {
		st, _ := h.f.lastReport(h.serverID)
		return st.ObservedController == "c2"
	})
	h.eventually("fc-2 stopped and forgotten", func() bool { return h.vmState("fc-2").Name == "" })
	assert.Equal(t, 1, h.launcher.vm("fc-2").stops)
	assert.Equal(t, agentapi.VMRunning, h.vmState("fc-1").State)
	for _, st := range h.f.allReports(h.serverID) {
		if st.ObservedController == "c2" {
			assert.GreaterOrEqual(t, st.ObservedRevision, int64(4))
		}
	}
}

func TestResyncAsksForAFullList(t *testing.T) {
	h := start(t, roomy)
	h.f.assign(h.serverID, runner("fc-1"))
	h.reportedAs("fc-1", agentapi.VMRunning)

	// The controller forgets fc-1 without telling the agent: its next
	// report gets resync, and the full list stops it.
	h.f.mu.Lock()
	delete(h.f.runners, "fc-1")
	h.f.mu.Unlock()
	h.eventually("stopped", func() bool {
		v := h.launcher.vm("fc-1")
		v.mu.Lock()
		defer v.mu.Unlock()
		return v.stops == 1
	})
}

func TestConsoleTailsAreDeliveredOnce(t *testing.T) {
	h := start(t, roomy)
	h.f.assign(h.serverID, runner("fc-1"))
	h.reportedAs("fc-1", agentapi.VMRunning)
	h.f.fail(agentapi.PathStatus, 413, agentapi.CodeTooLarge)
	h.launcher.vm("fc-1").end(agentapi.ExitCrashed)
	h.reportedAs("fc-1", agentapi.VMExited)
	time.Sleep(200 * time.Millisecond)

	var withTail int
	for _, st := range h.f.allReports(h.serverID) {
		for _, m := range st.MicroVMs {
			if m.ConsoleTail != "" {
				withTail++
			}
		}
	}
	assert.Equal(t, 1, withTail)
}

func TestStopsForGoodWhenTheServerIsDeleted(t *testing.T) {
	h := start(t, roomy)
	h.f.assign(h.serverID, runner("fc-1"))
	h.reportedAs("fc-1", agentapi.VMRunning)
	reports := len(h.f.allReports(h.serverID))

	h.f.mu.Lock()
	h.f.servers[h.serverID].revoked = true
	h.f.mu.Unlock()
	select {
	case err := <-h.result:
		assert.True(t, agentapi.Fatal(err), "%v", err)
		h.result <- err
	case <-time.After(5 * time.Second):
		t.Fatal("the agent didn't stop")
	}
	assert.Equal(t, 1, h.launcher.vm("fc-1").stops, "its microVMs are stopped")
	assert.LessOrEqual(t, len(h.f.allReports(h.serverID)), reports+1)
}

func TestReconnectsWhenTheControllerAsks(t *testing.T) {
	h := start(t, roomy)
	h.f.assign(h.serverID, runner("fc-1"))
	h.reportedAs("fc-1", agentapi.VMRunning)

	// The controller's database is restored from before this run.
	h.f.mu.Lock()
	h.f.servers[h.serverID].run = &agentapi.Run{Number: h.session.Run.Number - 1, ID: "old"}
	h.f.mu.Unlock()
	h.eventually("connected again with the same run", func() bool {
		h.f.mu.Lock()
		defer h.f.mu.Unlock()
		return *h.f.servers[h.serverID].run == h.session.Run
	})
	select {
	case err := <-h.result:
		t.Fatalf("the agent stopped: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	assert.Equal(t, 0, h.launcher.vm("fc-1").stops, "nothing is stopped")
}

func TestShutdownStopsEveryMicroVMAndReports(t *testing.T) {
	h := start(t, roomy)
	h.f.assign(h.serverID, runner("fc-1"))
	h.f.assign(h.serverID, runner("fc-2"))
	h.reportedAs("fc-1", agentapi.VMRunning)
	h.reportedAs("fc-2", agentapi.VMRunning)
	close(h.launcher.vm("fc-1").listening)

	h.cancel()
	select {
	case err := <-h.result:
		require.NoError(t, err)
		h.result <- nil
	case <-time.After(5 * time.Second):
		t.Fatal("the agent didn't stop")
	}
	for _, name := range []string{"fc-1", "fc-2"} {
		assert.Equal(t, 1, h.launcher.vm(name).stops, name)
		assert.Equal(t, agentapi.VMExited, h.vmState(name).State, "the last report says so")
	}
}

func TestSnapshotKeepsDiagnosticsInBudget(t *testing.T) {
	a := newTestAgent(t, newFakeController(t), "a1")
	r := a.newRuntime(&Session{}, &fakeLauncher{}, &fakeHost{})
	big := strings.Repeat("x", agentapi.MaxConsoleTailBytes)
	for i := range 20 {
		name := fmt.Sprintf("fc-%02d", i)
		r.vms[name] = &vm{state: agentapi.VMExited, tail: big, tailPending: true}
	}
	st, tails := r.snapshot()
	assert.Len(t, st.MicroVMs, 20, "microVMs are never left out to make room")
	assert.Len(t, tails, agentapi.MaxDiagnosticsBytes/agentapi.MaxConsoleTailBytes)
}

func TestAStopDuringBootCancelsTheLaunch(t *testing.T) {
	h := start(t, roomy)
	block := make(chan struct{})
	h.launcher.mu.Lock()
	h.launcher.block = block
	h.launcher.mu.Unlock()
	h.f.assign(h.serverID, runner("fc-1"))
	h.reportedAs("fc-1", agentapi.VMBooting)
	h.f.update("fc-1", func(a *agentapi.Assignment) { a.Desired = agentapi.DesiredStopped; a.Phase = agentapi.PhaseStopping })
	h.reportedAs("fc-1", agentapi.VMFailed)
	assert.Equal(t, "stopped before it booted", h.reportedError("fc-1"))
	assert.Nil(t, h.launcher.vm("fc-1"), "the launch was cancelled")
	close(block)
}

func TestTheWatchWaitsAsTheControllerSays(t *testing.T) {
	h := start(t, roomy)
	h.eventually("watching", func() bool { return len(h.f.requests(agentapi.PathAssignments)) > 1 })
	h.f.failAfter(agentapi.PathAssignments, 429, agentapi.CodeTooManyRequests, 2*time.Second)
	h.f.assign(h.serverID, runner("fc-1"))
	h.reportedAs("fc-1", agentapi.VMRunning)
	reqs := h.f.requests(agentapi.PathAssignments)
	for i := 1; i < len(reqs); i++ {
		if reqs[i].Sub(reqs[i-1]) >= 2*time.Second {
			return
		}
	}
	t.Fatalf("no gap of 2 seconds after the 429 between %d requests", len(reqs))
}

func TestReportsWaitAsTheControllerSays(t *testing.T) {
	h := start(t, roomy)
	h.f.assign(h.serverID, runner("fc-1"))
	h.reportedAs("fc-1", agentapi.VMRunning)
	h.f.failAfter(agentapi.PathStatus, 429, agentapi.CodeTooManyRequests, 2*time.Second)
	h.eventually("the 429", func() bool {
		h.f.mu.Lock()
		defer h.f.mu.Unlock()
		return len(h.f.failNext[agentapi.PathStatus]) == 0
	})
	refused := time.Now()
	// A change right after doesn't hurry the next report.
	h.launcher.vm("fc-1").end(agentapi.ExitGuestReboot)
	h.reportedAs("fc-1", agentapi.VMExited)
	reqs := h.f.requests(agentapi.PathStatus)
	assert.GreaterOrEqual(t, reqs[len(reqs)-1].Sub(refused), 1900*time.Millisecond)
}

func TestAnEmptyControllerIsntPolledInALoop(t *testing.T) {
	h := start(t, roomy, func(r *runtime) { r.emptyWait = 200 * time.Millisecond })
	time.Sleep(time.Second)
	n := len(h.f.requests(agentapi.PathAssignments))
	assert.LessOrEqual(t, n, 7, "about one full list every 200ms at revision 0, not a busy loop")
	assert.GreaterOrEqual(t, n, 2)
	h.f.assign(h.serverID, runner("fc-1"))
	h.reportedAs("fc-1", agentapi.VMRunning)
}

func TestErrorsAreDeliveredOnceAndBeforeDone(t *testing.T) {
	h := start(t, Resources{VCPUs: 1, MemoryMiB: 1024, DiskGiB: 100, MicroVMs: 10})
	// Refused for room; the 413 makes the next report go without
	// diagnostics, and done mustn't hide the error meanwhile.
	h.f.fail(agentapi.PathStatus, 413, agentapi.CodeTooLarge)
	h.f.assign(h.serverID, runner("fc-1"))
	h.eventually("the error delivered", func() bool { return h.reportedError("fc-1") != "" })
	var with int
	for _, st := range h.f.allReports(h.serverID) {
		for _, m := range st.MicroVMs {
			if m.Error != "" {
				with++
			}
		}
	}
	assert.Equal(t, 1, with, "sent until accepted, then not again")
}

func TestAGuestThatListensAndExitsAtOnceWasListening(t *testing.T) {
	h := start(t, roomy)
	h.launcher.mu.Lock()
	h.launcher.ready = true
	h.launcher.mu.Unlock()
	h.f.assign(h.serverID, runner("fc-1"))
	h.reportedAs("fc-1", agentapi.VMExited)
	assert.True(t, h.vmState("fc-1").Listening)
}

func TestFailedReportsBackOff(t *testing.T) {
	h := start(t, roomy)
	h.f.assign(h.serverID, runner("fc-1"))
	h.reportedAs("fc-1", agentapi.VMRunning)
	before := len(h.f.requests(agentapi.PathStatus))
	h.f.fail(agentapi.PathStatus, 503, agentapi.CodeUnavailable)
	h.f.fail(agentapi.PathStatus, 503, agentapi.CodeUnavailable)
	// Changes keep waking the report loop meanwhile.
	h.f.assign(h.serverID, runner("fc-2"))
	h.f.assign(h.serverID, runner("fc-3"))
	h.reportedAs("fc-3", agentapi.VMRunning)
	reqs := h.f.requests(agentapi.PathStatus)[before:]
	require.GreaterOrEqual(t, len(reqs), 3)
	assert.GreaterOrEqual(t, reqs[1].Sub(reqs[0]), 900*time.Millisecond, "a second after the first failure")
	assert.GreaterOrEqual(t, reqs[2].Sub(reqs[1]), 1900*time.Millisecond, "two after the second")
}

func TestAProxysAnswersAreNotTheControllers(t *testing.T) {
	h := start(t, Resources{VCPUs: 1, MemoryMiB: 1024, DiskGiB: 100, MicroVMs: 10})
	h.eventually("watching", func() bool { return len(h.f.requests(agentapi.PathAssignments)) > 1 })
	h.f.mu.Lock()
	h.f.proxyAnswers[agentapi.PathAssignments] = 2
	h.f.proxyAnswers[agentapi.PathStatus] = 1
	h.f.mu.Unlock()
	start := len(h.f.requests(agentapi.PathAssignments))
	// Refused, so it has an error to deliver; the first report carrying it
	// gets the proxy's answer, which delivers nothing.
	h.f.assign(h.serverID, runner("fc-1"))
	h.eventually("the error delivered", func() bool { return h.reportedError("fc-1") != "" })
	assert.LessOrEqual(t, len(h.f.requests(agentapi.PathAssignments))-start, 5, "the proxy's answers are retried with backoff, not at once")
}

func TestALaunchStoppedBeforeItStartsDoesntBoot(t *testing.T) {
	a := newTestAgent(t, newFakeController(t), "a1")
	l := &fakeLauncher{vms: map[string]*fakeVM{}, fail: map[string]error{}}
	r := a.newRuntime(&Session{}, l, &fakeHost{})
	v := &vm{spec: VMSpec{Name: "fc-1", JITConfig: "secret"}, state: agentapi.VMPreparing, started: true, wantStopped: true, cancelLaunch: func() {}}
	r.vms["fc-1"] = v
	r.launches <- struct{}{}
	r.microVMs.Add(1)
	r.launch(context.Background(), v)
	assert.Equal(t, agentapi.VMFailed, v.state)
	assert.Equal(t, "stopped before it booted", v.err)
	assert.Empty(t, v.spec.JITConfig)
	assert.Nil(t, l.vm("fc-1"), "never launched")
	assert.Len(t, r.launches, 0, "the launch slot is free")
}

func TestRefusalReasonsAreCleaned(t *testing.T) {
	h := start(t, roomy)
	bad := runner("fc-1")
	bad.Image = testImage + "\x1b[31m" + strings.Repeat("x", 4096)
	bad.MemoryMiB = 1024
	h.f.assign(h.serverID, bad)
	h.reportedAs("fc-1", agentapi.VMRefused)
	h.eventually("the error delivered", func() bool { return h.reportedError("fc-1") != "" })
	e := h.reportedError("fc-1")
	assert.NotContains(t, e, "\x1b")
	assert.LessOrEqual(t, len(e), agentapi.MaxErrorBytes)
}

func TestALaunchThatBootsAsItsCancelledIsStoppedLikeAnyOther(t *testing.T) {
	h := start(t, roomy)
	block := make(chan struct{})
	h.launcher.mu.Lock()
	h.launcher.block = block
	h.launcher.ignoreCancel = true
	h.launcher.mu.Unlock()
	h.f.assign(h.serverID, runner("fc-1"))
	h.reportedAs("fc-1", agentapi.VMBooting)
	h.f.update("fc-1", func(a *agentapi.Assignment) { a.Desired = agentapi.DesiredStopped; a.Phase = agentapi.PhaseStopping })
	time.Sleep(100 * time.Millisecond)
	// The launch ignores the cancellation and boots.
	close(block)
	h.reportedAs("fc-1", agentapi.VMExited)
	assert.Equal(t, agentapi.ExitStopped, h.vmState("fc-1").Exit)
	assert.Equal(t, 1, h.launcher.vm("fc-1").stops)
}

func TestAFailedStopIsTriedAgain(t *testing.T) {
	h := start(t, roomy)
	h.f.assign(h.serverID, runner("fc-1"))
	h.reportedAs("fc-1", agentapi.VMRunning)
	v := h.launcher.vm("fc-1")
	v.mu.Lock()
	v.failStops = 1
	v.mu.Unlock()
	h.f.update("fc-1", func(a *agentapi.Assignment) { a.Desired = agentapi.DesiredStopped; a.Phase = agentapi.PhaseStopping })
	h.reportedAs("fc-1", agentapi.VMExited)
	v.mu.Lock()
	defer v.mu.Unlock()
	assert.Equal(t, 2, v.stops)
}

func TestShutdownTriesAFailedStopAgain(t *testing.T) {
	h := start(t, roomy)
	h.f.assign(h.serverID, runner("fc-1"))
	h.reportedAs("fc-1", agentapi.VMRunning)
	v := h.launcher.vm("fc-1")
	v.mu.Lock()
	v.failStops = 1
	v.mu.Unlock()
	h.cancel()
	select {
	case err := <-h.result:
		require.NoError(t, err)
		h.result <- nil
	case <-time.After(10 * time.Second):
		t.Fatal("the agent didn't stop")
	}
	v.mu.Lock()
	assert.Equal(t, 2, v.stops)
	v.mu.Unlock()
	assert.Equal(t, agentapi.VMExited, h.vmState("fc-1").State)
}
