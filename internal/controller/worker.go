package controller

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
	"github.com/pipelineorbit/fc-scaleset/internal/store"
	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
)

// Worker timings (docs/design/02-controller.md#scale-set-workers).
const (
	reconcileEvery = 15 * time.Second
	// gitHubCallTimeout bounds each GitHub call, retries included, and
	// gitHubPassBudget all of a pass's calls together, so bookkeeping runs
	// at least every 45 seconds however slow GitHub is.
	gitHubCallTimeout = 30 * time.Second
	gitHubPassBudget  = 30 * time.Second
	bootTimeout       = 5 * time.Minute
	// overrunGrace is how long past its stop time a runner may still be
	// running before the controller ends it: its agent should have.
	overrunGrace = 5 * time.Minute
	// completedGrace is how long a runner whose job completed has to exit
	// by itself before its agent stops it.
	completedGrace = 30 * time.Second
	// settleWindow is how long a job message can still make an exit a
	// completed job.
	settleWindow = 10 * time.Minute
	// Listener restarts wait 30 seconds, doubling to 10 minutes, and go
	// back to 30 seconds once a listener has run for 10 minutes.
	listenerBackoffMin = 30 * time.Second
	listenerBackoffMax = 10 * time.Minute
	listenerHealthy    = 10 * time.Minute
)

// More end reasons.
const (
	endScaledDown         = "scaled-down"
	endBootTimeout        = "boot-timeout"
	endRegistrationFailed = "registration-failed"
	endLifetime           = "lifetime"
	endReconfigured       = "reconfigured"
	endLost               = "lost"
	endDrained            = "drained"
	endPaused             = "paused"
	endRemoved            = "removed"
)

// lostBusyCheckEvery is how often the worker asks GitHub whether a busy
// runner on a lost server still exists: if the server is really gone,
// GitHub fails its job and removes it.
const lostBusyCheckEvery = 15 * time.Minute

// lostBusyRetry is how soon a lookup that failed is tried again.
const lostBusyRetry = time.Minute

// worker runs one scale set: its listener, which records GitHub's job
// messages, and a reconcile loop, which adds and removes runners and talks
// to GitHub about registrations.
type worker struct {
	name    string
	cfg     atomic.Pointer[ScaleSetConfig]
	gh      gitHubAPI
	caCerts string
	version string
	owner   string // the session owner GitHub shows
	removed bool   // immutable: this worker only drains a removed scale set

	store  *store.Store
	jit    *jitCache
	notify *notifier
	logger *slog.Logger
	now    func() time.Time
	// wakeScheduler, if set, is called when runners are added.
	wakeScheduler func()
	// breakers, if set, count boot timeouts, and take back exits that
	// turned out to be short jobs.
	breakers     *breakers
	metricEvents *webMetricEvents
	// serverLost, if set, reports whether a server is lost, and
	// lockServer takes its apply lock, so taking a lost server's microVMs
	// as gone can't follow a report that shows them running.
	serverLost func(id string) bool
	lockServer func(id string) (unlock func())

	wakeCh chan struct{}
	// callTimeout and passBudget are gitHubCallTimeout and
	// gitHubPassBudget; tests shorten them. passes turns the phases.
	callTimeout, passBudget time.Duration
	passes                  int
	cursors                 cursors
	// passEnded are the runners this pass's bookkeeping ended before its
	// scaling decision, which the snapshot still shows as they were.
	passEnded map[string]bool
	// lostBusy are this pass's busy runners on lost servers, and
	// lostChecked when each was last looked up, or first seen there.
	lostBusy    []db.Runner
	lostChecked map[string]time.Time
	// failPublish, if set, makes publishing a registered runner fail: for
	// tests.
	failPublish func() error

	// scaleMu makes a scaling decision and a message's statistics with its
	// runner changes exclusive, so a decision never mixes old phases with
	// new counts.
	scaleMu sync.Mutex
	// afterSnapshot, if set, runs once a pass has read its runners, and
	// failRecord, if set, fails recording job messages: for tests.
	afterSnapshot func()
	failRecord    func() error
	// afterScaleCheck, if set, runs once scaling has seen a live session,
	// and afterStopUnbusy once a runner GitHub removed is ended, before
	// its end is counted: for tests.
	afterScaleCheck func()
	afterStopUnbusy func()
	// afterPauseRead, if set, runs between reading the paused flag and
	// applying it: for tests.
	afterPauseRead func()

	// sessionMu is held for reading while a runner is published, and for
	// writing while the session ends, so a runner is only published while
	// the listener that will take its jobs is up.
	sessionMu sync.RWMutex

	mu         sync.Mutex
	scaleSetID int
	sess       session
	stats      *scaleset.RunnerScaleSetStatistic
	listenErr  string
	lastErr    string
	// labelsOnGitHub are the scale set's labels on GitHub when they differ
	// from the configuration's.
	labelsOnGitHub []string
	// paused keeps the listener stopped; stopListener, while it runs,
	// stops it, stoppedForPause says it did, and resumed wakes a paused
	// listener loop or its retry wait.
	paused          bool
	stopListener    context.CancelFunc
	stoppedForPause bool
	resumed         chan struct{}
	listener        *listener.Listener
	// passMu keeps a reconcile pass wholly before or after a reload.
	passMu sync.Mutex
	// pauseMu makes reading the paused flag and applying it one step, so
	// an older read can't be applied over a newer one.
	pauseMu sync.Mutex
}

// labelsDiffer reports whether two label sets have different names, in any
// order.
func labelsDiffer(have, want []scaleset.Label) bool {
	a, b := labelNames(have), labelNames(want)
	slices.Sort(a)
	slices.Sort(b)
	return !slices.Equal(a, b)
}

func labelNames(labels []scaleset.Label) []string {
	names := make([]string, len(labels))
	for i, l := range labels {
		names[i] = l.Name
	}
	return names
}

type workerDeps struct {
	store         *store.Store
	jit           *jitCache
	notify        *notifier
	logger        *slog.Logger
	now           func() time.Time
	wakeScheduler func()
	serverLost    func(id string) bool
	lockServer    func(id string) (unlock func())
	breakers      *breakers
	metricEvents  *webMetricEvents
	version       string
	owner         string
}

func newWorker(cfg ScaleSetConfig, gh gitHubAPI, caCerts string, d workerDeps) *worker {
	if d.now == nil {
		d.now = time.Now
	}
	w := &worker{
		name: cfg.Name, gh: gh, caCerts: caCerts, version: d.version, owner: d.owner,
		store: d.store, jit: d.jit, notify: d.notify, logger: d.logger.With("scaleSet", cfg.Name), now: d.now,
		wakeScheduler: d.wakeScheduler, serverLost: d.serverLost, lockServer: d.lockServer, breakers: d.breakers, wakeCh: make(chan struct{}, 1), resumed: make(chan struct{}, 1), lostChecked: map[string]time.Time{},
		callTimeout: gitHubCallTimeout, passBudget: gitHubPassBudget, metricEvents: d.metricEvents,
	}
	w.cfg.Store(&cfg)
	return w
}

func (w *worker) config() ScaleSetConfig { return *w.cfg.Load() }

// updateConfig runs between reconcile passes. The listener publication and
// its capacity change share mu, including when a session is opening.
func (w *worker) updateConfig(cfg ScaleSetConfig) {
	w.mu.Lock()
	defer w.mu.Unlock()
	old := w.config()
	if !slices.Equal(old.Labels, cfg.Labels) {
		have := w.labelsOnGitHub
		if len(have) == 0 {
			have = old.Labels
		}
		w.labelsOnGitHub = slices.Clone(have)
		w.logger.Warn("GitHub keeps the scale set's existing labels; delete and recreate it to change them",
			"labelsOnGitHub", have, "configuredLabels", cfg.Labels)
	}
	w.cfg.Store(&cfg)
	if w.listener != nil {
		w.listener.SetMaxRunners(cfg.MaxRunners)
	}
	w.wake()
}

// wake asks for a reconcile pass soon.
func (w *worker) wake() {
	select {
	case w.wakeCh <- struct{}{}:
	default:
	}
}

