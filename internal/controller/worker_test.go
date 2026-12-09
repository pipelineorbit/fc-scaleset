package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/google/uuid"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
	"github.com/pipelineorbit/fc-scaleset/internal/pki"
	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
)

// fakeGitHub is GitHub as a worker sees it.
type fakeGitHub struct {
	mu        sync.Mutex
	scaleSets map[string]*scaleset.RunnerScaleSet
	runners   map[string]int // name to ID
	nextID    int
	jitErr    error
	jitBlocks bool // JIT requests wait until their context ends
	// lookupBlocks makes lookups by name wait until their context ends.
	lookupBlocks bool
	// delay is how long every call takes, unless its context ends first.
	delay     time.Duration
	removeErr map[int]error
	// removeBlocks are runner IDs whose removal waits until its context
	// ends.
	removeBlocks map[int]bool
	removed      []int
	lookups      []string
	// lookupErr fails lookups by name, and onLookup runs during each.
	lookupErr error
	onLookup  func()
	sess      *fakeSession
	// opened counts the sessions opened, and openErr fails opening one.
	opened  int
	openErr error
	// onJIT, if set, runs during each JIT config request, and onOpen
	// while a session opens.
	onJIT, onOpen                 func()
	deleteErr                     error
	deletedSets                   []int
	groupErr, scaleSetLookupErr   error
	groupLookups, scaleSetLookups []string
}

func newFakeGitHub() *fakeGitHub {
	return &fakeGitHub{scaleSets: map[string]*scaleset.RunnerScaleSet{}, runners: map[string]int{}, nextID: 100, removeErr: map[int]error{}, removeBlocks: map[int]bool{}}
}

func (g *fakeGitHub) GetRunnerGroupByName(_ context.Context, name string) (*scaleset.RunnerGroup, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.groupLookups = append(g.groupLookups, name)
	if g.groupErr != nil {
		return nil, g.groupErr
	}
	return &scaleset.RunnerGroup{ID: 7, Name: name}, nil
}

func (g *fakeGitHub) GetRunnerScaleSet(_ context.Context, groupID int, name string) (*scaleset.RunnerScaleSet, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.scaleSetLookups = append(g.scaleSetLookups, name)
	if g.scaleSetLookupErr != nil {
		return nil, g.scaleSetLookupErr
	}
	return g.scaleSets[name], nil
}

func (g *fakeGitHub) CreateRunnerScaleSet(_ context.Context, rs *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	cp := *rs
	cp.ID = 42
	g.scaleSets[rs.Name] = &cp
	return &cp, nil
}

func (g *fakeGitHub) UpdateRunnerScaleSet(_ context.Context, id int, rs *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	cp := *rs
	cp.ID = id
	g.scaleSets[rs.Name] = &cp
	return &cp, nil
}

func (g *fakeGitHub) DeleteRunnerScaleSet(ctx context.Context, id int) error {
	if err := g.wait(ctx); err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.deletedSets = append(g.deletedSets, id)
	if g.deleteErr != nil {
		return g.deleteErr
	}
	for name, ss := range g.scaleSets {
		if ss.ID == id {
			delete(g.scaleSets, name)
		}
	}
	return nil
}

func (g *fakeGitHub) GenerateJitRunnerConfig(ctx context.Context, s *scaleset.RunnerScaleSetJitRunnerSetting, _ int) (*scaleset.RunnerScaleSetJitRunnerConfig, error) {
	if err := g.wait(ctx); err != nil {
		return nil, err
	}
	g.mu.Lock()
	block, on := g.jitBlocks, g.onJIT
	g.mu.Unlock()
	if on != nil {
		on()
	}
	if block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.jitErr != nil {
		return nil, g.jitErr
	}
	g.nextID++
	g.runners[s.Name] = g.nextID
	return &scaleset.RunnerScaleSetJitRunnerConfig{Runner: &scaleset.RunnerReference{ID: g.nextID, Name: s.Name}, EncodedJITConfig: "fake-jit-" + s.Name}, nil
}

