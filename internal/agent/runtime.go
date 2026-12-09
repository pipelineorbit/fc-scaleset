package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
)

// Intervals of the agent's loops.
const (
	reconcileInterval = 5 * time.Second
	pollWait          = 50 * time.Second
	// emptyControllerWait paces full lists from a controller at revision 0.
	emptyControllerWait = 5 * time.Second
	minReportGap        = time.Second
	// shutdownTimeout bounds stopping every microVM when the agent stops.
	shutdownTimeout = 60 * time.Second
	// lastReportTimeout bounds the last report.
	lastReportTimeout = 5 * time.Second
)

// runtime is one run's loops: it watches the assignments, makes the
// microVMs match them, and reports.
type runtime struct {
	agent    *Agent
	session  *Session
	launcher Launcher
	host     HostView
	logger   *slog.Logger

	// onSpecs gets the Firecracker release and images of every answer,
	// which are always complete.
	onSpecs func(agentapi.FirecrackerSpec, []agentapi.ImageSpec)

	// Tests shorten these.
	emptyWait      time.Duration
	reconcileEvery time.Duration
	pollWait       time.Duration
	minReportGap   time.Duration

	// launches holds a token for each launch in progress.
	launches chan struct{}
	// microVMs counts the goroutines that launch, watch and stop microVMs.
	microVMs sync.WaitGroup

	reconcileWake chan struct{}
	reportWake    chan struct{}

	// mu guards everything below. Reports are read under it, and each
	// assignments answer is applied under it, so a report never claims a
	// revision without the runners that came with it.
	mu sync.Mutex
	// vms is every runner the agent took or refused in this run.
	vms map[string]*vm
	// controller and revision are what the agent has applied: the
	// controller's instance ID and its revision.
	controller string
	revision   int64
	// full makes the next poll ask for every assignment.
	full          bool
	seq           int64
	noDiagnostics bool
	shuttingDown  bool
}

// vm is one runner the agent took or refused.
type vm struct {
	spec      VMSpec
	resources Resources
	state     string
	listening bool
	exit      string
	err       string
	since     time.Time
	// deadline is the stop time on the monotonic clock; zero is none.
	deadline time.Time
	// wantStopped: the controller wants it stopped, or no longer assigns it.
	wantStopped bool
	// started is set once a launch begins; a runner boots at most once.
	started bool
	// cancelLaunch ends a launch in progress; cancelReason says why.
	cancelLaunch  context.CancelFunc
	cancelReason  string
	handle        VM
	stopRequested bool
	tail          string
	// tailPending: tail hasn't been in an accepted report yet.
	tailPending bool
	// errDelivered: err has been in an accepted report. Like a tail, it's
	// sent until then, and not after, so it takes no more room.
	errDelivered bool
	// done: the controller is finished with it, so it's no longer reported.
	done bool
	// terminated: the runner is terminated, or a full list left it out, so
	// it can't come back. Once done too, the agent forgets it.
	terminated bool
}

func (a *Agent) newRuntime(s *Session, launcher Launcher, host HostView) *runtime {
	return &runtime{
		agent:          a,
		session:        s,
		launcher:       launcher,
		host:           host,
		logger:         a.logger,
		emptyWait:      emptyControllerWait,
		reconcileEvery: reconcileInterval,
		pollWait:       pollWait,
		minReportGap:   minReportGap,
		launches:       make(chan struct{}, a.cfg.MaxParallelLaunches),
		reconcileWake:  make(chan struct{}, 1),
		reportWake:     make(chan struct{}, 1),
		vms:            map[string]*vm{},
		full:           true,
	}
}

// Run runs the session's loops until ctx ends or the controller says the
// agent must stop (agentapi.Fatal). Either way, it stops every microVM
// before it returns, and unless the error is fatal, sends a last report.
func (a *Agent) Run(ctx context.Context, s *Session, launcher Launcher, host HostView) error {
	return a.newRuntime(s, launcher, host).run(ctx)
}