// listening reports whether the scale set's listener holds a session and
// has statistics from it, and isn't paused: without one, its counts are
// stale, and nobody would take its runners' jobs.
func (w *worker) listening() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sess != nil && w.stats != nil && !w.paused && !w.removed
}

// run runs the listener and the reconcile loop until ctx ends.
func (w *worker) run(ctx context.Context) {
	if !w.loadPaused(ctx) {
		return
	}
	var wg sync.WaitGroup
	if !w.removed {
		wg.Go(func() { w.listen(ctx) })
	}
	tick := time.NewTicker(reconcileEvery)
	defer tick.Stop()
	for {
		if err := w.reconcile(ctx); err != nil && ctx.Err() == nil {
			w.setLastErr(err)
			w.logger.Error("failed to reconcile", "error", err)
		}
		select {
		case <-ctx.Done():
			wg.Wait()
			return
		case <-tick.C:
		case <-w.wakeCh:
		}
	}
}

func (w *worker) setLastErr(err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.lastErr = err.Error()
}

// endAbandoned ends runners whose JIT config was requested but whose
// result was never recorded: the controller stopped mid-request, or
// writing the result failed. Requests only run within a pass, and passes
// don't overlap, so at the start of one none is out. Nobody has their
// config; their registrations are looked up and removed.
func (w *worker) endAbandoned(ctx context.Context, runners []db.Runner) error {
	var abandoned []string
	for _, rn := range runners {
		if rn.Phase == "registering" && rn.Registration == "unknown" {
			abandoned = append(abandoned, rn.Name)
		}
	}
	if len(abandoned) == 0 {
		return nil
	}
	var ended int64
	if err := w.tx(ctx, func(q *db.Queries, rev int64, now int64) error {
		ended = 0
		for _, name := range abandoned {
			n, err := q.StopRegisteringRunner(ctx, db.StopRegisteringRunnerParams{EndReason: endInterrupted, Now: now, Revision: rev, Name: name})
			if err != nil {
				return err
			}
			ended += n
		}
		return nil
	}); err != nil {
		return err
	}
	w.metricEvents.runnerEnds(w.name, endInterrupted, ended)
	for _, rn := range runners {
		if slices.Contains(abandoned, rn.Name) {
			w.registeringEnded(1, rn, endInterrupted)
		}
	}
	return nil
}

// dropUnregistered ends the runners placed but not yet registered while
// the scale set has no listener: only a live listener registers them, and
// meanwhile they'd hold their room, and a breaker's trial, for nothing.
// Nothing of them exists on GitHub or on their server. Once the listener
// is back, scaling adds runners as needed.
func (w *worker) dropUnregistered(ctx context.Context, runners []db.Runner) error {
	if w.listening() {
		return nil
	}
	var drop []db.Runner
	for _, rn := range runners {
		if rn.Phase == "registering" && rn.Registration == "none" {
			drop = append(drop, rn)
		}
	}
	if len(drop) == 0 {
		return nil
	}
	var ended int64
	if err := w.tx(ctx, func(q *db.Queries, rev, now int64) error {
		ended = 0
		for _, rn := range drop {
			n, err := q.StopRegisteringRunner(ctx, db.StopRegisteringRunnerParams{EndReason: endInterrupted, Now: now, Revision: rev, Name: rn.Name})
			if err != nil {
				return err
			}
			ended += n
		}
		return nil
	}); err != nil {
		return err
	}
	w.metricEvents.runnerEnds(w.name, endInterrupted, ended)
	for _, rn := range drop {
		w.registeringEnded(1, rn, endInterrupted)
	}
	if w.wakeScheduler != nil {
		w.wakeScheduler()
	}
	return nil
}

// registeringEnded tells the breakers a registering runner ended, so a
// trial it held is freed at once, not once its registration is cleaned
// up, which can take ten minutes. These ends count against nothing.
func (w *worker) registeringEnded(n int64, rn db.Runner, reason string) {
	if n > 0 && w.passEnded != nil {
		w.passEnded[rn.Name] = true
	}
	if n > 0 && w.breakers != nil {
		w.breakers.ended(rn, reason)
	}
}

// tx runs fn in a transaction that takes the next revision.
func (w *worker) tx(ctx context.Context, fn func(q *db.Queries, rev, now int64) error) error {
	return w.store.Tx(ctx, func(q *db.Queries) error {
		rev, err := q.NextRevision(ctx)
		if err != nil {
			return err
		}
		return fn(q, rev, w.now().UnixMilli())
	})
}

// changed wakes the agents of servers whose runners changed.
func (w *worker) changed(servers ...*string) {
	for _, id := range servers {
		if id != nil {
			w.notify.changed(*id)
		}
	}
}

// loadPaused reads whether the scale set is paused, so a paused one
// doesn't open a session at start. It tries until it can, and returns
// false if ctx ends first.
func (w *worker) loadPaused(ctx context.Context) bool {
	for {
		err := w.syncPaused(ctx)
		if err == nil {
			return true
		}
		w.logger.Error("failed to read the scale set; trying again", "error", err)
		select {
		case <-ctx.Done():
			return false
		case <-time.After(5 * time.Second):
		}
	}
}

// syncPaused reads whether the scale set is paused and applies it. The
// database is what counts: reads and applies are serialized, so the last
// one applied is at least as new as every change committed before it
// began, whatever order changes were announced in.
func (w *worker) syncPaused(ctx context.Context) error {
	w.pauseMu.Lock()
	defer w.pauseMu.Unlock()
	row, err := w.store.Read.GetScaleSet(ctx, w.name)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if w.afterPauseRead != nil {
		w.afterPauseRead()
	}
	w.setPaused(err == nil && row.Paused != 0)
	return nil
}

// setPaused pauses or resumes the scale set's listener. Pausing ends the
// message session, so GitHub sends it no more jobs; its runners carry on.
func (w *worker) setPaused(paused bool) {
	// Scaling and publishing check the session under sessionMu: once a
	// pause is set, none that checked before it is still going on.
	w.sessionMu.Lock()
	defer w.sessionMu.Unlock()
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.paused == paused {
		return
	}
	w.paused = paused
	if paused && w.stopListener != nil {
		w.stopListener()
		w.stoppedForPause = true
		// The session is over now, not once the listener has wound down:
		// a resume meanwhile mustn't make it look live again.
		w.sess, w.stats = nil, nil
	}
	if !paused {
		select {
		case w.resumed <- struct{}{}:
		default:
		}
	}
	w.wake()
}

// waitResumed waits while the scale set is paused, and returns false if
// ctx ends first.
func (w *worker) waitResumed(ctx context.Context) bool {
	for {
		w.mu.Lock()
		paused := w.paused
		w.mu.Unlock()
		if !paused {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-w.resumed:
		}
	}
}

// listen runs the listener, starting it again after a failure, and keeps
// it stopped while the scale set is paused.
func (w *worker) listen(ctx context.Context) {
	backoff := listenerBackoffMin
	for ctx.Err() == nil {
		if !w.waitResumed(ctx) {
			return
		}
		listenCtx, stop := context.WithCancel(ctx)
		w.mu.Lock()
		if w.paused {
			w.mu.Unlock()
			stop()
			continue
		}
		w.stopListener = stop
		w.mu.Unlock()
		started := w.now()
		err := w.listenOnce(listenCtx)
		w.mu.Lock()
		w.stopListener = nil
		// Stopped for a pause, even if resumed since: not a failure.
		paused := w.paused || w.stoppedForPause
		w.stoppedForPause = false
		if paused {
			w.listenErr = ""
		}
		w.mu.Unlock()
		stop()
		if ctx.Err() != nil {
			return
		}
		if paused {
			w.logger.Info("paused: the message session is closed, and GitHub sends no more jobs")
			backoff = listenerBackoffMin
			w.wake()
			continue
		}
		if w.now().Sub(started) >= listenerHealthy {
			backoff = listenerBackoffMin
		}
		w.mu.Lock()
		w.listenErr = errText(err)
		w.mu.Unlock()
		w.logger.Error("the listener stopped; starting it again", "error", err, "in", backoff)
		w.wake()
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
			backoff = min(backoff*2, listenerBackoffMax)
		case <-w.resumed:
			// An operator resumed it: try now, as after a pause.
			backoff = listenerBackoffMin
		}
	}
}