// wait takes the fake's delay, or fails when ctx ends first.
func (g *fakeGitHub) wait(ctx context.Context) error {
	g.mu.Lock()
	d := g.delay
	g.mu.Unlock()
	if d == 0 {
		return nil
	}
	select {
	case <-time.After(d):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *fakeGitHub) GetRunnerByName(ctx context.Context, name string) (*scaleset.RunnerReference, error) {
	if err := g.wait(ctx); err != nil {
		return nil, err
	}
	g.mu.Lock()
	block := g.lookupBlocks
	g.mu.Unlock()
	if block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	g.mu.Lock()
	on := g.onLookup
	g.mu.Unlock()
	if on != nil {
		on()
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.lookups = append(g.lookups, name)
	if g.lookupErr != nil {
		return nil, g.lookupErr
	}
	if id, ok := g.runners[name]; ok {
		return &scaleset.RunnerReference{ID: id, Name: name}, nil
	}
	return nil, nil
}

func (g *fakeGitHub) RemoveRunner(ctx context.Context, id int64) error {
	if err := g.wait(ctx); err != nil {
		return err
	}
	g.mu.Lock()
	block := g.removeBlocks[int(id)]
	g.mu.Unlock()
	if block {
		<-ctx.Done()
		return ctx.Err()
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.removeErr[int(id)]; err != nil {
		return err
	}
	g.removed = append(g.removed, int(id))
	for name, rid := range g.runners {
		if rid == int(id) {
			delete(g.runners, name)
		}
	}
	return nil
}

func (g *fakeGitHub) SetSystemInfo(scaleset.SystemInfo) {}

func (g *fakeGitHub) openSession(context.Context, int, string) (session, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.opened++
	if g.onOpen != nil {
		g.onOpen()
	}
	if g.openErr != nil {
		return nil, g.openErr
	}
	return g.sess, nil
}

// fakeSession hands the listener the messages a test sends.
type fakeSession struct {
	stats      scaleset.RunnerScaleSetStatistic
	messages   chan *scaleset.RunnerScaleSetMessage
	mu         sync.Mutex
	acquired   []int64
	deleted    []int
	closed     bool
	capacities []int
	// closeBlock, if set, makes Close wait until it's closed.
	closeBlock chan struct{}
}

func newFakeSession(assigned int) *fakeSession {
	return &fakeSession{stats: scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: assigned}, messages: make(chan *scaleset.RunnerScaleSetMessage)}
}

func (s *fakeSession) GetMessage(ctx context.Context, _, capacity int) (*scaleset.RunnerScaleSetMessage, error) {
	s.mu.Lock()
	s.capacities = append(s.capacities, capacity)
	s.mu.Unlock()
	select {
	case m := <-s.messages:
		return m, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *fakeSession) DeleteMessage(_ context.Context, id int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleted = append(s.deleted, id)
	return nil
}

func (s *fakeSession) AcquireJobs(_ context.Context, ids []int64) ([]int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.acquired = append(s.acquired, ids...)
	return ids, nil
}

func (s *fakeSession) Session() scaleset.RunnerScaleSetSession {
	stats := s.stats
	return scaleset.RunnerScaleSetSession{SessionID: uuid.New(), Statistics: &stats}
}

func (s *fakeSession) Close(context.Context) error {
	if s.closeBlock != nil {
		<-s.closeBlock
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}

// workerHarness is a worker on a temporary store, with the agent server it
// shares the JIT cache and notifier with.
type workerHarness struct {
	*harness
	gh  *fakeGitHub
	w   *worker
	now time.Time
}

func newWorkerHarness(t *testing.T, mutate func(*ScaleSetConfig)) *workerHarness {
	h := &workerHarness{harness: newHarness(t), gh: newFakeGitHub(), now: time.Now()}
	idle, lifetime := Duration(10*time.Minute), Duration(6*time.Hour)
	cfg := ScaleSetConfig{
		Name: "linux", URL: "https://github.com/acme", MaxRunners: 5,
		RunnerShape: RunnerShape{Image: repo + ":latest", VCPUs: 2, MemoryMiB: 4096, DiskGiB: 20, IdleTimeout: &idle, MaxRunnerLifetime: &lifetime},
	}
	if mutate != nil {
		mutate(&cfg)
	}
	raw, _ := json.Marshal(cfg)
	h.tx(func(q *db.Queries, _ int64) error {
		return q.UpsertScaleSet(context.Background(), db.UpsertScaleSetParams{Name: cfg.Name, Config: string(raw), Now: 1})
	})
	h.w = newWorker(cfg, h.gh, "ca-pem", workerDeps{
		store: h.st, jit: h.srv.jit, notify: h.srv.notify, logger: slog.New(slog.DiscardHandler),
		now: func() time.Time { return h.now }, version: "test", owner: "ctl",
	})
	return h
}

// live gives the worker a session with these statistics, as a running
// listener would.
func (h *workerHarness) live(assigned int) *fakeSession {
	sess := newFakeSession(assigned)
	h.w.mu.Lock()
	h.w.sess, h.w.scaleSetID = sess, 42
	h.w.stats = &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: assigned}
	h.w.mu.Unlock()
	return sess
}

func (h *workerHarness) reconcile() {
	h.t.Helper()
	if err := h.w.reconcile(context.Background()); err != nil {
		h.t.Fatal(err)
	}
}

func (h *workerHarness) phases() map[string]int {
	h.t.Helper()
	runners, err := h.st.Read.ListRunners(context.Background(), "linux")
	if err != nil {
		h.t.Fatal(err)
	}
	out := map[string]int{}
	for _, rn := range runners {
		out[rn.Phase]++
	}
	return out
}

// placeAs puts a pending runner of the scale set on a server, registering.
func (h *workerHarness) registering(a agent, name string) {
	h.t.Helper()
	h.tx(func(q *db.Queries, rev int64) error {
		if err := q.InsertRunner(context.Background(), db.InsertRunnerParams{Name: name, ScaleSet: "linux", VCPUs: 2, MemoryMiB: 4096, DiskGiB: 20, CreatedAt: 1}); err != nil {
			return err
		}
		_, err := q.MarkRegistering(context.Background(), db.MarkRegisteringParams{ServerID: &a.id, ServerName: a.name, Image: repo + "@sha256:1", Now: 1, Revision: rev, Name: name})
		return err
	})
}

func TestWorkerSetsTheScaleSetUpOnGitHub(t *testing.T) {
	h := newWorkerHarness(t, func(c *ScaleSetConfig) { c.Labels = []string{"fc", "linux"}; c.RunnerGroup = "firecracker" })
	id, err := h.w.ensureScaleSet(context.Background())
	if err != nil || id != 42 {
		t.Fatalf("id %d, %v", id, err)
	}
	rs := h.gh.scaleSets["linux"]
	if !rs.RunnerSetting.DisableUpdate || rs.RunnerGroupID != 7 || len(rs.Labels) != 2 || rs.Labels[1].Name != "linux" {
		t.Fatalf("created %+v", rs)
	}
	row, _ := h.st.Read.GetScaleSet(context.Background(), "linux")
	if row.GitHubID != 42 {
		t.Fatalf("github_id %d", row.GitHubID)
	}
	// An existing one with self-updates on has them turned off.
	rs.RunnerSetting.DisableUpdate = false
	if _, err := h.w.ensureScaleSet(context.Background()); err != nil || !h.gh.scaleSets["linux"].RunnerSetting.DisableUpdate {
		t.Fatalf("self-updates left on: %v", err)
	}
}

func TestWorkerScalesUpAndDown(t *testing.T) {
	h := newWorkerHarness(t, func(c *ScaleSetConfig) { c.MinRunners = 1 })
	woke := 0
	h.w.wakeScheduler = func() { woke++ }

	// Without a live listener, nothing changes.
	h.reconcile()
	if len(h.phases()) != 0 {
		t.Fatal("runners added without a listener")
	}
	h.live(3)
	h.reconcile()
	if p := h.phases(); p["pending"] != 4 || woke != 1 {
		t.Fatalf("phases %v, scheduler woken %d times: want min 1 + 3 jobs", p, woke)
	}
	// Capped at maxRunners.
	h.live(10)
	h.reconcile()
	if p := h.phases(); p["pending"] != 5 {
		t.Fatalf("phases %v: want maxRunners", p)
	}
	h.live(0)
	h.reconcile()
	if p := h.phases(); p["pending"] != 1 {
		t.Fatalf("phases %v: want the newest pending cancelled down to min", p)
	}
}

func TestWorkerRemovesIdleRunnersThroughGitHub(t *testing.T) {
	h := newWorkerHarness(t, nil)
	a := h.join("fsn1-01")
	for _, name := range []string{"fc-old", "fc-new", "fc-taken"} {
		h.registering(a, name)
	}
	h.live(0)
	h.reconcile() // registers all three
	ctx := context.Background()
	idleAt := map[string]time.Duration{"fc-old": 20 * time.Minute, "fc-new": time.Minute, "fc-taken": 30 * time.Minute}
	for name, ago := range idleAt {
		h.tx(func(q *db.Queries, rev int64) error {
			_, err := q.MarkIdle(ctx, db.MarkIdleParams{Now: h.now.Add(-ago).UnixMilli(), Revision: rev, Name: name})
			return err
		})
	}
	// fc-taken was just given a job: GitHub refuses.
	h.gh.removeErr[h.gh.runners["fc-taken"]] = fmt.Errorf("refused: %w", scaleset.JobStillRunningError)
	h.reconcile()
	if rn := h.runner("fc-old"); rn.Phase != agentapi.PhaseStopping || rn.EndReason != endScaledDown || rn.Registration != "removed" {
		t.Fatalf("fc-old: %s %q %s", rn.Phase, rn.EndReason, rn.Registration)
	}
	if rn := h.runner("fc-taken"); rn.Phase != agentapi.PhaseIdle {
		t.Fatalf("a runner GitHub refused to remove is %s", rn.Phase)
	}
	if rn := h.runner("fc-new"); rn.Phase != agentapi.PhaseIdle {
		t.Fatalf("a runner idle for a minute was removed: %s", rn.Phase)
	}
}

func TestWorkerRegistersPlacedRunners(t *testing.T) {
	h := newWorkerHarness(t, nil)
	a := h.join("fsn1-01")
	h.registering(a, "fc-0")
	// Not while the listener is down, though it set the scale set up: the
	// runner is dropped, with nothing of it on GitHub.
	h.w.mu.Lock()
	h.w.scaleSetID = 42
	h.w.mu.Unlock()
	h.reconcile()
	if rn := h.runner("fc-0"); rn.Phase == "registering" || rn.Registration != "none" || rn.EndReason != endInterrupted {
		t.Fatalf("without a listener: %s %s %q", rn.Phase, rn.Registration, rn.EndReason)
	}
	if _, ok := h.gh.runners["fc-0"]; ok {
		t.Fatal("registered without a listener")
	}
	h.registering(a, "fc-1")
	h.live(1)
	h.reconcile()
	rn := h.runner("fc-1")
	if rn.Phase != agentapi.PhaseStarting || rn.Registration != "registered" || rn.GitHubRunnerID != int64(h.gh.runners["fc-1"]) || rn.NextLookupAt != nil {
		t.Fatalf("after registering: %+v", rn)
	}
	if rn.StopAt == nil || *rn.StopAt != h.now.Add(6*time.Hour).UnixMilli() {
		t.Fatalf("stop time %v", rn.StopAt)
	}
	if jit, ca := h.srv.jit.get("fc-1"); jit != "fake-jit-fc-1" || ca != "ca-pem" {
		t.Fatalf("JIT cache: %q, %q", jit, ca)
	}
}

func TestAFailedRegistrationIsLookedUpAndRemoved(t *testing.T) {
	h := newWorkerHarness(t, nil)
	a := h.join("fsn1-01")
	h.registering(a, "fc-1")
	h.live(1)
	// The request reached GitHub, but its answer was lost.
	h.gh.jitErr = context.DeadlineExceeded
	h.gh.runners["fc-1"] = 555
	h.reconcile()
	rn := h.runner("fc-1")
	if rn.Phase != agentapi.PhaseStopping || rn.EndReason != endRegistrationFailed || rn.Registration != "unknown" || rn.VMGoneAt == nil {
		t.Fatalf("after a failed request: %s %q %s", rn.Phase, rn.EndReason, rn.Registration)
	}
	// Looked up a minute later, found, and removed.
	h.now = h.now.Add(time.Minute)
	h.reconcile()
	if rn := h.runner("fc-1"); rn.Phase != agentapi.PhaseTerminated || rn.Registration != "removed" || !slices.Contains(h.gh.removed, 555) {
		t.Fatalf("after the lookup: %s %s, removed %v", rn.Phase, rn.Registration, h.gh.removed)
	}
}

func TestAnUnknownRegistrationThatNeverAppearsIsGivenUp(t *testing.T) {
	h := newWorkerHarness(t, nil)
	a := h.join("fsn1-01")
	h.registering(a, "fc-1")
	h.live(1)
	h.gh.jitErr = errors.New("502")
	h.reconcile()
	for _, after := range []time.Duration{time.Minute, time.Minute, 9 * time.Minute} {
		if rn := h.runner("fc-1"); rn.Phase == agentapi.PhaseTerminated {
			t.Fatal("given up before three lookups")
		}
		h.now = h.now.Add(after)
		h.reconcile()
	}
	if rn := h.runner("fc-1"); rn.Phase != agentapi.PhaseTerminated || len(h.gh.lookups) != 3 {
		t.Fatalf("%s after %d lookups", rn.Phase, len(h.gh.lookups))
	}
}

func TestWorkerRecordsJobMessages(t *testing.T) {
	h := newWorkerHarness(t, nil)
	a := h.join("fsn1-01")
	for _, name := range []string{"fc-1", "fc-2"} {
		h.registering(a, name)
	}
	sess := h.live(2)
	h.reconcile()
	base := func(id int64) scaleset.JobMessageBase {
		return scaleset.JobMessageBase{RunnerRequestID: id, OwnerName: "acme", RepositoryName: "app", WorkflowRunID: 9, JobDisplayName: "build", QueueTime: h.now}
	}
	msg := &scaleset.RunnerScaleSetMessage{
		MessageID:            1,
		Statistics:           &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 3},
		JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: base(3)}},
		JobStartedMessages:   []*scaleset.JobStarted{{RunnerName: "fc-1", JobMessageBase: base(1)}},
		JobCompletedMessages: []*scaleset.JobCompleted{{RunnerName: "fc-2", Result: "succeeded", JobMessageBase: base(2)}},
	}
	for range 2 { // a redelivery changes nothing
		if err := h.w.Scale(context.Background(), msg); err != nil {
			t.Fatal(err)
		}
	}
	if rn := h.runner("fc-1"); rn.Phase != agentapi.PhaseBusy {
		t.Fatalf("fc-1 is %s after JobStarted", rn.Phase)
	}
	rn := h.runner("fc-2")
	if rn.Phase != agentapi.PhaseStopping || rn.Registration != "removed" || rn.EndReason != endCompleted || rn.Desired != agentapi.DesiredRunning || *rn.StopAt > h.now.Add(completedGrace).UnixMilli() {
		t.Fatalf("fc-2 after JobCompleted: %+v", rn)
	}
	if h.srv.jit.size() != 0 {
		t.Fatal("JIT configs were kept for runners past starting")
	}
	if !slices.Equal(sess.acquired, []int64{3, 3}) {
		t.Fatalf("acquired %v", sess.acquired)
	}
	job, err := h.st.Read.GetJob(context.Background(), db.GetJobParams{ScaleSet: "linux", RunnerRequestID: 2})
	if err != nil || job.Result != "succeeded" || job.RunnerName != "fc-2" || job.Repository != "acme/app" || job.RunURL != "https://github.com/acme/app/actions/runs/9" {
		t.Fatalf("job: %+v, %v", job, err)
	}
	if !h.w.listening() || h.w.stats.TotalAssignedJobs != 3 {
		t.Fatal("the message's statistics weren't kept")
	}
}

