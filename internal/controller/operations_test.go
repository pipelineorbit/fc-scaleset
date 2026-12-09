package controller

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
)

// adminFor serves the admin API over h's store and agent server.
func adminFor(t *testing.T, h *harness) *AdminClient {
	t.Helper()
	path := filepath.Join(shortDir(t), "c.sock")
	ln, err := listenAdmin(path)
	require.NoError(t, err)
	srv := &http.Server{Handler: adminHandler(adminDeps{
		store: h.st, logger: slog.New(slog.DiscardHandler), health: func(string) string { return healthReady }, agents: h.srv,
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return NewAdminClient(path)
}

func TestDeletingAServer(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.join("fsn1-01")
	c := h.connect(a, run1)
	h.place(a, "fc-starting", nil)
	h.tx(func(q *db.Queries, rev int64) error {
		if err := q.InsertRunner(ctx, db.InsertRunnerParams{Name: "fc-registering", ScaleSet: "linux", VCPUs: 2, MemoryMiB: 4096, DiskGiB: 20, CreatedAt: 1}); err != nil {
			return err
		}
		_, err := q.MarkRegistering(ctx, db.MarkRegisteringParams{ServerID: &a.id, ServerName: a.name, Image: "img", Now: 1, Revision: rev, Name: "fc-registering"})
		return err
	})
	admin := adminFor(t, h)

	_, err := admin.DeleteServer(ctx, "fsn1-01", false)
	require.ErrorContains(t, err, "409")
	require.ErrorContains(t, err, "has 2 runners")
	_, err = admin.DeleteServer(ctx, "nope", false)
	require.ErrorContains(t, err, "404")

	out, err := admin.DeleteServer(ctx, "fsn1-01", true)
	require.NoError(t, err)
	require.Equal(t, 2, out.RunnersStopped)
	// Never registered: nothing left of it.
	require.Equal(t, "terminated", h.runner("fc-registering").Phase)
	// Registered on GitHub: left for its worker to remove.
	rn := h.runner("fc-starting")
	require.Equal(t, agentapi.PhaseStopping, rn.Phase)
	require.Equal(t, endStopped, rn.EndReason)
	require.NotNil(t, rn.VMGoneAt)
	require.Nil(t, rn.ServerID)
	jit, _ := h.srv.jit.get("fc-starting")
	require.Empty(t, jit)

	// Its agent is told it's gone.
	_, _, err = c.Status(ctx, agentapi.Status{Seq: 1, Host: hostJSON(t, 8), Images: []byte(`[]`)})
	require.True(t, agentapi.HasCode(err, agentapi.CodeIdentityRevoked), "%v", err)

	// Its name can be used again.
	b := h.join("fsn1-01")
	require.NotEqual(t, a.id, b.id)
}

func TestStoppingARunner(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.join("fsn1-01")
	h.place(a, "fc-1", nil)
	h.tx(func(q *db.Queries, rev int64) error {
		if _, err := q.MarkIdle(ctx, db.MarkIdleParams{Now: 1, Revision: rev, Name: "fc-1"}); err != nil {
			return err
		}
		return q.InsertRunner(ctx, db.InsertRunnerParams{Name: "fc-pending", ScaleSet: "linux", VCPUs: 2, MemoryMiB: 4096, DiskGiB: 20, CreatedAt: 1})
	})
	admin := adminFor(t, h)

	got, err := admin.StopRunner(ctx, "fc-1")
	require.NoError(t, err)
	require.Equal(t, agentapi.PhaseIdle, got.Phase)
	rn := h.runner("fc-1")
	require.Equal(t, agentapi.PhaseStopping, rn.Phase)
	require.Equal(t, agentapi.DesiredStopped, rn.Desired)
	require.Equal(t, endStopped, rn.EndReason)
	_, err = admin.StopRunner(ctx, "fc-1")
	require.ErrorContains(t, err, "409")

	_, err = admin.StopRunner(ctx, "fc-pending")
	require.NoError(t, err)
	require.Equal(t, "terminated", h.runner("fc-pending").Phase)
	_, err = admin.StopRunner(ctx, "fc-pending")
	require.ErrorContains(t, err, "already ended")
	_, err = admin.StopRunner(ctx, "nope")
	require.ErrorContains(t, err, "404")
}

func TestLabelingAServer(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.join("fsn1-01") // labels zone=fsn1
	admin := adminFor(t, h)

	out, err := admin.LabelServer(ctx, "fsn1-01", LabelRequest{Set: map[string]string{"pool": "big"}, Remove: []string{"zone"}, Dedicated: &[]string{"pool"}})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"pool": "big"}, out.Labels)
	require.Equal(t, []string{"pool"}, out.Dedicated)

	// Dedicated stays unless replaced, and must be among the labels.
	_, err = admin.LabelServer(ctx, "fsn1-01", LabelRequest{Remove: []string{"pool"}})
	require.ErrorContains(t, err, "409")
	out, err = admin.LabelServer(ctx, "fsn1-01", LabelRequest{Remove: []string{"pool"}, Dedicated: &[]string{}})
	require.NoError(t, err)
	require.Empty(t, out.Labels)
	require.Empty(t, out.Dedicated)

	_, err = admin.LabelServer(ctx, "fsn1-01", LabelRequest{Set: map[string]string{"bad key": "x"}})
	require.ErrorContains(t, err, "409")
	_, err = admin.LabelServer(ctx, "nope", LabelRequest{Set: map[string]string{"a": "b"}})
	require.ErrorContains(t, err, "404")

	s, err := h.st.Read.GetServerByName(ctx, "fsn1-01")
	require.NoError(t, err)
	require.Equal(t, "{}", s.Labels)
	require.Equal(t, "[]", s.Dedicated)
}

func TestStoppingARunnerPlacedMeanwhile(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.join("fsn1-01")
	h.placeOnly(a, "fc-1", nil, false)
	// Read while it was pending, with no server to lock.
	_, err := h.srv.stopRunnerOn(ctx, "fc-1", nil)
	require.ErrorIs(t, err, errMoved)
	require.Equal(t, "registering", h.runner("fc-1").Phase, "left alone")

	_, err = h.srv.stopRunner(ctx, "fc-1")
	require.NoError(t, err)
	require.Equal(t, endStopped, h.runner("fc-1").EndReason)
}

func TestStoppingAStartingTrialFreesItsBreaker(t *testing.T) {
	h := newHarness(t)
	brk := newBreakers(slog.New(slog.DiscardHandler), func() time.Time { return h.srv.now() })
	h.srv.fleet.breakers = brk
	advance := h.fakeClock()
	a := h.join("fsn1-01")
	for _, name := range []string{"x", "y", "z"} {
		brk.ended(db.Runner{Name: name, ScaleSet: "linux", ServerID: &a.id, ServerName: a.name}, endBootFailed)
	}
	advance(breakerFirstWait)
	h.place(a, "fc-trial", nil)
	brk.placed("linux", a.id, "fc-trial")
	ok, _, _ := brk.allows("linux", a.id, false)
	require.False(t, ok)

	_, err := h.srv.stopRunner(context.Background(), "fc-trial")
	require.NoError(t, err)
	ok, tr, _ := brk.allows("linux", a.id, false)
	require.True(t, ok && tr.server, "the next runner goes through")
}

func TestPausingAScaleSet(t *testing.T) {
	h := newWorkerHarness(t, nil)
	h.gh.sess = newFakeSession(0)
	path := filepath.Join(shortDir(t), "c.sock")
	ln, err := listenAdmin(path)
	require.NoError(t, err)
	srv := &http.Server{Handler: adminHandler(adminDeps{
		store: h.st, logger: slog.New(slog.DiscardHandler), health: func(string) string { return healthReady },
		paused: func(ctx context.Context, name string) {
			if name == "linux" {
				require.NoError(t, h.w.syncPaused(ctx))
			}
		},
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	c := NewAdminClient(path)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { h.w.listen(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	require.Eventually(t, h.w.listening, 5*time.Second, 5*time.Millisecond)
	first := h.gh.sess

	out, err := c.PauseScaleSet(ctx, "linux", true)
	require.NoError(t, err)
	require.True(t, out.Changed)
	// The session closes, and isn't opened again while paused.
	require.Eventually(t, func() bool {
		first.mu.Lock()
		defer first.mu.Unlock()
		return first.closed && !h.w.listening()
	}, 5*time.Second, 5*time.Millisecond)
	row, err := h.st.Read.GetScaleSet(ctx, "linux")
	require.NoError(t, err)
	require.EqualValues(t, 1, row.Paused)
	out, err = c.PauseScaleSet(ctx, "linux", true)
	require.NoError(t, err)
	require.False(t, out.Changed, "paused twice")
	time.Sleep(50 * time.Millisecond)
	h.gh.mu.Lock()
	opened := h.gh.opened
	h.gh.sess = newFakeSession(0)
	h.gh.mu.Unlock()
	require.Equal(t, 1, opened, "a session opened while paused")
	h.w.mu.Lock()
	listenErr := h.w.listenErr
	h.w.mu.Unlock()
	require.Empty(t, listenErr, "pausing isn't a listener failure")

	// Resuming opens a session at once, without the failure backoff.
	out, err = c.PauseScaleSet(ctx, "linux", false)
	require.NoError(t, err)
	require.True(t, out.Changed)
	require.Eventually(t, h.w.listening, 5*time.Second, 5*time.Millisecond)
	row, err = h.st.Read.GetScaleSet(ctx, "linux")
	require.NoError(t, err)
	require.EqualValues(t, 0, row.Paused)
	events, err := h.st.Read.ListEvents(ctx, db.ListEventsParams{Before: strings.Repeat("Z", 26), Object: "scaleset/linux", PageSize: 10})
	require.NoError(t, err)
	require.Len(t, events, 2, "one event per change")

	_, err = c.PauseScaleSet(ctx, "nope", true)
	require.ErrorContains(t, err, "404")
	h.tx(func(q *db.Queries, _ int64) error {
		_, err := q.MarkScaleSetRemoved(ctx, db.MarkScaleSetRemovedParams{Now: 2, Name: "linux"})
		return err
	})
	_, err = c.PauseScaleSet(ctx, "linux", true)
	require.ErrorContains(t, err, "409")
}

func TestAPausedScaleSetOpensNoSessionAtStart(t *testing.T) {
	h := newWorkerHarness(t, nil)
	h.gh.sess = newFakeSession(0)
	h.tx(func(q *db.Queries, _ int64) error {
		_, err := q.SetScaleSetPaused(context.Background(), db.SetScaleSetPausedParams{Paused: 1, Name: "linux"})
		return err
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { h.w.run(ctx); close(done) }()
	time.Sleep(100 * time.Millisecond)
	h.gh.mu.Lock()
	opened := h.gh.opened
	h.gh.mu.Unlock()
	require.Zero(t, opened)
	setPaused(t, h, false)
	require.Eventually(t, h.w.listening, 5*time.Second, 5*time.Millisecond)
	cancel()
	<-done
}

// setPaused changes the flag in the database, as the admin API does, and
// tells the worker.
func setPaused(t *testing.T, h *workerHarness, paused bool) {
	t.Helper()
	ctx := context.Background()
	_, err := pauseScaleSet(ctx, h.st, time.Now(), "linux", paused)
	require.NoError(t, err)
	require.NoError(t, h.w.syncPaused(ctx))
}

func TestPausesAppliedInAnyOrderEndAsStored(t *testing.T) {
	h := newWorkerHarness(t, nil)
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Go(func() {
			_, err := pauseScaleSet(ctx, h.st, time.Now(), "linux", i%2 == 0)
			assert.NoError(t, err)
			assert.NoError(t, h.w.syncPaused(ctx))
		})
	}
	wg.Wait()
	row, err := h.st.Read.GetScaleSet(ctx, "linux")
	require.NoError(t, err)
	h.w.mu.Lock()
	defer h.w.mu.Unlock()
	require.Equal(t, row.Paused != 0, h.w.paused)
}

func TestResumingCutsTheListenersRetryWaitShort(t *testing.T) {
	h := newWorkerHarness(t, nil)
	h.gh.sess = newFakeSession(0)
	h.gh.openErr = errors.New("GitHub is down")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { h.w.listen(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	// The listener failed, and waits 30 seconds to try again.
	require.Eventually(t, func() bool {
		h.w.mu.Lock()
		defer h.w.mu.Unlock()
		return h.w.listenErr != ""
	}, 5*time.Second, 5*time.Millisecond)
	h.gh.mu.Lock()
	h.gh.openErr = nil
	h.gh.mu.Unlock()
	setPaused(t, h, true)
	setPaused(t, h, false)
	require.Eventually(t, h.w.listening, 5*time.Second, 5*time.Millisecond)
}

func TestAnOlderPauseReadIsNotAppliedOverANewerOne(t *testing.T) {
	h := newWorkerHarness(t, nil)
	ctx := context.Background()
	read, release := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	h.w.afterPauseRead = func() {
		if first.CompareAndSwap(false, true) {
			close(read)
			<-release
		}
	}
	_, err := pauseScaleSet(ctx, h.st, time.Now(), "linux", true)
	require.NoError(t, err)
	older := make(chan error, 1)
	go func() { older <- h.w.syncPaused(ctx) }()
	<-read
	// Resumed after the first read: the second read sees it.
	_, err = pauseScaleSet(ctx, h.st, time.Now(), "linux", false)
	require.NoError(t, err)
	second := make(chan error, 1)
	go func() { second <- h.w.syncPaused(ctx) }()
	time.Sleep(50 * time.Millisecond)
	close(release)
	require.NoError(t, <-older)
	require.NoError(t, <-second)
	h.w.mu.Lock()
	defer h.w.mu.Unlock()
	require.False(t, h.w.paused, "the older read was applied last")
}

// messageLog keeps the messages logged.
type messageLog struct {
	mu       sync.Mutex
	messages []string
}

func (l *messageLog) Enabled(context.Context, slog.Level) bool { return true }
func (l *messageLog) Handle(_ context.Context, r slog.Record) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.messages = append(l.messages, r.Message)
	return nil
}
func (l *messageLog) WithAttrs([]slog.Attr) slog.Handler { return l }
func (l *messageLog) WithGroup(string) slog.Handler      { return l }

func TestResumingWhileTheSessionClosesIsNoFailure(t *testing.T) {
	h := newWorkerHarness(t, nil)
	logs := &messageLog{}
	h.w.logger = slog.New(logs)
	sess := newFakeSession(0)
	sess.closeBlock = make(chan struct{})
	h.gh.sess = sess
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { h.w.listen(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	require.Eventually(t, h.w.listening, 5*time.Second, 5*time.Millisecond)
	setPaused(t, h, true)
	// The session is closing when the scale set is resumed.
	require.Eventually(t, func() bool { return !h.w.listening() }, 5*time.Second, 5*time.Millisecond)
	setPaused(t, h, false)
	h.gh.mu.Lock()
	h.gh.sess = newFakeSession(0)
	h.gh.mu.Unlock()
	close(sess.closeBlock)
	require.Eventually(t, h.w.listening, 5*time.Second, 5*time.Millisecond)
	logs.mu.Lock()
	defer logs.mu.Unlock()
	require.NotContains(t, logs.messages, "the listener stopped; starting it again")
}

func TestAReconcilePassAppliesAPauseItWasntToldOf(t *testing.T) {
	h := newWorkerHarness(t, nil)
	_, err := pauseScaleSet(context.Background(), h.st, time.Now(), "linux", true)
	require.NoError(t, err)
	h.reconcile()
	h.w.mu.Lock()
	defer h.w.mu.Unlock()
	require.True(t, h.w.paused)
}