func errText(err error) string {
	if err == nil {
		return "stopped"
	}
	return err.Error()
}

// listenOnce sets the scale set up on GitHub, opens a session and runs the
// listener until it fails or ctx ends.
func (w *worker) listenOnce(ctx context.Context) error {
	id, err := w.ensureScaleSet(ctx)
	if err != nil {
		return err
	}
	openCtx, cancel := context.WithTimeout(ctx, w.callTimeout)
	sess, err := w.gh.openSession(openCtx, id, w.owner)
	w.metricEvents.githubCall(w.name, "open_session", err)
	cancel()
	if err != nil {
		return fmt.Errorf("failed to open a message session: %w", err)
	}
	if w.metricEvents != nil {
		sess = measuredWebSession{session: sess, metrics: w.metricEvents, scaleSet: w.name}
	}
	defer func() {
		w.endSession()
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), w.callTimeout)
		defer cancel()
		if err := sess.Close(closeCtx); err != nil {
			w.logger.Warn("failed to close the message session", "error", err)
		}
	}()
	// The listener acknowledges messages without a deadline of its own.
	sess = boundedSession{session: sess, timeout: w.callTimeout}
	w.mu.Lock()
	l, err := listener.New(sess, listener.Config{ScaleSetID: id, MaxRunners: w.config().MaxRunners, Logger: w.logger.WithGroup("listener")})
	if err != nil {
		w.mu.Unlock()
		return err
	}
	// A pause cancels ctx under w.mu: a session it ended isn't published.
	if err := ctx.Err(); err != nil {
		w.mu.Unlock()
		return err
	}
	// Statistics come from this session's listener, not an earlier one's.
	w.sess, w.stats, w.listenErr = sess, nil, ""
	w.listener = l
	w.mu.Unlock()
	w.logger.Info("listening for jobs", "scaleSetID", id)
	return l.Run(ctx, w)
}

// endSession marks the listener down. It waits for a runner being
// published, which only happens while the listener is up.
func (w *worker) endSession() {
	w.sessionMu.Lock()
	defer w.sessionMu.Unlock()
	w.mu.Lock()
	defer w.mu.Unlock()
	w.sess, w.stats = nil, nil
	w.listener = nil
}

// ensureScaleSet finds or creates the scale set on GitHub, with runner
// self-updates off, and returns its ID.
func (w *worker) ensureScaleSet(ctx context.Context) (int, error) {
	w.passMu.Lock()
	defer w.passMu.Unlock()
	cfg := w.config()
	callCtx, cancel := context.WithTimeout(ctx, w.callTimeout)
	defer cancel()
	groupID, err := runnerGroupID(callCtx, w.gh, cfg.RunnerGroup)
	if cfg.RunnerGroup != "" && cfg.RunnerGroup != scaleset.DefaultRunnerGroup {
		w.metricEvents.githubCall(w.name, "get_runner_group", err)
	}
	if err != nil {
		return 0, err
	}
	labels := make([]scaleset.Label, 0, len(cfg.Labels))
	for _, l := range cfg.Labels {
		labels = append(labels, scaleset.Label{Type: "System", Name: l})
	}
	if len(labels) == 0 {
		labels = append(labels, scaleset.Label{Type: "System", Name: cfg.GitHubName()})
	}
	rs, err := w.gh.GetRunnerScaleSet(callCtx, groupID, cfg.GitHubName())
	w.metricEvents.githubCall(w.name, "get_scale_set", err)
	if err != nil {
		return 0, fmt.Errorf("failed to look up the scale set: %w", err)
	}
	w.mu.Lock()
	w.labelsOnGitHub = nil
	w.mu.Unlock()
	if rs != nil && labelsDiffer(rs.Labels, labels) {
		// GitHub keeps the labels a scale set was created with, and routes
		// jobs by them.
		w.logger.Warn("the scale set's labels on GitHub differ from the configuration, and GitHub doesn't change an existing scale set's labels; jobs are routed by the labels on GitHub",
			"labelsOnGitHub", labelNames(rs.Labels), "configuredLabels", labelNames(labels))
		w.mu.Lock()
		w.labelsOnGitHub = labelNames(rs.Labels)
		w.mu.Unlock()
	}
	switch {
	case rs == nil:
		rs, err = w.gh.CreateRunnerScaleSet(callCtx, &scaleset.RunnerScaleSet{
			Name: cfg.GitHubName(), RunnerGroupID: groupID, Labels: labels,
			RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
		})
		w.metricEvents.githubCall(w.name, "create_scale_set", err)
		if err != nil {
			return 0, fmt.Errorf("failed to create the scale set: %w", err)
		}
	case !rs.RunnerSetting.DisableUpdate:
		// The images pin the runner version: runners mustn't update.
		rs, err = w.gh.UpdateRunnerScaleSet(callCtx, rs.ID, &scaleset.RunnerScaleSet{
			Name: rs.Name, RunnerGroupID: rs.RunnerGroupID, Labels: rs.Labels,
			RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
		})
		w.metricEvents.githubCall(w.name, "update_scale_set", err)
		if err != nil {
			return 0, fmt.Errorf("failed to turn off runner self-updates: %w", err)
		}
	}
	w.gh.SetSystemInfo(systemInfo(w.version, rs.ID))
	if err := w.store.Tx(ctx, func(q *db.Queries) error {
		return q.SetScaleSetGitHubID(ctx, db.SetScaleSetGitHubIDParams{GitHubID: int64(rs.ID), Name: w.name})
	}); err != nil {
		return 0, err
	}
	w.mu.Lock()
	w.scaleSetID = rs.ID
	w.mu.Unlock()
	return rs.ID, nil
}

var _ listener.Scaler = (*worker)(nil)