func TestAJobMessageSettlesAnExit(t *testing.T) {
	h := newWorkerHarness(t, nil)
	a := h.join("fsn1-01")
	r := h.reporter(a)
	h.registering(a, "fc-1")
	h.live(1)
	h.reconcile()
	r.send(vm("fc-1", agentapi.VMExited))
	if rn := h.runner("fc-1"); rn.EndReason != endExited {
		t.Fatalf("ended %q", rn.EndReason)
	}
	// A short job's JobCompleted after its guest exited.
	h.srv.now = func() time.Time { return h.now }
	if err := h.w.Scale(context.Background(), &scaleset.RunnerScaleSetMessage{
		JobCompletedMessages: []*scaleset.JobCompleted{{RunnerName: "fc-1", JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 1}}},
	}); err != nil {
		t.Fatal(err)
	}
	if rn := h.runner("fc-1"); rn.EndReason != endCompleted {
		t.Fatalf("ended %q after its job message", rn.EndReason)
	}
}

func TestWorkerCleansUpAndTimesOut(t *testing.T) {
	h := newWorkerHarness(t, nil)
	a := h.join("fsn1-01")
	r := h.reporter(a)
	for _, name := range []string{"fc-exited", "fc-slow"} {
		h.registering(a, name)
	}
	h.live(2)
	h.reconcile()
	// fc-exited's microVM is gone with its registration still on GitHub.
	r.send(vm("fc-exited", agentapi.VMExited), vm("fc-slow", agentapi.VMBooting))
	exitedID := h.gh.runners["fc-exited"]
	h.reconcile()
	if rn := h.runner("fc-exited"); rn.Phase != agentapi.PhaseTerminated || !slices.Contains(h.gh.removed, exitedID) {
		t.Fatalf("fc-exited: %s, removed %v", rn.Phase, h.gh.removed)
	}
	// fc-slow never listened: after 5 minutes it's removed, GitHub first.
	h.now = h.now.Add(bootTimeout)
	h.reconcile()
	if rn := h.runner("fc-slow"); rn.Phase != agentapi.PhaseStopping || rn.EndReason != endBootTimeout || rn.Desired != agentapi.DesiredStopped {
		t.Fatalf("fc-slow: %s %q", rn.Phase, rn.EndReason)
	}
}