func (r *runtime) run(ctx context.Context) error {
	loopCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	errs := make(chan error, 3)
	for _, loop := range []func(context.Context) error{r.watch, r.reportLoop, r.reconcileLoop} {
		go func() { errs <- loop(loopCtx) }()
	}
	var err error
	for range 3 {
		if e := <-errs; e != nil && err == nil {
			err = e
			cancel()
		}
	}
	r.shutdown()
	if err == nil || !agentapi.Fatal(err) {
		ctx, cancel := context.WithTimeout(context.Background(), lastReportTimeout)
		defer cancel()
		if rerr := r.report(ctx); rerr != nil {
			r.logger.Warn("failed to send the last report", "error", rerr)
		}
	}
	return err
}

func wake(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// watch long-polls the assignments and applies each answer.
func (r *runtime) watch(ctx context.Context) error {
	for attempt := 0; ; {
		r.mu.Lock()
		since := r.revision
		if r.full {
			since = 0
		}
		observed := r.controller
		r.mu.Unlock()
		a, controller, err := r.session.Client.Assignments(ctx, since, r.pollWait)
		if ctx.Err() != nil {
			return nil
		}
		// Not the controller's answer, a proxy's say: retried with backoff.
		if err == nil && controller == "" {
			err = errors.New("the answer had no controller instance")
		} else if err == nil && since == 0 && !a.Full {
			err = errors.New("the answer to a request for every assignment wasn't a full list")
		}
		if err != nil {
			if err := r.handleError(ctx, "watch", err); err != nil {
				return err
			}
			wait := agentapi.Backoff(attempt, r.agent.jitter())
			var apiErr *agentapi.Error
			if errors.As(err, &apiErr) {
				wait = max(wait, apiErr.RetryAfter)
			}
			if err := r.agent.sleep(ctx, wait); err != nil {
				return nil
			}
			attempt++
			continue
		}
		attempt = 0
		// Revisions start at 1, so a full list at 0 is from a controller
		// with nothing yet: asking again at once would be a busy loop.
		if a.Full && a.Revision == 0 {
			r.apply(a, controller)
			if err := r.agent.sleep(ctx, r.emptyWait); err != nil {
				return nil
			}
			continue
		}
		// A new controller instance may have restarted from a backup: apply
		// nothing from it until its full list.
		if controller != observed && !a.Full {
			r.mu.Lock()
			r.full = true
			r.mu.Unlock()
			continue
		}
		r.apply(a, controller)
	}
}

// handleError deals with an error from the controller: a fatal one is
// returned, and reconnect_required connects the run again. Anything else is
// logged, for the caller to retry.
func (r *runtime) handleError(ctx context.Context, request string, err error) error {
	if agentapi.Fatal(err) {
		return err
	}
	if agentapi.HasCode(err, agentapi.CodeReconnectRequired) {
		// The same run again, retried as connecting always is: with backoff,
		// Retry-After and a minute for an unsupported version.
		cerr := r.agent.retry(ctx, "connect", func() error {
			_, _, err := r.session.Client.Connect(ctx, agentapi.ConnectRequest{AgentVersion: r.agent.version})
			return err
		}, agentapi.Fatal)
		if cerr != nil {
			if agentapi.Fatal(cerr) {
				return cerr
			}
			return nil
		}
		r.logger.Info("connected again, as the controller asked")
		r.mu.Lock()
		r.full = true
		r.mu.Unlock()
		return nil
	}
	r.logger.Warn("failed to reach the controller; retrying", "request", request, "error", err)
	return nil
}

// apply takes in one assignments answer.
func (r *runtime) apply(a agentapi.Assignments, controller string) {
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if a.Full {
		listed := make(map[string]bool, len(a.Runners))
		for _, ra := range a.Runners {
			listed[ra.Name] = true
		}
		for name, v := range r.vms {
			if !listed[name] {
				v.terminated = true
				r.endLocked(v, "no longer assigned to this server", now)
			}
		}
	}
	for _, ra := range a.Runners {
		r.applyOneLocked(ra, now)
	}
	if r.onSpecs != nil {
		r.onSpecs(a.Firecracker, a.Images)
	}
	r.controller, r.revision = controller, a.Revision
	// Only a full list answers a resync; a poll that was already waiting
	// when one was asked for doesn't.
	if a.Full {
		r.full = false
	}
	r.forgetLocked()
	wake(r.reconcileWake)
	wake(r.reportWake)
}

func (r *runtime) applyOneLocked(ra agentapi.Assignment, now time.Time) {
	ended := ra.Phase == agentapi.PhaseTerminated || ra.Desired == agentapi.DesiredStopped
	v := r.vms[ra.Name]
	if v == nil {
		// Nothing to do for a runner that's over, and nothing to boot one
		// with whose JIT config the controller lost: it ends it.
		if ended || ra.JITConfig == "" {
			return
		}
		v = &vm{
			spec: VMSpec{
				Name: ra.Name, Image: ra.Image, VCPUs: ra.VCPUs, MemoryMiB: ra.MemoryMiB, DiskGiB: ra.DiskGiB,
				BootArgs: ra.BootArgs, JITConfig: ra.JITConfig, CACerts: ra.CACerts,
			},
			resources: Resources{VCPUs: ra.VCPUs, MemoryMiB: ra.MemoryMiB, DiskGiB: ra.DiskGiB, MicroVMs: 1},
			state:     agentapi.VMPreparing,
			since:     now,
		}
		if reason := r.refusalLocked(ra, v.resources); reason != "" {
			// It can quote the image reference, which came over the network.
			reason = agentapi.Sanitize(reason, agentapi.MaxErrorBytes)
			v.state, v.err, v.spec.JITConfig, v.spec.CACerts = agentapi.VMRefused, reason, "", ""
			r.logger.Warn("refused a runner", "runner", ra.Name, "reason", reason)
		} else {
			r.logger.Info("took a runner", "runner", ra.Name, "scaleSet", ra.ScaleSet)
		}
		r.vms[ra.Name] = v
	}
	if ra.Phase == agentapi.PhaseTerminated {
		v.terminated = true
	}
	if ended {
		r.endLocked(v, "stopped before it booted", now)
	}
	// The earliest deadline worked out for a runner stands, so a repeat
	// can't push it back.
	if ra.StopIn != nil {
		d := now.Add(time.Duration(max(*ra.StopIn, 0)) * time.Second)
		if v.deadline.IsZero() || d.Before(v.deadline) {
			v.deadline = d
		}
	}
}

// endLocked marks a runner wanted stopped, and fails it at once if it
// hasn't begun to boot.
func (r *runtime) endLocked(v *vm, reason string, now time.Time) {
	v.wantStopped = true
	if v.state == agentapi.VMPreparing && !v.started {
		v.state, v.err, v.since = agentapi.VMFailed, reason, now
		v.spec.JITConfig, v.spec.CACerts = "", ""
	}
}

// refusalLocked says why the agent can't take a runner, or "" if it can:
// it must fit next to everything the server holds, and its image must be
// ready at its disk size.
func (r *runtime) refusalLocked(ra agentapi.Assignment, need Resources) string {
	if ra.Name == "" || ra.Image == "" || need.VCPUs < 1 || need.MemoryMiB < 1 || need.DiskGiB < 1 {
		return "the assignment is incomplete"
	}
	if reason := r.host.NotReady(); reason != "" {
		return "the server isn't ready: " + reason
	}
	alloc := r.host.Allocatable()
	var used Resources
	for _, v := range r.vms {
		if !agentapi.Over(v.state) {
			used.VCPUs += v.resources.VCPUs
			used.MemoryMiB += v.resources.MemoryMiB
			used.DiskGiB += v.resources.DiskGiB
			used.MicroVMs++
		}
	}
	for _, c := range []struct {
		what             string
		need, alloc, use int
	}{
		{"vCPUs", need.VCPUs, alloc.VCPUs, used.VCPUs},
		{"MiB of memory", need.MemoryMiB, alloc.MemoryMiB, used.MemoryMiB},
		{"GiB of disk", need.DiskGiB, alloc.DiskGiB, used.DiskGiB},
		{"microVM slots", 1, alloc.MicroVMs, used.MicroVMs},
	} {
		if c.use+c.need > c.alloc {
			return fmt.Sprintf("needs %d %s, %d free", c.need, c.what, max(c.alloc-c.use, 0))
		}
	}
	if !r.host.ImageReady(ra.Image, ra.DiskGiB) {
		return fmt.Sprintf("image %s isn't ready here at %d GiB", ra.Image, ra.DiskGiB)
	}
	return ""
}

// forgetLocked drops runners the controller is done with and that can't
// come back.
func (r *runtime) forgetLocked() {
	maps.DeleteFunc(r.vms, func(_ string, v *vm) bool { return v.done && v.terminated })
}

func (r *runtime) reconcileLoop(ctx context.Context) error {
	t := time.NewTicker(r.reconcileEvery)
	defer t.Stop()
	for {
		r.reconcile(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		case <-r.reconcileWake:
		}
	}
}

// reconcile boots what's taken and stops what should stop.
func (r *runtime) reconcile(ctx context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	// After the lock: an answer applied meanwhile may hold a stop time
	// that's already passed.
	now := time.Now()
	if r.shuttingDown {
		return
	}
	changed := false
	for _, v := range r.vms {
		passed := !v.deadline.IsZero() && !now.Before(v.deadline)
		switch {
		case v.state == agentapi.VMPreparing && !v.started:
			if passed {
				v.state, v.err, v.since = agentapi.VMFailed, "its stop time passed before it booted", now
				v.spec.JITConfig, v.spec.CACerts = "", ""
				changed = true
				continue
			}
			select {
			case r.launches <- struct{}{}:
			default:
				// Waiting for a launch slot isn't a reason to refuse.
				continue
			}
			v.started = true
			launchCtx, cancel := context.WithCancel(ctx)
			v.cancelLaunch = cancel
			r.microVMs.Add(1)
			go r.launch(launchCtx, v)
		case v.state == agentapi.VMBooting && v.cancelReason == "" && (v.wantStopped || passed):
			// Booting still, which can take a while: stop it there.
			v.cancelReason = "stopped before it booted"
			if passed {
				v.cancelReason = "its stop time passed before it booted"
			}
			v.cancelLaunch()
		case (v.state == agentapi.VMRunning || v.state == agentapi.VMStopping) && !v.stopRequested && (v.wantStopped || passed):
			v.stopRequested = true
			v.state, v.since = agentapi.VMStopping, now
			changed = true
			r.microVMs.Add(1)
			go r.stop(v)
		}
	}
	if changed {
		wake(r.reportWake)
	}
}

// launch boots a runner's microVM and follows it until it's gone.
func (r *runtime) launch(ctx context.Context, v *vm) {
	defer r.microVMs.Done()
	r.mu.Lock()
	// It may have been stopped since reconcile started this goroutine.
	now := time.Now()
	reason := ""
	switch {
	case r.shuttingDown:
		reason = "the agent stopped before it booted"
	case v.wantStopped:
		reason = "stopped before it booted"
	case !v.deadline.IsZero() && !now.Before(v.deadline):
		reason = "its stop time passed before it booted"
	}
	if reason != "" {
		v.state, v.err, v.since = agentapi.VMFailed, reason, now
		v.spec.JITConfig, v.spec.CACerts = "", ""
		v.cancelLaunch()
		r.mu.Unlock()
		<-r.launches
		wake(r.reportWake)
		return
	}
	v.state, v.since = agentapi.VMBooting, now
	spec := v.spec
	// The agent keeps the JIT config only until the microVM has it.
	v.spec.JITConfig, v.spec.CACerts = "", ""
	r.mu.Unlock()
	wake(r.reportWake)

	h, err := r.launcher.Launch(ctx, spec)
	<-r.launches
	r.mu.Lock()
	v.cancelLaunch()
	// A launch that finished as it was cancelled booted all the same: it's
	// tracked like any running microVM, and reconcile stops it, since it's
	// wanted stopped or past its stop time.
	if err != nil {
		var tail string
		var t interface{ ConsoleTail() string }
		if errors.As(err, &t) {
			tail = t.ConsoleTail()
		}
		if v.cancelReason != "" {
			err = errors.New(v.cancelReason)
		}
		v.state, v.since = agentapi.VMFailed, time.Now()
		v.err = agentapi.Sanitize(err.Error(), agentapi.MaxErrorBytes)
		v.tail = agentapi.Sanitize(tail, agentapi.MaxConsoleTailBytes)
		v.tailPending = v.tail != ""
		r.mu.Unlock()
		r.logger.Warn("failed to boot a runner", "runner", spec.Name, "error", err)
		wake(r.reportWake)
		return
	}
	v.handle = h
	v.state, v.since = agentapi.VMRunning, time.Now()
	// shutdown didn't see it: it was still booting.
	if r.shuttingDown {
		v.stopRequested = true
		v.state = agentapi.VMStopping
		r.microVMs.Add(1)
		go r.stop(v)
	}
	r.mu.Unlock()
	wake(r.reportWake)
	// It may have been stopped, or reached its stop time, while it booted.
	wake(r.reconcileWake)

	select {
	case <-h.Listening():
		if err := h.ClearMetadata(context.WithoutCancel(ctx)); err != nil {
			r.logger.Warn("failed to clear the runner's metadata", "runner", spec.Name, "error", err)
		}
		r.mu.Lock()
		v.listening = true
		r.mu.Unlock()
		r.logger.Info("runner listening", "runner", spec.Name)
		wake(r.reportWake)
		<-h.Done()
	case <-h.Done():
		// A guest that printed the line and exited at once: both are ready.
		select {
		case <-h.Listening():
			r.mu.Lock()
			v.listening = true
			r.mu.Unlock()
		default:
		}
	}
	exit := h.Exit()
	r.mu.Lock()
	v.state, v.exit, v.since = agentapi.VMExited, exit, time.Now()
	// The console says why a runner ended before it was listening, or
	// crashed.
	if !v.listening || v.exit == agentapi.ExitCrashed {
		v.tail = agentapi.Sanitize(h.ConsoleTail(), agentapi.MaxConsoleTailBytes)
		v.tailPending = v.tail != ""
	}
	r.mu.Unlock()
	r.logger.Info("microVM exited", "runner", spec.Name, "exit", exit)
	wake(r.reportWake)
}

func (r *runtime) stop(v *vm) {
	defer r.microVMs.Done()
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	for attempt := 0; ; attempt++ {
		err := v.handle.Stop(ctx)
		if err == nil {
			return
		}
		r.logger.Warn("failed to stop a microVM; trying again", "runner", v.spec.Name, "error", err)
		r.mu.Lock()
		shuttingDown := r.shuttingDown
		if !shuttingDown {
			v.stopRequested = false
		}
		r.mu.Unlock()
		if !shuttingDown {
			// Still there: reconcile tries again.
			wake(r.reconcileWake)
			return
		}
		// Reconcile has ended: try again here, until shutdown gives up.
		if err := r.agent.sleep(ctx, agentapi.Backoff(attempt, r.agent.jitter())); err != nil {
			return
		}
	}
}

// shutdown stops every microVM, busy ones too, and waits for them.
func (r *runtime) shutdown() {
	now := time.Now()
	r.mu.Lock()
	r.shuttingDown = true
	for _, v := range r.vms {
		switch {
		case v.state == agentapi.VMPreparing && !v.started:
			v.state, v.err, v.since = agentapi.VMFailed, "the agent stopped before it booted", now
			v.spec.JITConfig, v.spec.CACerts = "", ""
		case (v.state == agentapi.VMRunning || v.state == agentapi.VMStopping) && v.handle != nil && !v.stopRequested:
			v.stopRequested = true
			v.state, v.since = agentapi.VMStopping, now
			r.microVMs.Add(1)
			go r.stop(v)
		}
	}
	r.mu.Unlock()
	// Launches in progress finish and are stopped by the agent's next run,
	// which kills every leftover microVM: wait for those that are known.
	done := make(chan struct{})
	go func() {
		r.microVMs.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(shutdownTimeout):
		r.logger.Warn("gave up waiting for microVMs to stop")
	}
}

func (r *runtime) reportLoop(ctx context.Context) error {
	t := time.NewTimer(0)
	defer t.Stop()
	var last, notBefore time.Time
	failures := 0
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		case <-r.reportWake:
		}
		// Within a second of a change, but at most one report a second, and
		// never before the controller's Retry-After: changes meanwhile go in
		// the report after it.
		if gap := max(r.minReportGap-time.Since(last), time.Until(notBefore)); gap > 0 {
			if err := r.agent.sleep(ctx, gap); err != nil {
				return nil
			}
		}
		last = time.Now()
		next := r.session.ReportInterval
		if err := r.report(ctx); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if err := r.handleError(ctx, "status", err); err != nil {
				return err
			}
			// Backoff, as for every retry, or longer if the controller says
			// so: a failing controller isn't sent a report every second.
			wait := agentapi.Backoff(failures, r.agent.jitter())
			failures++
			var apiErr *agentapi.Error
			if errors.As(err, &apiErr) {
				wait = max(wait, apiErr.RetryAfter)
			}
			next = max(next, wait)
			notBefore = time.Now().Add(wait)
		} else {
			failures = 0
		}
		if !t.Stop() {
			select {
			case <-t.C:
			default:
			}
		}
		t.Reset(next)
	}
}