// Scale records a message from the listener: it acquires the jobs offered,
// records the job messages and moves runners on, so the message can be
// acknowledged. A redelivered message changes nothing the second time.
func (w *worker) Scale(ctx context.Context, msg *scaleset.RunnerScaleSetMessage) error {
	if msg == nil {
		return nil
	}
	w.mu.Lock()
	sess := w.sess
	w.mu.Unlock()

	if len(msg.JobAvailableMessages) > 0 && sess != nil {
		ids := make([]int64, 0, len(msg.JobAvailableMessages))
		for _, j := range msg.JobAvailableMessages {
			ids = append(ids, j.RunnerRequestID)
		}
		callCtx, cancel := context.WithTimeout(ctx, w.callTimeout)
		_, err := sess.AcquireJobs(callCtx, ids)
		cancel()
		if err != nil {
			return fmt.Errorf("failed to acquire jobs: %w", err)
		}
	}

	// The statistics and the runner changes they go with are seen together
	// by a scaling decision, never one without the other.
	w.scaleMu.Lock()
	defer w.scaleMu.Unlock()
	var servers []*string
	var settled, started []db.Runner
	type jobChange struct{ before, after db.Job }
	var jobChanges []jobChange
	var booted []db.Runner
	var completed, observedAt int64
	err := w.tx(ctx, func(q *db.Queries, rev, now int64) error {
		settled, started = settled[:0], started[:0]
		jobChanges, booted, completed, observedAt = jobChanges[:0], booted[:0], 0, now
		if w.failRecord != nil {
			if err := w.failRecord(); err != nil {
				return err
			}
		}
		servers = servers[:0]
		record := func(base scaleset.JobMessageBase, runner, result string) error {
			p := w.jobParams(base, runner, result, now)
			if p.RunnerRequestID == 0 && p.FallbackID == "" {
				return nil // No stable identity for history; apply runner changes below.
			}
			if w.metricEvents == nil || (p.Result == "" && p.QueuedAt == nil && p.RunnerAssignedAt == nil && p.FinishedAt == nil) {
				return q.UpsertJob(ctx, p)
			}
			key := db.GetJobParams{ScaleSet: p.ScaleSet, RunnerRequestID: p.RunnerRequestID, FallbackID: p.FallbackID}
			before, err := q.GetJob(ctx, key)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err := q.UpsertJob(ctx, p); err != nil {
				return err
			}
			after, err := q.GetJob(ctx, key)
			if err == nil {
				jobChanges = append(jobChanges, jobChange{before, after})
			}
			return err
		}
		for _, j := range msg.JobAvailableMessages {
			if err := record(j.JobMessageBase, "", ""); err != nil {
				return err
			}
		}
		for _, j := range msg.JobAssignedMessages {
			if err := record(j.JobMessageBase, "", ""); err != nil {
				return err
			}
		}
		settle := func(name string) error {
			n, err := q.SettleExit(ctx, db.SettleExitParams{Name: name, Since: now - settleWindow.Milliseconds()})
			if err != nil || n == 0 {
				return err
			}
			rn, err := q.GetRunner(ctx, name)
			if err != nil {
				return err
			}
			settled = append(settled, rn)
			return nil
		}
		for _, j := range msg.JobStartedMessages {
			if err := record(j.JobMessageBase, j.RunnerName, ""); err != nil {
				return err
			}
			n, err := q.MarkBusy(ctx, db.MarkBusyParams{Now: now, Revision: rev, Name: j.RunnerName})
			if err != nil {
				return err
			}
			if n > 0 {
				w.jit.drop(j.RunnerName)
				if rn, err := q.GetRunner(ctx, j.RunnerName); err == nil {
					if w.metricEvents != nil && rn.IdleAt == nil {
						booted = append(booted, rn)
					}
					servers = append(servers, rn.ServerID)
					// It took a job, so it was listening.
					started = append(started, rn)
				}
			}
			if err := settle(j.RunnerName); err != nil {
				return err
			}
		}
		for _, j := range msg.JobCompletedMessages {
			if err := record(j.JobMessageBase, j.RunnerName, j.Result); err != nil {
				return err
			}
			n, err := q.CompleteRunner(ctx, db.CompleteRunnerParams{StopAt: now + completedGrace.Milliseconds(), Now: now, Revision: rev, Name: j.RunnerName})
			if err != nil {
				return err
			}
			if n > 0 {
				completed += n
				w.jit.drop(j.RunnerName)
				if rn, err := q.GetRunner(ctx, j.RunnerName); err == nil {
					if w.metricEvents != nil && rn.IdleAt == nil && rn.BusyAt == nil {
						booted = append(booted, rn)
					}
					servers = append(servers, rn.ServerID)
					// It ran a job, so it was listening, even if no
					// JobStarted moved it on first.
					started = append(started, rn)
				}
			}
			if err := settle(j.RunnerName); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to record job messages: %w", err)
	}
	for _, change := range jobChanges {
		w.metricEvents.jobChange(change.before, change.after)
	}
	for _, rn := range booted {
		w.metricEvents.runnerListening(rn, observedAt)
	}
	w.metricEvents.runnerEnds(w.name, endCompleted, completed)
	for _, rn := range settled {
		w.metricEvents.runnerEnded(rn.ScaleSet, endCompleted)
	}
	if w.breakers != nil {
		for _, rn := range started {
			w.breakers.listening(rn)
		}
		for _, rn := range settled {
			w.breakers.takeBack(rn)
		}
	}
	for _, j := range msg.JobStartedMessages {
		w.logger.Info("a job started", "runner", j.RunnerName, "repository", j.OwnerName+"/"+j.RepositoryName, "workflowRunID", j.WorkflowRunID, "job", j.JobDisplayName)
	}
	for _, j := range msg.JobCompletedMessages {
		w.logger.Info("a job completed", "runner", j.RunnerName, "repository", j.OwnerName+"/"+j.RepositoryName, "workflowRunID", j.WorkflowRunID, "result", j.Result)
	}
	// Published only once the changes they go with are committed: a
	// message that fails is redelivered, statistics and all.
	if msg.Statistics != nil {
		w.mu.Lock()
		w.stats = msg.Statistics
		w.mu.Unlock()
	}
	w.changed(servers...)
	w.wake()
	return nil
}

func (w *worker) serverOf(ctx context.Context, q *db.Queries, runner string) *string {
	rn, err := q.GetRunner(ctx, runner)
	if err != nil {
		return nil
	}
	return rn.ServerID
}

// jobParams is a job message as a jobs row.
func (w *worker) jobParams(j scaleset.JobMessageBase, runner, result string, now int64) db.UpsertJobParams {
	ms := func(t time.Time) *int64 {
		if t.IsZero() {
			return nil
		}
		v := t.UnixMilli()
		return &v
	}
	var runURL string
	if u, err := url.Parse(w.config().URL); err == nil && j.OwnerName != "" && j.RepositoryName != "" && j.WorkflowRunID != 0 {
		runURL = fmt.Sprintf("%s://%s/%s/%s/actions/runs/%d", u.Scheme, u.Host, url.PathEscape(j.OwnerName), url.PathEscape(j.RepositoryName), j.WorkflowRunID)
	}
	var repository string
	if j.OwnerName != "" && j.RepositoryName != "" {
		repository = j.OwnerName + "/" + j.RepositoryName
	}
	var fallback string
	if j.RunnerRequestID == 0 && webValidFilter(j.JobID) {
		fallback = j.JobID
	}
	return db.UpsertJobParams{
		ScaleSet: w.name, RunnerRequestID: j.RunnerRequestID, FallbackID: fallback, JobID: j.JobID, Repository: repository,
		WorkflowRef: j.JobWorkflowRef, JobDisplayName: j.JobDisplayName, EventName: j.EventName,
		RunURL: runURL, RunnerName: runner, Result: result,
		QueuedAt: ms(j.QueueTime), RunnerAssignedAt: ms(j.RunnerAssignTime), FinishedAt: ms(j.FinishTime), Now: now,
	}
}

// turn returns items starting at the queue's cursor, so an item that keeps
// failing, and taking its share of the GitHub budget, isn't always first.
// The caller moves the cursor past the items it tried.
func turn[T any](items []T, cursor int) []T {
	if len(items) < 2 {
		return items
	}
	k := cursor % len(items)
	return slices.Concat(items[k:], items[:k])
}

// cursors are where each queue of GitHub work starts next pass, moved on
// by the work each pass tried. Only the reconcile loop uses them.
type cursors struct {
	register, remove, lookUp, cleanUp, lost int
}

// removal is a runner to end through GitHub first.
type removal struct {
	runner db.Runner
	reason string
}

// reconcile is one pass: bookkeeping first, GitHub calls last.
func (w *worker) reconcile(ctx context.Context) error {
	w.passMu.Lock()
	defer w.passMu.Unlock()
	// An operator's pause or resume is announced at once; reading it here
	// too catches one whose announcement failed.
	if err := w.syncPaused(ctx); err != nil {
		return err
	}
	runners, removals, err := w.decide(ctx)
	if err != nil {
		return err
	}

	// GitHub calls, within one budget for the pass. The kinds take turns
	// going first, and the first may use the whole budget, so each gets a
	// full turn every few passes however slow GitHub is, and a backlog in
	// one can't starve the others for long.
	phases := []func(gh context.Context) error{
		func(gh context.Context) error { return w.register(ctx, gh, runners) },
		func(gh context.Context) error { return w.remove(ctx, gh, removals) },
		func(gh context.Context) error { return w.lookUpDue(ctx, gh) },
		func(gh context.Context) error { return w.cleanUp(ctx, gh, runners) },
		func(gh context.Context) error { return w.checkLostBusy(ctx, gh) },
	}
	w.passes++
	// Wall time: the budget is how long GitHub calls may take.
	start := time.Now()
	var errs []error
	for k := range phases {
		phase := phases[(w.passes+k)%len(phases)]
		gh, cancel := context.WithDeadline(ctx, start.Add(w.passBudget))
		errs = append(errs, phase(gh))
		cancel()
	}
	w.saveStatus(ctx)
	return errors.Join(errs...)
}

// decide does a pass's bookkeeping, from timeouts to the scaling
// decision, on one snapshot of the runners and the listener's statistics:
// Scale can't change either meanwhile. It returns the snapshot and the
// runners to remove through GitHub.
func (w *worker) decide(ctx context.Context) ([]db.Runner, []removal, error) {
	w.scaleMu.Lock()
	defer w.scaleMu.Unlock()
	runners, err := w.store.Read.ListRunners(ctx, w.name)
	if err != nil {
		return nil, nil, err
	}
	if w.afterSnapshot != nil {
		w.afterSnapshot()
	}
	w.passEnded = map[string]bool{}
	if err := w.endAbandoned(ctx, runners); err != nil {
		return nil, nil, err
	}
	if err := w.dropUnregistered(ctx, runners); err != nil {
		return nil, nil, err
	}
	now := w.now()
	var removals []removal
	var overrun []db.Runner

	// Time out runners that never got to listening, and idle ones their
	// agent kept past their stop time.
	for _, rn := range runners {
		switch {
		case rn.Phase == agentapi.PhaseStarting && rn.StartingAt != nil && now.Sub(time.UnixMilli(*rn.StartingAt)) >= bootTimeout:
			removals = append(removals, removal{rn, endBootTimeout})
		case rn.Phase == agentapi.PhaseIdle && rn.StopAt != nil && now.Sub(time.UnixMilli(*rn.StopAt)) >= overrunGrace:
			removals = append(removals, removal{rn, endLifetime})
		case rn.Phase == agentapi.PhaseBusy && rn.StopAt != nil && now.Sub(time.UnixMilli(*rn.StopAt)) >= overrunGrace:
			overrun = append(overrun, rn)
		case rn.Phase == agentapi.PhaseStopping && rn.Desired == agentapi.DesiredRunning && rn.VMGoneAt == nil &&
			rn.StopAt != nil && now.Sub(time.UnixMilli(*rn.StopAt)) >= overrunGrace:
			// Its job completed and it had until its stop time to exit.
			overrun = append(overrun, rn)
		}
	}
	// A runner its agent kept running past its stop time is stopped now: a
	// busy one's job has had its time, and GitHub fails it when the runner
	// goes; a completed one's has finished.
	if len(overrun) > 0 {
		var ended int64
		if err := w.tx(ctx, func(q *db.Queries, rev, now int64) error {
			ended = 0
			for _, rn := range overrun {
				var err error
				if rn.Phase == agentapi.PhaseStopping {
					_, err = q.StopOverrunRunner(ctx, db.StopOverrunRunnerParams{Revision: rev, Name: rn.Name})
				} else {
					var n int64
					n, err = q.StopRunner(ctx, db.StopRunnerParams{EndReason: endLifetime, Now: now, Revision: rev, Name: rn.Name})
					ended += n
				}
				if err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return nil, nil, err
		}
		w.metricEvents.runnerEnds(w.name, endLifetime, ended)
		for _, rn := range overrun {
			w.changed(rn.ServerID)
		}
	}

	if err := w.drain(ctx, runners, &removals); err != nil {
		return nil, nil, err
	}
	// After drain: a lost server's runners end as lost.
	if err := w.giveUpLost(ctx, runners, &removals); err != nil {
		return nil, nil, err
	}
	if err := w.pauseRunners(ctx, runners, &removals); err != nil {
		return nil, nil, err
	}

	// Settle: exits no job message claimed in time are early exits.
	var expired []db.ExpireExitsRow
	if err := w.store.Tx(ctx, func(q *db.Queries) error {
		var err error
		expired, err = q.ExpireExits(ctx, now.Add(-settleWindow).UnixMilli())
		return err
	}); err != nil {
		return nil, nil, err
	}
	for _, rn := range expired {
		w.metricEvents.runnerEnded(rn.ScaleSet, endEarlyExit)
	}

	// Runners being removed for a timeout: scale-down counts what they
	// leave behind.
	leaving := map[string]bool{}
	for _, r := range removals {
		leaving[r.runner.Name] = true
	}
	for _, rn := range overrun {
		leaving[rn.Name] = true
	}
	// Runners ended above exist no more: scaling counts neither them nor
	// what they'd leave behind.
	live := slices.DeleteFunc(slices.Clone(runners), func(rn db.Runner) bool { return w.passEnded[rn.Name] })
	scaleDown, err := w.scale(ctx, live, leaving)
	if err != nil {
		return nil, nil, err
	}
	for _, rn := range scaleDown {
		if !slices.ContainsFunc(removals, func(r removal) bool { return r.runner.Name == rn.Name }) {
			removals = append(removals, removal{rn, endScaledDown})
		}
	}

	return runners, removals, nil
}

// drain empties draining servers (docs/design/02-controller.md#servers):
// runners placed there but not registered yet are dropped, starting and
// idle ones are removed through GitHub first, and busy ones finish.
func (w *worker) drain(ctx context.Context, runners []db.Runner, removals *[]removal) error {
	servers, err := w.store.Read.ListServers(ctx)
	if err != nil {
		return err
	}
	draining := map[string]bool{}
	for _, s := range servers {
		if s.Draining != 0 {
			draining[s.ID] = true
		}
	}
	if len(draining) == 0 {
		return nil
	}
	var unregistered []db.Runner
	for _, rn := range runners {
		// A lost server's runners end as lost (giveUpLost).
		if rn.ServerID == nil || !draining[*rn.ServerID] || (w.serverLost != nil && w.serverLost(*rn.ServerID)) {
			continue
		}
		switch rn.Phase {
		case "registering":
			if rn.Registration == "none" {
				unregistered = append(unregistered, rn)
			}
		case agentapi.PhaseStarting, agentapi.PhaseIdle:
			if !slices.ContainsFunc(*removals, func(r removal) bool { return r.runner.Name == rn.Name }) {
				*removals = append(*removals, removal{rn, endDrained})
			}
		}
	}
	if len(unregistered) == 0 {
		return nil
	}
	var ended int64
	if err := w.tx(ctx, func(q *db.Queries, rev, now int64) error {
		ended = 0
		for _, rn := range unregistered {
			n, err := q.StopRegisteringRunner(ctx, db.StopRegisteringRunnerParams{EndReason: endDrained, Now: now, Revision: rev, Name: rn.Name})
			if err != nil {
				return err
			}
			ended += n
		}
		return nil
	}); err != nil {
		return err
	}
	w.metricEvents.runnerEnds(w.name, endDrained, ended)
	for _, rn := range unregistered {
		w.registeringEnded(1, rn, endDrained)
	}
	return nil
}

// pauseRunners empties a paused or removed scale set, so it takes no new jobs:
// pending runners are cancelled, starting and idle ones are removed
// through GitHub first, and busy ones finish. One GitHub refuses to
// remove has just taken a job; without a session no job message says so,
// so the exits of its runners are taken as short jobs, not failures.
func (w *worker) pauseRunners(ctx context.Context, runners []db.Runner, removals *[]removal) error {
	w.mu.Lock()
	paused := w.paused
	w.mu.Unlock()
	if !paused && !w.removed {
		return nil
	}
	reason := endPaused
	if w.removed {
		reason = endRemoved
	}
	var pending []db.Runner
	for _, rn := range runners {
		switch rn.Phase {
		case "pending":
			pending = append(pending, rn)
		case agentapi.PhaseStarting, agentapi.PhaseIdle:
			if !slices.ContainsFunc(*removals, func(r removal) bool { return r.runner.Name == rn.Name }) {
				*removals = append(*removals, removal{rn, reason})
			}
		}
	}
	var settled []db.Runner
	var canceled int64
	if err := w.tx(ctx, func(q *db.Queries, rev, now int64) error {
		canceled = 0
		for _, rn := range pending {
			n, err := q.CancelPendingRunner(ctx, db.CancelPendingRunnerParams{EndReason: reason, Now: now, Revision: rev, Name: rn.Name})
			if err != nil {
				return err
			}
			if n > 0 {
				w.passEnded[rn.Name] = true
				canceled += n
			}
		}
		var err error
		settled, err = q.SettleExitsOf(ctx, db.SettleExitsOfParams{ScaleSet: w.name, Since: now - settleWindow.Milliseconds()})
		return err
	}); err != nil {
		return err
	}
	w.metricEvents.runnerEnds(w.name, reason, canceled)
	for _, rn := range settled {
		w.metricEvents.runnerEnded(rn.ScaleSet, endCompleted)
	}
	if w.breakers != nil {
		for _, rn := range settled {
			w.breakers.takeBack(rn)
		}
	}
	return nil
}

// giveUpLost acts on the runners of lost servers
// (docs/design/07-failures.md#a-server-goes-away): registering ones are
// dropped, starting and idle ones are removed through GitHub and end as
// lost, and stopping ones are taken as gone, so their registrations can be
// cleaned up and they end. Busy ones are left to their jobs, and looked up
// every lostBusyCheckEvery.
func (w *worker) giveUpLost(ctx context.Context, runners []db.Runner, removals *[]removal) error {
	if w.serverLost == nil {
		return nil
	}
	var registering, stopping []db.Runner
	busy := w.lostBusy[:0]
	seen := map[string]bool{}
	for _, rn := range runners {
		if rn.ServerID == nil || !w.serverLost(*rn.ServerID) {
			continue
		}
		switch rn.Phase {
		case "registering":
			registering = append(registering, rn)
		case agentapi.PhaseStarting, agentapi.PhaseIdle:
			// Lost outranks a timeout: the server went first.
			if i := slices.IndexFunc(*removals, func(r removal) bool { return r.runner.Name == rn.Name }); i >= 0 {
				(*removals)[i].reason = endLost
			} else {
				*removals = append(*removals, removal{rn, endLost})
			}
		case agentapi.PhaseStopping:
			if rn.VMGoneAt == nil {
				stopping = append(stopping, rn)
			}
		case agentapi.PhaseBusy:
			busy = append(busy, rn)
			seen[rn.Name] = true
			if _, ok := w.lostChecked[rn.Name]; !ok {
				w.lostChecked[rn.Name] = w.now()
			}
		}
	}
	w.lostBusy = busy
	for name := range w.lostChecked {
		if !seen[name] {
			delete(w.lostChecked, name)
		}
	}
	if len(registering) > 0 {
		// Never given to the agent: nothing of them runs there.
		var ended int64
		if err := w.tx(ctx, func(q *db.Queries, rev, now int64) error {
			ended = 0
			for _, rn := range registering {
				n, err := q.StopRegisteringRunner(ctx, db.StopRegisteringRunnerParams{EndReason: endLost, Now: now, Revision: rev, Name: rn.Name})
				if err != nil {
					return err
				}
				ended += n
			}
			return nil
		}); err != nil {
			return err
		}
		w.metricEvents.runnerEnds(w.name, endLost, ended)
		for _, rn := range registering {
			w.jit.drop(rn.Name)
			w.registeringEnded(1, rn, endLost)
		}
	}
	for _, rn := range stopping {
		if err := w.markLostVMGone(ctx, rn, nil); err != nil && !errors.Is(err, errServerBack) {
			return err
		}
	}
	return nil
}

// markLostVMGone takes a runner's microVM as gone, and does more in the
// same transaction, if its server is still lost. It's checked again under
// the server's apply lock: a server that reported meanwhile may have shown
// the microVM running, and taking it as gone after that would free room
// the microVM still uses. It returns errServerBack if the server is back.
func (w *worker) markLostVMGone(ctx context.Context, rn db.Runner, more func(q *db.Queries, rev, now int64) error) error {
	if w.lockServer != nil {
		defer w.lockServer(*rn.ServerID)()
	}
	if !w.serverLost(*rn.ServerID) {
		return errServerBack
	}
	return w.tx(ctx, func(q *db.Queries, rev, now int64) error {
		if more != nil {
			if err := more(q, rev, now); err != nil {
				return err
			}
		}
		_, err := q.MarkVMGone(ctx, db.MarkVMGoneParams{Now: now, Name: rn.Name})
		return err
	})
}

// errServerBack says a lost server reported again: its agent says what
// runs there.
var errServerBack = errors.New("the server is back")

// checkLostBusy looks up busy runners on lost servers, each every
// lostBusyCheckEvery: one GitHub no longer has, its job is over, and it
// ends as lost.
func (w *worker) checkLostBusy(ctx, gh context.Context) error {
	var due []db.Runner
	for _, rn := range w.lostBusy {
		if w.now().Sub(w.lostChecked[rn.Name]) >= lostBusyCheckEvery {
			due = append(due, rn)
		}
	}
	var errs []error
	for _, rn := range turn(due, w.cursors.lost) {
		if gh.Err() != nil {
			break
		}
		w.cursors.lost++
		callCtx, cancel := context.WithTimeout(gh, w.callTimeout)
		ref, err := w.gh.GetRunnerByName(callCtx, rn.Name)
		w.metricEvents.githubCall(w.name, "get_runner", err)
		cancel()
		if err != nil && !gone(err) {
			// Tried again in a minute, not every pass.
			w.lostChecked[rn.Name] = w.now().Add(lostBusyRetry - lostBusyCheckEvery)
			errs = append(errs, fmt.Errorf("failed to look up runner %s: %w", rn.Name, err))
			continue
		}
		w.lostChecked[rn.Name] = w.now()
		if err == nil && ref != nil {
			continue
		}
		var ended int64
		err = w.markLostVMGone(ctx, rn, func(q *db.Queries, rev, now int64) error {
			var err error
			if ended, err = q.StopRunner(ctx, db.StopRunnerParams{EndReason: endLost, Now: now, Revision: rev, Name: rn.Name}); err != nil {
				return err
			}
			_, err = q.MarkRegistrationRemoved(ctx, rn.Name)
			return err
		})
		if errors.Is(err, errServerBack) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		w.metricEvents.runnerEnds(w.name, endLost, ended)
		w.logger.Info("a busy runner on a lost server is gone from GitHub", "runner", rn.Name, "server", rn.ServerName)
		errs = append(errs, w.terminate(ctx, rn))
	}
	return errors.Join(errs...)
}

// scale adds or cancels pending runners to meet the desired count, and
// returns the idle runners to remove for it.
func (w *worker) scale(ctx context.Context, runners []db.Runner, leaving map[string]bool) ([]db.Runner, error) {
	cfg := w.config()
	// Held through the writes, so the session can't end between the check
	// and them: only the scale set's live listener scales it.
	w.sessionMu.RLock()
	defer w.sessionMu.RUnlock()
	w.mu.Lock()
	stats, live := w.stats, w.sess != nil && !w.paused && !w.removed
	w.mu.Unlock()
	if !live || stats == nil {
		// Without a session the counts are stale: change nothing.
		return nil, nil
	}
	if w.afterScaleCheck != nil {
		w.afterScaleCheck()
	}
	desired := min(cfg.MaxRunners, cfg.MinRunners+stats.TotalAssignedJobs)
	// Scale-up counts every active runner, including ones being removed
	// for a timeout, since their removal may yet fail; scale-down counts
	// what they leave behind, so it doesn't remove more on top.
	var exist, remain int
	var pending, idle []db.Runner
	for _, rn := range runners {
		switch rn.Phase {
		case "pending", "registering", agentapi.PhaseStarting, agentapi.PhaseIdle, agentapi.PhaseBusy:
		default:
			continue
		}
		exist++
		if leaving[rn.Name] {
			continue
		}
		remain++
		switch rn.Phase {
		case "pending":
			pending = append(pending, rn)
		case agentapi.PhaseIdle:
			idle = append(idle, rn)
		}
	}
	switch {
	case exist < desired:
		if err := w.addPending(ctx, desired-exist); err != nil {
			return nil, err
		}
		w.logger.Info("scaling up", "runners", exist, "desired", desired)
		if w.wakeScheduler != nil {
			w.wakeScheduler()
		}
		return nil, nil
	case remain > desired:
		excess := remain - desired
		// Pending runners cost nothing: newest first.
		var cancelled int
		if err := w.tx(ctx, func(q *db.Queries, rev, now int64) error {
			cancelled = 0
			for i := len(pending) - 1; i >= 0 && cancelled < excess; i-- {
				n, err := q.CancelPendingRunner(ctx, db.CancelPendingRunnerParams{EndReason: endScaledDown, Now: now, Revision: rev, Name: pending[i].Name})
				if err != nil {
					return err
				}
				cancelled += int(n)
			}
			return nil
		}); err != nil {
			return nil, err
		}
		if cancelled > 0 {
			w.metricEvents.runnerEnds(w.name, endScaledDown, int64(cancelled))
			w.logger.Info("scaling down: cancelled pending runners", "cancelled", cancelled, "desired", desired)
		}
		excess -= cancelled
		if excess <= 0 || cfg.IdleTimeout == nil || *cfg.IdleTimeout <= 0 {
			return nil, nil
		}
		// Then idle runners idle for idleTimeout, oldest first.
		timeout := time.Duration(*cfg.IdleTimeout)
		slices.SortFunc(idle, func(a, b db.Runner) int { return cmp.Compare(*a.IdleAt, *b.IdleAt) })
		var out []db.Runner
		for _, rn := range idle {
			if len(out) == excess {
				break
			}
			if rn.IdleAt != nil && w.now().Sub(time.UnixMilli(*rn.IdleAt)) >= timeout {
				out = append(out, rn)
			}
		}
		if len(out) > 0 {
			w.logger.Info("scaling down: stopping idle runners", "runners", len(out), "desired", desired)
		}
		return out, nil
	}
	return nil, nil
}

// addPending adds n pending runners with the scale set's shape.
func (w *worker) addPending(ctx context.Context, n int) error {
	cfg := w.config()
	return w.store.Tx(ctx, func(q *db.Queries) error {
		now := w.now().UnixMilli()
		for range n {
			for {
				name := newRunnerName()
				// A name already used picks another.
				if _, err := q.GetRunner(ctx, name); err == nil {
					continue
				} else if !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				if err := q.InsertRunner(ctx, db.InsertRunnerParams{
					Name: name, ScaleSet: w.name, Image: cfg.Image, VCPUs: int64(cfg.VCPUs),
					MemoryMiB: int64(cfg.MemoryMiB), DiskGiB: int64(cfg.DiskGiB), BootArgs: cfg.BootArgs, CreatedAt: now,
				}); err != nil {
					return err
				}
				break
			}
		}
		return nil
	})
}

// newRunnerName is fc- and 64 random bits.
func newRunnerName() string {
	b := make([]byte, 8)
	rand.Read(b)
	return "fc-" + hex.EncodeToString(b)
}

// register asks GitHub for the JIT configs of runners the scheduler placed,
// and publishes them to their agents. ctx is for the database, gh for
// GitHub calls: a pass's GitHub budget running out never leaves a runner
// half moved.
func (w *worker) register(ctx, gh context.Context, runners []db.Runner) error {
	w.mu.Lock()
	scaleSetID := w.scaleSetID
	w.mu.Unlock()
	// Registering needs a live listener, which nobody else's has.
	if !w.listening() || scaleSetID == 0 {
		return nil
	}
	var todo []db.Runner
	for _, rn := range runners {
		if rn.Phase == "registering" && rn.Registration == "none" {
			todo = append(todo, rn)
		}
	}
	var errs []error
	for _, rn := range turn(todo, w.cursors.register) {
		if gh.Err() != nil || !w.listening() {
			break
		}
		w.cursors.register++
		errs = append(errs, w.registerOne(ctx, gh, rn, scaleSetID))
	}
	return errors.Join(errs...)
}

func (w *worker) registerOne(ctx, gh context.Context, rn db.Runner, scaleSetID int) error {
	// Written first, so a crash mid-request leaves a registration to look
	// up rather than one nobody knows about.
	var requested int64
	if err := w.store.Tx(ctx, func(q *db.Queries) error {
		var err error
		requested, err = q.MarkRegistrationRequested(ctx, db.MarkRegistrationRequestedParams{
			NextLookupAt: w.now().Add(time.Minute).UnixMilli(), Name: rn.Name,
		})
		return err
	}); err != nil || requested == 0 {
		return err
	}
	callCtx, cancel := context.WithTimeout(gh, w.callTimeout)
	jit, err := w.gh.GenerateJitRunnerConfig(callCtx, &scaleset.RunnerScaleSetJitRunnerSetting{Name: rn.Name}, scaleSetID)
	w.metricEvents.githubCall(w.name, "generate_jit_config", err)
	cancel()
	if err == nil && (jit == nil || jit.Runner == nil || jit.EncodedJITConfig == "") {
		err = errors.New("GitHub returned an empty JIT config")
	}
	// Held until the runner is published, so the session can't end between
	// the check and the commit.
	w.sessionMu.RLock()
	if err == nil && !w.listening() {
		w.sessionMu.RUnlock()
		// Paused or lost the session meanwhile: remove it instead.
		err = errors.New("the listener stopped while the JIT config was requested")
		if rmErr := w.removeRegistration(gh, int64(jit.Runner.ID)); rmErr == nil {
			w.markRemoved(ctx, rn.Name)
		}
	} else if err != nil {
		w.sessionMu.RUnlock()
	}
	if err != nil {
		w.logger.Warn("failed to register a runner", "runner", rn.Name, "error", err)
		msg := agentapi.Sanitize(err.Error(), agentapi.MaxErrorBytes)
		var n int64
		if err := w.tx(ctx, func(q *db.Queries, rev, now int64) error {
			var err error
			n, err = q.StopRegisteringRunner(ctx, db.StopRegisteringRunnerParams{
				EndReason: endRegistrationFailed, Error: msg, Now: now, Revision: rev, Name: rn.Name,
			})
			return err
		}); err != nil {
			return err
		}
		w.registeringEnded(n, rn, endRegistrationFailed)
		w.metricEvents.runnerEnds(w.name, endRegistrationFailed, n)
		return nil
	}

	w.jit.put(rn.Name, jit.EncodedJITConfig, w.caCerts)
	var stopAt *int64
	if lt := w.config().MaxRunnerLifetime; lt != nil && *lt > 0 {
		v := w.now().Add(time.Duration(*lt)).UnixMilli()
		stopAt = &v
	}
	var started int64
	err = w.tx(ctx, func(q *db.Queries, rev, now int64) error {
		var err error
		if w.failPublish != nil {
			if err := w.failPublish(); err != nil {
				return err
			}
		}
		started, err = q.MarkStarting(ctx, db.MarkStartingParams{GitHubRunnerID: int64(jit.Runner.ID), StopAt: stopAt, Revision: rev, Now: now, Name: rn.Name})
		return err
	})
	w.sessionMu.RUnlock()
	if err != nil {
		w.jit.drop(rn.Name)
		return err
	}
	if started == 0 {
		// It moved on meanwhile (its server's agent restarted, say): the
		// registration stays unknown, and is looked up and removed.
		w.jit.drop(rn.Name)
		return nil
	}
	w.logger.Info("registered a runner", "runner", rn.Name, "server", rn.ServerName, "githubRunnerID", jit.Runner.ID)
	w.changed(rn.ServerID)
	return nil
}

// removeRegistration removes a runner from GitHub, treating one that's
// gone already as removed.
func (w *worker) removeRegistration(gh context.Context, id int64) error {
	if id == 0 {
		return nil
	}
	callCtx, cancel := context.WithTimeout(gh, w.callTimeout)
	defer cancel()
	err := w.gh.RemoveRunner(callCtx, id)
	w.metricEvents.githubCall(w.name, "remove_runner", err)
	if err != nil && !gone(err) {
		return err
	}
	return nil
}

func (w *worker) markRemoved(ctx context.Context, name string) {
	if err := w.store.Tx(ctx, func(q *db.Queries) error {
		_, err := q.MarkRegistrationRemoved(ctx, name)
		return err
	}); err != nil {
		w.logger.Warn("failed to record a removed registration", "runner", name, "error", err)
	}
}

// remove ends runners that may be running through GitHub first: only once
// GitHub has removed the registration does the runner stop. One GitHub
// refuses to remove has just taken a job, and stays.
func (w *worker) remove(ctx, gh context.Context, removals []removal) error {
	var errs []error
	for _, r := range turn(removals, w.cursors.remove) {
		if gh.Err() != nil {
			break
		}
		w.cursors.remove++
		err := w.removeRegistration(gh, r.runner.GitHubRunnerID)
		if errors.Is(err, scaleset.JobStillRunningError) {
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("failed to remove runner %s: %w", r.runner.Name, err))
			continue
		}
		n, err := w.stopUnbusy(ctx, r)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if n > 0 {
			w.logger.Info("removed a runner", "runner", r.runner.Name, "server", r.runner.ServerName, "reason", r.reason)
			w.jit.drop(r.runner.Name)
			w.changed(r.runner.ServerID)
		}
	}
	return errors.Join(errs...)
}

// stopUnbusy ends a runner GitHub removed, and counts its end for the
// breakers, under its server's apply lock: a report applied in between
// could terminate it and drop what the breakers know of it, such as its
// microVM having run.
func (w *worker) stopUnbusy(ctx context.Context, r removal) (int64, error) {
	if w.lockServer != nil && r.runner.ServerID != nil {
		defer w.lockServer(*r.runner.ServerID)()
	}
	var n int64
	if err := w.tx(ctx, func(q *db.Queries, rev, now int64) error {
		var err error
		n, err = q.StopUnbusyRunner(ctx, db.StopUnbusyRunnerParams{EndReason: r.reason, Now: now, Revision: rev, Name: r.runner.Name})
		return err
	}); err != nil {
		return 0, err
	}
	if w.afterStopUnbusy != nil {
		w.afterStopUnbusy()
	}
	w.metricEvents.runnerEnds(w.name, r.reason, n)
	if n > 0 && w.breakers != nil {
		w.breakers.ended(r.runner, r.reason)
	}
	return n, nil
}

// lookUpDue looks up the unknown registrations that are due.
func (w *worker) lookUpDue(ctx, gh context.Context) error {
	due, err := w.store.Read.LookupsDue(ctx, w.now().UnixMilli())
	if err != nil {
		return err
	}
	var todo []db.Runner
	for _, rn := range due {
		if rn.ScaleSet == w.name && rn.Phase != "registering" {
			todo = append(todo, rn)
		}
	}
	var errs []error
	for _, rn := range turn(todo, w.cursors.lookUp) {
		if gh.Err() != nil {
			break
		}
		w.cursors.lookUp++
		errs = append(errs, w.lookUp(ctx, gh, rn))
	}
	return errors.Join(errs...)
}

// cleanUp removes the registrations of runners whose microVM is gone, and
// terminates runners with nothing left.
func (w *worker) cleanUp(ctx, gh context.Context, runners []db.Runner) error {
	var errs []error
	var registered []db.Runner
	for _, rn := range runners {
		if rn.Phase != agentapi.PhaseStopping || rn.VMGoneAt == nil {
			continue
		}
		if rn.Registration == "registered" {
			registered = append(registered, rn)
			continue
		}
		// Nothing on GitHub: no call needed.
		if err := w.terminate(ctx, rn); err != nil {
			errs = append(errs, err)
		}
	}
	for _, rn := range turn(registered, w.cursors.cleanUp) {
		if gh.Err() != nil {
			break
		}
		w.cursors.cleanUp++
		if err := w.removeRegistration(gh, rn.GitHubRunnerID); err != nil {
			errs = append(errs, fmt.Errorf("failed to remove runner %s: %w", rn.Name, err))
			continue
		}
		w.markRemoved(ctx, rn.Name)
		if err := w.terminate(ctx, rn); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// lookUp looks an unknown registration up by name, now and after 1 and 10
// minutes, and removes it if it's there. After that it's taken as gone:
// nobody has its JIT config, and GitHub removes a JIT runner that never
// runs a job by itself.
func (w *worker) lookUp(ctx, gh context.Context, rn db.Runner) error {
	callCtx, cancel := context.WithTimeout(gh, w.callTimeout)
	ref, err := w.gh.GetRunnerByName(callCtx, rn.Name)
	w.metricEvents.githubCall(w.name, "get_runner", err)
	cancel()
	if err != nil && !gone(err) {
		return fmt.Errorf("failed to look up runner %s: %w", rn.Name, err)
	}
	if err == nil && ref != nil {
		// Kept, so if removing it runs out of time, a later clean-up does
		// it without looking it up again.
		if err := w.store.Tx(ctx, func(q *db.Queries) error {
			_, err := q.RecordRegistration(ctx, db.RecordRegistrationParams{GitHubRunnerID: int64(ref.ID), Name: rn.Name})
			return err
		}); err != nil {
			return err
		}
		if err := w.removeRegistration(gh, int64(ref.ID)); err != nil {
			return fmt.Errorf("failed to remove runner %s: %w", rn.Name, err)
		}
		w.markRemoved(ctx, rn.Name)
		return w.terminate(ctx, rn)
	}
	if rn.Lookups >= 2 {
		w.markRemoved(ctx, rn.Name)
		return w.terminate(ctx, rn)
	}
	next := w.now().Add(time.Minute)
	if rn.Lookups == 1 {
		next = w.now().Add(9 * time.Minute)
	}
	at := next.UnixMilli()
	return w.store.Tx(ctx, func(q *db.Queries) error {
		return q.ScheduleLookup(ctx, db.ScheduleLookupParams{NextLookupAt: &at, Name: rn.Name})
	})
}

// terminate ends a runner with nothing left of it, if that's so. It runs
// under the runner's server's apply lock, so it can't forget a runner the
// breakers are yet to hear has failed: reports count failures under it.
func (w *worker) terminate(ctx context.Context, rn db.Runner) error {
	if w.lockServer != nil && rn.ServerID != nil {
		defer w.lockServer(*rn.ServerID)()
	}
	var n int64
	if err := w.tx(ctx, func(q *db.Queries, rev, now int64) error {
		var err error
		n, err = q.TerminateRunner(ctx, db.TerminateRunnerParams{Now: now, Revision: rev, Name: rn.Name})
		return err
	}); err != nil {
		return err
	}
	if n > 0 {
		if w.breakers != nil {
			w.breakers.forget(rn.Name)
		}
		w.changed(rn.ServerID)
	}
	return nil
}

// workerStatus is the summary the UI shows.
type workerStatus struct {
	Listening        bool                              `json:"listening"`
	ScaleSetID       int                               `json:"scaleSetID,omitempty"`
	Desired          int                               `json:"desired"`
	Assigned         int                               `json:"assignedJobs"`
	Phases           map[string]int64                  `json:"phases"`
	Listener         string                            `json:"listenerError,omitempty"`
	LastError        string                            `json:"lastError,omitempty"`
	GitHubStatistics *scaleset.RunnerScaleSetStatistic `json:"githubStatistics,omitempty"`
	// LabelsOnGitHub are set when they differ from the configuration's.
	LabelsOnGitHub []string `json:"labelsOnGitHub,omitempty"`
}

func (w *worker) saveStatus(ctx context.Context) {
	counts, err := w.store.Read.CountRunnersByPhase(ctx)
	if err != nil {
		return
	}
	w.mu.Lock()
	st := workerStatus{
		Listening: w.sess != nil && w.stats != nil && !w.paused && !w.removed, ScaleSetID: w.scaleSetID, Phases: map[string]int64{},
		Listener: w.listenErr, LastError: w.lastErr, LabelsOnGitHub: w.labelsOnGitHub,
	}
	if w.stats != nil {
		stats := *w.stats
		st.GitHubStatistics = &stats
		st.Assigned = w.stats.TotalAssignedJobs
		cfg := w.config()
		st.Desired = min(cfg.MaxRunners, cfg.MinRunners+w.stats.TotalAssignedJobs)
	}
	w.mu.Unlock()
	for _, c := range counts {
		if c.ScaleSet == w.name {
			st.Phases[c.Phase] = c.Runners
		}
	}
	raw, _ := json.Marshal(st)
	_ = w.store.Tx(ctx, func(q *db.Queries) error {
		return q.SetScaleSetStatus(ctx, db.SetScaleSetStatusParams{Status: string(raw), Name: w.name})
	})
}