func TestWorkerEndsRequestsTheControllerStoppedMidway(t *testing.T) {
	h := newWorkerHarness(t, nil)
	a := h.join("fsn1-01")
	h.registering(a, "fc-1")
	h.tx(func(q *db.Queries, _ int64) error {
		_, err := q.MarkRegistrationRequested(context.Background(), db.MarkRegistrationRequestedParams{NextLookupAt: h.now.UnixMilli(), Name: "fc-1"})
		return err
	})
	h.live(1)
	h.reconcile()
	if rn := h.runner("fc-1"); rn.Phase != agentapi.PhaseStopping || rn.EndReason != endInterrupted || rn.Registration != "unknown" {
		t.Fatalf("after recovering: %s %q %s", rn.Phase, rn.EndReason, rn.Registration)
	}
	if len(h.gh.runners) != 0 {
		t.Fatal("the JIT config was requested again")
	}
}

func TestARunnerWhoseRegistrationCouldntBePublishedEnds(t *testing.T) {
	h := newWorkerHarness(t, nil)
	a := h.join("fsn1-01")
	h.registering(a, "fc-1")
	h.live(1)
	h.w.failPublish = func() error { return errors.New("the disk is full") }
	if err := h.w.reconcile(context.Background()); err == nil {
		t.Fatal("the failed write wasn't reported")
	}
	id := h.gh.runners["fc-1"]
	h.w.failPublish = nil
	h.reconcile()
	if rn := h.runner("fc-1"); rn.Phase != agentapi.PhaseStopping || rn.EndReason != endInterrupted || rn.VMGoneAt == nil {
		t.Fatalf("a runner stranded registering: %s %q", rn.Phase, rn.EndReason)
	}
	// Its registration is looked up and removed later.
	h.now = h.now.Add(time.Minute)
	h.reconcile()
	if rn := h.runner("fc-1"); rn.Phase != agentapi.PhaseTerminated || !slices.Contains(h.gh.removed, id) {
		t.Fatalf("%s, removed %v", rn.Phase, h.gh.removed)
	}
}

func TestWorkerListens(t *testing.T) {
	h := newWorkerHarness(t, nil)
	h.gh.sess = newFakeSession(2)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.w.listenOnce(ctx) }()
	h.gh.sess.messages <- &scaleset.RunnerScaleSetMessage{MessageID: 5, Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 4}}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		h.gh.sess.mu.Lock()
		deleted := slices.Contains(h.gh.sess.deleted, 5)
		h.gh.sess.mu.Unlock()
		if deleted {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !h.w.listening() {
		t.Fatal("not listening while the session is open")
	}
	h.w.mu.Lock()
	assigned := h.w.stats.TotalAssignedJobs
	h.w.mu.Unlock()
	if assigned != 4 {
		t.Fatalf("statistics %d, want the message's", assigned)
	}
	cancel()
	<-done
	if h.w.listening() || !h.gh.sess.closed {
		t.Fatal("still listening, or the session wasn't closed, after the listener stopped")
	}
}