// report sends the server's full state.
func (r *runtime) report(ctx context.Context) error {
	st, sent := r.snapshot()
	resp, controller, err := r.session.Client.Status(ctx, st)
	if err == nil && controller == "" {
		// A proxy's answer: nothing was delivered.
		err = errors.New("the answer had no controller instance")
	}
	if err != nil {
		var apiErr *agentapi.Error
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusRequestEntityTooLarge {
			r.mu.Lock()
			r.noDiagnostics = true
			r.mu.Unlock()
		}
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for name, d := range sent {
		if v := r.vms[name]; v != nil {
			if d.tail {
				v.tailPending = false
			}
			if d.err == v.err {
				v.errDelivered = true
			}
		}
	}
	for _, name := range resp.Done {
		// A running microVM is never done, and its diagnostics are
		// delivered first.
		if v := r.vms[name]; v != nil && agentapi.Over(v.state) && !v.tailPending && (v.err == "" || v.errDelivered) {
			v.done = true
		}
	}
	if resp.Resync {
		r.full = true
	}
	r.forgetLocked()
	return nil
}

// sentDiagnostics is what a report carried for one runner.
type sentDiagnostics struct {
	err  string
	tail bool
}

// snapshot is the next report, and the diagnostics in it, by runner.
func (r *runtime) snapshot() (agentapi.Status, map[string]sentDiagnostics) {
	host, _ := json.Marshal(r.host.Host())
	images, _ := json.Marshal(r.host.Images())
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	st := agentapi.Status{
		Seq:                r.seq,
		ObservedController: r.controller,
		ObservedRevision:   r.revision,
		AgentTime:          time.Now().UTC(),
		AgentVersion:       r.agent.version,
		Host:               host,
		Images:             images,
		MicroVMs:           []agentapi.MicroVM{},
	}
	diagnostics := !r.noDiagnostics
	r.noDiagnostics = false
	budget := agentapi.MaxDiagnosticsBytes
	sent := map[string]sentDiagnostics{}
	for _, name := range slices.Sorted(maps.Keys(r.vms)) {
		v := r.vms[name]
		if v.done {
			continue
		}
		m := agentapi.MicroVM{Name: name, State: v.state, Listening: v.listening, Exit: v.exit, Since: v.since.UTC()}
		var d sentDiagnostics
		if diagnostics && v.err != "" && !v.errDelivered && len(v.err) <= budget {
			m.Error, d.err = v.err, v.err
			budget -= len(v.err)
		}
		if diagnostics && v.tailPending && len(v.tail) <= budget {
			m.ConsoleTail, d.tail = v.tail, true
			budget -= len(v.tail)
		}
		if d.err != "" || d.tail {
			sent[name] = d
		}
		st.MicroVMs = append(st.MicroVMs, m)
	}
	return st, sent
}

// imagesInUse is the digests of the images of every runner the agent
// holds, queued, booting or running: they mustn't be pruned.
func (r *runtime) imagesInUse() map[string]bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]bool{}
	for _, v := range r.vms {
		if !agentapi.Over(v.state) {
			out[digestOf(v.spec.Image)] = true
		}
	}
	return out
}

// pendingDiskGiB is the disk of the runners taken but not booted yet,
// which their copies will take.
func (r *runtime) pendingDiskGiB() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, v := range r.vms {
		if v.state == agentapi.VMPreparing || v.state == agentapi.VMBooting {
			n += v.resources.DiskGiB
		}
	}
	return n
}
