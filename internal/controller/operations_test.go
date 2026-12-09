package controller

import (
	"context"
	"log/slog"
	"net/http"
	"path/filepath"
	"testing"
	"time"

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