func TestNewGitHubClient(t *testing.T) {
	dir := t.TempDir()
	token := filepath.Join(dir, "token")
	if err := os.WriteFile(token, []byte("ghp_notarealtoken\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ca, err := pki.NewCA("ghes CA", time.Now(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	caFile := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(caFile, ca.CertPEM(), 0o644); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.DiscardHandler)
	_, caCerts, err := newGitHubClient(GitHubConfig{Name: "ghes", TokenFile: token, CAFile: caFile}, "https://ghes.example.com/acme", "test", logger)
	if err != nil || caCerts != string(ca.CertPEM()) {
		t.Fatalf("caCerts %q, %v", caCerts, err)
	}
	_, _, err = newGitHubClient(GitHubConfig{Name: "ghes", TokenFile: filepath.Join(dir, "/ghp_secret")}, "https://github.com/acme", "test", logger)
	if err == nil || strings.Contains(err.Error(), "ghp_secret") {
		t.Fatalf("a missing token file: %v", err)
	}
}

func TestWorkerEndsAnIdleRunnerKeptPastItsStopTime(t *testing.T) {
	h := newWorkerHarness(t, nil)
	a := h.join("fsn1-01")
	h.registering(a, "fc-1")
	h.live(1)
	h.reconcile()
	h.tx(func(q *db.Queries, rev int64) error {
		_, err := q.MarkIdle(context.Background(), db.MarkIdleParams{Now: h.now.UnixMilli(), Revision: rev, Name: "fc-1"})
		return err
	})
	h.now = h.now.Add(6*time.Hour + overrunGrace - time.Second)
	h.reconcile()
	if rn := h.runner("fc-1"); rn.Phase != agentapi.PhaseIdle {
		t.Fatalf("ended %s before the grace ran out", rn.Phase)
	}
	h.now = h.now.Add(time.Second)
	h.reconcile()
	if rn := h.runner("fc-1"); rn.Phase != agentapi.PhaseStopping || rn.EndReason != endLifetime {
		t.Fatalf("%s %q", rn.Phase, rn.EndReason)
	}
}

func TestARegistrationThatUsesUpTheBudgetStillEnds(t *testing.T) {
	h := newWorkerHarness(t, nil)
	h.w.passBudget = 60 * time.Millisecond
	a := h.join("fsn1-01")
	h.registering(a, "fc-1")
	h.live(1)
	h.gh.jitBlocks = true
	h.w.reconcile(context.Background())
	if rn := h.runner("fc-1"); rn.Phase != agentapi.PhaseStopping || rn.EndReason != endRegistrationFailed || rn.Registration != "unknown" {
		t.Fatalf("after a request that ran out of time: %s %q %s", rn.Phase, rn.EndReason, rn.Registration)
	}
}

func TestARegistrationBacklogDoesntStarveCleanUp(t *testing.T) {
	h := newWorkerHarness(t, nil)
	h.w.passBudget = 90 * time.Millisecond
	a := h.join("fsn1-01")
	r := h.reporter(a)
	h.registering(a, "fc-done")
	h.live(1)
	h.reconcile()
	r.send(vm("fc-done", agentapi.VMExited))
	// A backlog of registrations GitHub is slow to answer.
	for _, name := range []string{"fc-1", "fc-2", "fc-3"} {
		h.registering(a, name)
	}
	h.gh.jitBlocks = true
	for range 4 {
		h.w.reconcile(context.Background())
	}
	if rn := h.runner("fc-done"); rn.Phase != agentapi.PhaseTerminated {
		t.Fatalf("clean-up starved behind registrations: fc-done is %s", rn.Phase)
	}
}

// blockingSession never answers anything but the long poll.
type blockingSession struct{ *fakeSession }

func (blockingSession) DeleteMessage(ctx context.Context, _ int) error {
	<-ctx.Done()
	return ctx.Err()
}

func (blockingSession) Close(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestSessionCallsOtherThanTheLongPollAreBounded(t *testing.T) {
	b := boundedSession{session: blockingSession{newFakeSession(0)}, timeout: 20 * time.Millisecond}
	start := time.Now()
	if err := b.DeleteMessage(context.WithoutCancel(context.Background()), 1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("DeleteMessage: %v", err)
	}
	if err := b.Close(context.Background()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Close: %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("unbounded")
	}
}

func TestARemovalThatKeepsFailingDoesntBlockTheOthers(t *testing.T) {
	h := newWorkerHarness(t, nil)
	h.w.passBudget = 90 * time.Millisecond
	a := h.join("fsn1-01")
	r := h.reporter(a)
	for _, name := range []string{"fc-1", "fc-2"} {
		h.registering(a, name)
	}
	h.live(2)
	h.reconcile()
	r.send(vm("fc-1", agentapi.VMExited), vm("fc-2", agentapi.VMExited))
	// Removing fc-1's registration never answers.
	h.gh.mu.Lock()
	h.gh.removeBlocks[h.gh.runners["fc-1"]] = true
	h.gh.mu.Unlock()
	for range 4 {
		h.w.reconcile(context.Background())
	}
	if rn := h.runner("fc-2"); rn.Phase != agentapi.PhaseTerminated {
		t.Fatalf("fc-2 is %s behind a removal that never answers", rn.Phase)
	}
}

func TestDifferentLabelsOnGitHubAreReported(t *testing.T) {
	h := newWorkerHarness(t, func(c *ScaleSetConfig) { c.Labels = []string{"linux"} })
	h.gh.scaleSets["linux"] = &scaleset.RunnerScaleSet{ID: 42, Name: "linux", Labels: []scaleset.Label{{Name: "old"}}, RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true}}
	if _, err := h.w.ensureScaleSet(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	row, _ := h.st.Read.GetScaleSet(context.Background(), "linux")
	var st workerStatus
	if err := json.Unmarshal([]byte(row.Status), &st); err != nil || !slices.Equal(st.LabelsOnGitHub, []string{"old"}) {
		t.Fatalf("status %s, %v", row.Status, err)
	}
}

func TestWorkerStopsABusyRunnerKeptPastItsStopTime(t *testing.T) {
	h := newWorkerHarness(t, nil)
	a := h.join("fsn1-01")
	h.registering(a, "fc-1")
	h.live(1)
	h.reconcile()
	h.tx(func(q *db.Queries, rev int64) error {
		_, err := q.MarkBusy(context.Background(), db.MarkBusyParams{Now: h.now.UnixMilli(), Revision: rev, Name: "fc-1"})
		return err
	})
	h.now = h.now.Add(6*time.Hour + overrunGrace)
	h.reconcile()
	if rn := h.runner("fc-1"); rn.Phase != agentapi.PhaseStopping || rn.EndReason != endLifetime || rn.Desired != agentapi.DesiredStopped {
		t.Fatalf("%s %q desired %s", rn.Phase, rn.EndReason, rn.Desired)
	}
}

func TestTheSessionEndsOnlyAfterARunnerBeingPublished(t *testing.T) {
	h := newWorkerHarness(t, nil)
	a := h.join("fsn1-01")
	h.registering(a, "fc-1")
	h.live(1)
	ended := make(chan struct{})
	h.w.failPublish = func() error {
		h.w.failPublish = nil
		// The listener stops while the runner is being published.
		go func() {
			h.w.endSession()
			close(ended)
		}()
		select {
		case <-ended:
			t.Error("the session ended while a runner was being published")
		case <-time.After(100 * time.Millisecond):
		}
		return nil
	}
	h.reconcile()
	<-ended
	if rn := h.runner("fc-1"); rn.Phase != agentapi.PhaseStarting {
		t.Fatalf("fc-1 is %s", rn.Phase)
	}
	if h.w.listening() {
		t.Fatal("still listening after the session ended")
	}
}

func TestALookupBacklogDoesntStarveCleanUp(t *testing.T) {
	h := newWorkerHarness(t, nil)
	h.w.passBudget = 120 * time.Millisecond
	a := h.join("fsn1-01")
	r := h.reporter(a)
	for _, name := range []string{"fc-lost-1", "fc-lost-2", "fc-done"} {
		h.registering(a, name)
	}
	h.live(3)
	// Two requests whose answers were lost, and one that worked.
	h.gh.jitErr = errors.New("502")
	h.w.register(context.Background(), context.Background(), []db.Runner{h.runner("fc-lost-1"), h.runner("fc-lost-2")})
	h.gh.jitErr = nil
	h.reconcile()
	r.send(vm("fc-done", agentapi.VMExited))
	h.gh.mu.Lock()
	h.gh.lookupBlocks = true
	h.gh.mu.Unlock()
	h.now = h.now.Add(time.Minute)
	for range 4 {
		h.w.reconcile(context.Background())
	}
	if rn := h.runner("fc-done"); rn.Phase != agentapi.PhaseTerminated {
		t.Fatalf("clean-up starved behind lookups: fc-done is %s", rn.Phase)
	}
}

func TestEveryKindOfGitHubWorkProgressesWhenGitHubIsSlow(t *testing.T) {
	h := newWorkerHarness(t, nil)
	a := h.join("fsn1-01")
	r := h.reporter(a)
	for _, name := range []string{"fc-boot", "fc-exited", "fc-lost"} {
		h.registering(a, name)
	}
	h.live(0)
	h.reconcile()
	// fc-lost's registration was out of sight: as if its answer was lost.
	h.tx(func(q *db.Queries, rev int64) error {
		_, err := q.StopRunner(context.Background(), db.StopRunnerParams{EndReason: "test", Now: 1, Revision: rev, Name: "fc-lost"})
		return err
	})
	h.tx(func(q *db.Queries, _ int64) error {
		ctx := context.Background()
		if _, err := q.MarkVMGone(ctx, db.MarkVMGoneParams{Now: 1, Name: "fc-lost"}); err != nil {
			return err
		}
		at := h.now.UnixMilli()
		return q.ScheduleLookup(ctx, db.ScheduleLookupParams{NextLookupAt: &at, Name: "fc-lost"})
	})
	r.send(vm("fc-exited", agentapi.VMExited), vm("fc-boot", agentapi.VMBooting))
	h.registering(a, "fc-reg")
	h.now = h.now.Add(bootTimeout)

	// Every call takes longer than a quarter of the pass's budget.
	h.w.passBudget = 120 * time.Millisecond
	h.gh.mu.Lock()
	h.gh.delay = 45 * time.Millisecond
	h.gh.mu.Unlock()
	for range 4 {
		h.w.reconcile(context.Background())
	}
	for name, want := range map[string]string{
		"fc-reg":    agentapi.PhaseStarting,   // registered
		"fc-boot":   agentapi.PhaseStopping,   // removed after its boot timeout
		"fc-lost":   agentapi.PhaseTerminated, // looked up
		"fc-exited": agentapi.PhaseTerminated, // cleaned up
	} {
		if rn := h.runner(name); rn.Phase != want {
			t.Errorf("%s is %s, want %s", name, rn.Phase, want)
		}
	}
}

func TestWorkerStopsACompletedRunnerKeptPastItsStopTime(t *testing.T) {
	h := newWorkerHarness(t, nil)
	a := h.join("fsn1-01")
	h.registering(a, "fc-1")
	h.live(1)
	h.reconcile()
	if err := h.w.Scale(context.Background(), &scaleset.RunnerScaleSetMessage{
		JobCompletedMessages: []*scaleset.JobCompleted{{RunnerName: "fc-1", JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 1}}},
	}); err != nil {
		t.Fatal(err)
	}
	h.now = h.now.Add(completedGrace + overrunGrace - time.Second)
	h.reconcile()
	if rn := h.runner("fc-1"); rn.Desired != agentapi.DesiredRunning {
		t.Fatal("stopped before the grace ran out")
	}
	h.now = h.now.Add(time.Second)
	h.reconcile()
	if rn := h.runner("fc-1"); rn.Phase != agentapi.PhaseStopping || rn.Desired != agentapi.DesiredStopped || rn.EndReason != endCompleted {
		t.Fatalf("%s desired %s, ended %q", rn.Phase, rn.Desired, rn.EndReason)
	}
}

func TestAMixedBacklogStillCleansUpHealthyRunners(t *testing.T) {
	h := newWorkerHarness(t, nil)
	a := h.join("fsn1-01")
	r := h.reporter(a)
	// In this order: removals and clean-ups that never answer around a
	// healthy one.
	names := []string{"fc-1-boot", "fc-2-ok", "fc-3-boot", "fc-4-blocked"}
	for _, name := range names {
		h.registering(a, name)
	}
	h.live(0)
	h.reconcile()
	r.send(vm("fc-1-boot", agentapi.VMBooting), vm("fc-2-ok", agentapi.VMExited), vm("fc-3-boot", agentapi.VMBooting), vm("fc-4-blocked", agentapi.VMExited))
	h.now = h.now.Add(bootTimeout)
	h.gh.mu.Lock()
	for _, name := range []string{"fc-1-boot", "fc-3-boot", "fc-4-blocked"} {
		h.gh.removeBlocks[h.gh.runners[name]] = true
	}
	h.gh.mu.Unlock()
	h.w.passBudget = 60 * time.Millisecond
	for range 8 {
		h.w.reconcile(context.Background())
	}
	if rn := h.runner("fc-2-ok"); rn.Phase != agentapi.PhaseTerminated {
		t.Fatalf("fc-2-ok is %s behind removals that never answer", rn.Phase)
	}
}

func TestAFoundRegistrationIsRemovedLaterWithoutAnotherLookup(t *testing.T) {
	h := newWorkerHarness(t, nil)
	a := h.join("fsn1-01")
	h.registering(a, "fc-lost")
	h.live(1)
	h.gh.jitErr = errors.New("the answer was lost")
	h.reconcile()
	h.gh.mu.Lock()
	h.gh.jitErr = nil
	h.gh.runners["fc-lost"] = 555
	// A lookup and a removal don't both fit in one pass's budget.
	h.gh.delay = 45 * time.Millisecond
	h.gh.mu.Unlock()
	h.w.passBudget = 60 * time.Millisecond
	h.now = h.now.Add(time.Minute)
	for range 6 {
		h.w.reconcile(context.Background())
	}
	if rn := h.runner("fc-lost"); rn.Phase != agentapi.PhaseTerminated || !slices.Contains(h.gh.removed, 555) {
		t.Fatalf("fc-lost is %s, removed %v, after %d lookups", rn.Phase, h.gh.removed, len(h.gh.lookups))
	}
	if n := len(h.gh.lookups); n != 1 {
		t.Fatalf("looked up %d times", n)
	}
}

func TestTimeoutsAndScaleDownDontGoBelowTheMinimum(t *testing.T) {
	h := newWorkerHarness(t, func(c *ScaleSetConfig) { c.MinRunners = 1 })
	a := h.join("fsn1-01")
	ctx := context.Background()
	idle := func(name string, at time.Time) {
		h.tx(func(q *db.Queries, rev int64) error {
			_, err := q.MarkIdle(ctx, db.MarkIdleParams{Now: at.UnixMilli(), Revision: rev, Name: name})
			return err
		})
	}
	// fc-overrun's stop time and grace run out at later. Both runners are
	// idle long enough for scale-down by then, fc-spare longer, so
	// scale-down would pick it in the same pass that removes fc-overrun.
	later := h.now.Add(6*time.Hour + overrunGrace)
	h.registering(a, "fc-overrun")
	h.live(0)
	h.reconcile()
	idle("fc-overrun", later.Add(-30*time.Minute))
	h.now = later.Add(-10 * time.Minute)
	h.registering(a, "fc-spare")
	h.live(1)
	h.reconcile()
	idle("fc-spare", later.Add(-time.Hour))
	h.now = later
	h.live(0)
	h.reconcile()
	if rn := h.runner("fc-overrun"); rn.Phase != agentapi.PhaseStopping || rn.EndReason != endLifetime {
		t.Fatalf("fc-overrun: %s %q", rn.Phase, rn.EndReason)
	}
	if rn := h.runner("fc-spare"); rn.Phase != agentapi.PhaseIdle {
		t.Fatalf("fc-spare was removed too, leaving fewer than minRunners: %s %q", rn.Phase, rn.EndReason)
	}
}

func TestAFailedTimeoutRemovalDoesntAddARunnerBeyondTheMaximum(t *testing.T) {
	h := newWorkerHarness(t, func(c *ScaleSetConfig) { c.MinRunners, c.MaxRunners = 1, 1 })
	a := h.join("fsn1-01")
	h.registering(a, "fc-slow")
	h.live(0)
	h.reconcile()
	// It never listened, and GitHub refuses to remove it: it took a job.
	h.gh.removeErr[h.gh.runners["fc-slow"]] = fmt.Errorf("refused: %w", scaleset.JobStillRunningError)
	h.now = h.now.Add(bootTimeout)
	h.reconcile()
	if p := h.phases(); p["pending"] != 0 || p[agentapi.PhaseStarting] != 1 {
		t.Fatalf("phases %v: a replacement was added while the timed-out runner stayed", p)
	}
}

func TestAScalingDecisionNeverMixesOldPhasesWithNewCounts(t *testing.T) {
	h := newWorkerHarness(t, func(c *ScaleSetConfig) { c.MinRunners = 1 })
	a := h.join("fsn1-01")
	ctx := context.Background()
	for _, name := range []string{"fc-busy", "fc-idle"} {
		h.registering(a, name)
	}
	h.live(1)
	h.reconcile()
	h.tx(func(q *db.Queries, rev int64) error {
		if _, err := q.MarkBusy(ctx, db.MarkBusyParams{Now: h.now.UnixMilli(), Revision: rev, Name: "fc-busy"}); err != nil {
			return err
		}
		_, err := q.MarkIdle(ctx, db.MarkIdleParams{Now: h.now.Add(-time.Hour).UnixMilli(), Revision: rev, Name: "fc-idle"})
		return err
	})
	// fc-busy's job completes, with statistics saying no job is assigned,
	// right after a pass has read the runners.
	done := make(chan error, 1)
	h.w.afterSnapshot = func() {
		h.w.afterSnapshot = nil
		go func() {
			done <- h.w.Scale(ctx, &scaleset.RunnerScaleSetMessage{
				MessageID:            2,
				Statistics:           &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 0},
				JobCompletedMessages: []*scaleset.JobCompleted{{RunnerName: "fc-busy", JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 1}}},
			})
		}()
		time.Sleep(100 * time.Millisecond)
	}
	h.reconcile()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if rn := h.runner("fc-idle"); rn.Phase != agentapi.PhaseIdle {
		t.Fatalf("fc-idle was removed by old phases with new counts, leaving no runner: %s %q", rn.Phase, rn.EndReason)
	}
}

func TestAMessageThatFailsToRecordLeavesTheStatisticsAlone(t *testing.T) {
	h := newWorkerHarness(t, nil)
	h.live(3)
	h.w.failRecord = func() error { return errors.New("the disk is full") }
	err := h.w.Scale(context.Background(), &scaleset.RunnerScaleSetMessage{
		MessageID:            2,
		Statistics:           &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 0},
		JobCompletedMessages: []*scaleset.JobCompleted{{RunnerName: "fc-1", JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 1}}},
	})
	if err == nil {
		t.Fatal("the failed message was acknowledged")
	}
	h.w.mu.Lock()
	assigned := h.w.stats.TotalAssignedJobs
	h.w.mu.Unlock()
	if assigned != 3 {
		t.Fatalf("the failed message's statistics were kept: %d assigned jobs", assigned)
	}
}

func TestTheSessionEndsOnlyAfterScalingWrites(t *testing.T) {
	h := newWorkerHarness(t, nil)
	h.live(2)
	ended := make(chan struct{})
	h.w.afterScaleCheck = func() {
		h.w.afterScaleCheck = nil
		// The listener stops while scaling decides.
		go func() {
			h.w.endSession()
			close(ended)
		}()
		select {
		case <-ended:
			t.Error("the session ended between scaling's check and its writes")
		case <-time.After(100 * time.Millisecond):
		}
	}
	h.reconcile()
	<-ended
	if p := h.phases(); p["pending"] != 2 {
		t.Fatalf("phases %v", p)
	}
}

func TestAnInactiveScaleSetEmpties(t *testing.T) {
	for _, removed := range []bool{false, true} {
		t.Run(fmt.Sprintf("removed=%t", removed), func(t *testing.T) {
			testInactiveScaleSetEmpties(t, removed)
		})
	}
}

func testInactiveScaleSetEmpties(t *testing.T, removed bool) {
	h := newWorkerHarness(t, nil)
	h.w.breakers = newBreakers(slog.New(slog.DiscardHandler), func() time.Time { return h.now })
	a := h.join("fsn1-01")
	for _, name := range []string{"fc-idle", "fc-taken", "fc-busy", "fc-exited"} {
		h.registering(a, name)
	}
	h.live(4)
	h.reconcile() // registers all four
	ctx := context.Background()
	now := h.now.UnixMilli()
	h.tx(func(q *db.Queries, rev int64) error {
		for _, name := range []string{"fc-idle", "fc-taken", "fc-busy"} {
			if _, err := q.MarkIdle(ctx, db.MarkIdleParams{Now: now, Revision: rev, Name: name}); err != nil {
				return err
			}
		}
		if _, err := q.MarkBusy(ctx, db.MarkBusyParams{Now: now, Revision: rev, Name: "fc-busy"}); err != nil {
			return err
		}
		// It took a job as the scale set was paused, so no message says so.
		if _, err := q.StopRunner(ctx, db.StopRunnerParams{EndReason: endExited, Now: now, Revision: rev, Name: "fc-exited"}); err != nil {
			return err
		}
		return q.InsertRunner(ctx, db.InsertRunnerParams{Name: "fc-pending", ScaleSet: "linux", VCPUs: 2, MemoryMiB: 4096, DiskGiB: 20, CreatedAt: now})
	})
	// fc-taken was just given a job: GitHub refuses.
	h.gh.removeErr[h.gh.runners["fc-taken"]] = fmt.Errorf("refused: %w", scaleset.JobStillRunningError)
	reason := endPaused
	if removed {
		h.w.removed = true
		reason = endRemoved
	} else {
		setPaused(t, h, true)
	}
	h.reconcile()

	if rn := h.runner("fc-pending"); rn.Phase != agentapi.PhaseTerminated || rn.EndReason != reason {
		t.Fatalf("fc-pending: %s %q", rn.Phase, rn.EndReason)
	}
	if rn := h.runner("fc-idle"); rn.Phase != agentapi.PhaseStopping || rn.EndReason != reason || rn.Registration != "removed" {
		t.Fatalf("fc-idle: %s %q %s", rn.Phase, rn.EndReason, rn.Registration)
	}
	if rn := h.runner("fc-taken"); rn.Phase != agentapi.PhaseIdle {
		t.Fatalf("a runner GitHub refused to remove is %s", rn.Phase)
	}
	if rn := h.runner("fc-busy"); rn.Phase != agentapi.PhaseBusy {
		t.Fatalf("a busy runner is %s", rn.Phase)
	}
	if rn := h.runner("fc-exited"); rn.EndReason != endCompleted {
		t.Fatalf("an exit while paused ended as %q", rn.EndReason)
	}
	h.w.breakers.mu.Lock()
	_, settled := h.w.breakers.settled["fc-exited"]
	h.w.breakers.mu.Unlock()
	if !settled {
		t.Fatal("the breakers weren't told the exit was a short job")
	}
	if p := h.phases(); p["pending"] != 0 || p["registering"] != 0 {
		t.Fatalf("runners added while paused: %v", p)
	}
}

func TestPausingWaitsForScalingWrites(t *testing.T) {
	h := newWorkerHarness(t, nil)
	h.live(2)
	paused := make(chan struct{})
	h.w.afterScaleCheck = func() {
		h.w.afterScaleCheck = nil
		go func() {
			setPaused(t, h, true)
			close(paused)
		}()
		select {
		case <-paused:
			t.Error("pausing didn't wait for scaling's writes")
		case <-time.After(100 * time.Millisecond):
		}
	}
	h.reconcile()
	<-paused
	// Added before the pause, and cancelled by it.
	h.reconcile()
	if p := h.phases(); p["pending"] != 0 {
		t.Fatalf("phases %v", p)
	}
}

func TestARunnerRegisteredAfterAPauseIsntPublished(t *testing.T) {
	h := newWorkerHarness(t, nil)
	a := h.join("fsn1-01")
	h.registering(a, "fc-1")
	h.live(1)
	h.gh.onJIT = func() {
		h.gh.onJIT = nil
		setPaused(t, h, true)
	}
	h.w.reconcile(context.Background())
	if rn := h.runner("fc-1"); rn.Phase == agentapi.PhaseStarting || rn.Registration != "removed" {
		t.Fatalf("fc-1 is %s, registration %s", rn.Phase, rn.Registration)
	}
}

func TestAPausedSessionStaysOverWhenResumedBeforeItWindsDown(t *testing.T) {
	h := newWorkerHarness(t, nil)
	h.live(1)
	// A listener runs, and takes a while to stop.
	h.w.mu.Lock()
	h.w.stopListener = func() {}
	h.w.mu.Unlock()
	setPaused(t, h, true)
	setPaused(t, h, false)
	if h.w.listening() {
		t.Fatal("the paused session looks live again")
	}
}

func TestAListenerStoppedAsItOpensDoesntPublishItsSession(t *testing.T) {
	h := newWorkerHarness(t, nil)
	logs := &messageLog{}
	h.w.logger = slog.New(logs)
	h.gh.sess = newFakeSession(0)
	ctx, cancel := context.WithCancel(context.Background())
	// Paused as the session opens.
	h.gh.onOpen = cancel
	if err := h.w.listenOnce(ctx); err == nil {
		t.Fatal("no error")
	}
	logs.mu.Lock()
	defer logs.mu.Unlock()
	if slices.Contains(logs.messages, "listening for jobs") {
		t.Fatal("a session opened after the listener was stopped was published")
	}
}
