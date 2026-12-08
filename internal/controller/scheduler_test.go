package controller

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
)

const repo = "ghcr.io/pipelineorbit/fc-runner-images/ubuntu-24.04"

// schedHarness is the agent server, a scheduler, and helpers to set up
// scale sets, servers and pending runners.
type schedHarness struct {
	*harness
	s        *scheduler
	placed   []string
	advance  func(time.Duration)
	diskFree int
}

func newSchedHarness(t *testing.T, strategy string) *schedHarness {
	h := &schedHarness{harness: newHarness(t), diskFree: 500}
	h.advance = h.fakeClock()
	h.s = newScheduler(h.srv, strategy)
	h.s.placed = func(name string) { h.placed = append(h.placed, name) }
	return h
}

func (h *schedHarness) scaleSet(name string, mutate func(*ScaleSetConfig), digests ...string) {
	h.t.Helper()
	cfg := ScaleSetConfig{Name: name, RunnerShape: RunnerShape{Image: repo + ":latest", VCPUs: 2, MemoryMiB: 4096, DiskGiB: 20}}
	if mutate != nil {
		mutate(&cfg)
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		h.t.Fatal(err)
	}
	ctx := context.Background()
	h.tx(func(q *db.Queries, _ int64) error {
		if err := q.UpsertScaleSet(ctx, db.UpsertScaleSetParams{Name: name, Config: string(raw), Now: 1}); err != nil {
			return err
		}
		if len(digests) == 0 {
			return nil
		}
		recent, _ := json.Marshal(digests)
		return q.SetScaleSetImage(ctx, db.SetScaleSetImageParams{ImageDigest: digests[0], RecentDigests: string(recent), Name: name})
	})
}

var pendingSeq int64

func (h *schedHarness) pending(scaleSet, name string, memoryMiB int64) {
	h.t.Helper()
	pendingSeq++
	h.tx(func(q *db.Queries, _ int64) error {
		return q.InsertRunner(context.Background(), db.InsertRunnerParams{
			Name: name, ScaleSet: scaleSet, VCPUs: 2, MemoryMiB: memoryMiB, DiskGiB: 20, CreatedAt: pendingSeq,
		})
	})
}

// server joins a server that reports this capacity and these images ready
// at 20 GiB.
func (h *schedHarness) server(name string, alloc agentapi.Allocatable, ready ...string) (agent, *reporter) {
	h.t.Helper()
	a := h.join(name)
	r := h.reporter(a)
	h.report(r, alloc, nil, ready...)
	return a, r
}

func (h *schedHarness) report(r *reporter, alloc agentapi.Allocatable, checks []agentapi.Check, ready ...string) {
	h.t.Helper()
	host, _ := json.Marshal(agentapi.Host{CPUs: 16, Allocatable: alloc, Checks: checks, Usage: agentapi.Usage{DiskFreeGiB: h.diskFree}})
	var images []agentapi.ImageStatus
	for _, d := range ready {
		images = append(images, agentapi.ImageStatus{Digest: d, DiskGiB: 20, State: agentapi.ImageReady})
	}
	raw, _ := json.Marshal(images)
	// Facts are written at most every factsEvery.
	h.advance(factsEvery)
	r.seq++
	if _, _, err := r.c.Status(context.Background(), agentapi.Status{Seq: r.seq, Host: host, Images: raw}); err != nil {
		h.t.Fatal(err)
	}
}

func (h *schedHarness) pass() {
	h.t.Helper()
	if err := h.s.pass(context.Background()); err != nil {
		h.t.Fatal(err)
	}
}

func roomy() agentapi.Allocatable {
	return agentapi.Allocatable{VCPUs: 16, MemoryMiB: 65536, DiskGiB: 500, MicroVMs: 100, ParallelLaunches: 4}
}

func (h *schedHarness) placedOn(name string) (string, string) {
	h.t.Helper()
	rn := h.runner(name)
	if rn.Phase != "registering" {
		return "", h.s.reason(name)
	}
	return rn.ServerName, rn.Image
}

func TestSchedulerPlacesARunner(t *testing.T) {
	h := newSchedHarness(t, "spread")
	h.scaleSet("linux", nil, "sha256:1")
	h.server("fsn1-01", roomy(), "sha256:1")
	h.pending("linux", "fc-1", 4096)
	h.pass()
	server, image := h.placedOn("fc-1")
	if server != "fsn1-01" || image != repo+"@sha256:1" {
		t.Fatalf("placed on %q with %q", server, image)
	}
	if !slices.Equal(h.placed, []string{"linux"}) {
		t.Fatalf("woke %v", h.placed)
	}
}

func TestSchedulerSaysWhyARunnerWaits(t *testing.T) {
	for name, tc := range map[string]struct {
		setup func(h *schedHarness)
		want  string
	}{
		"no servers": {func(h *schedHarness) {}, "no servers have joined"},
		"a failing check": {func(h *schedHarness) {
			_, r := h.server("fsn1-01", roomy(), "sha256:1")
			h.report(r, roomy(), []agentapi.Check{{Name: "kvm", OK: false}}, "sha256:1")
		}, "no ready server"},
		"cordoned": {func(h *schedHarness) {
			h.server("fsn1-01", roomy(), "sha256:1")
			h.tx(func(q *db.Queries, _ int64) error {
				_, err := q.SetServerCordoned(context.Background(), db.SetServerCordonedParams{Cordoned: 1, Name: "fsn1-01"})
				return err
			})
		}, "fsn1-01 is cordoned"},
		"no disk space left": {func(h *schedHarness) {
			// Allocatable disk left, as with diskOvercommit above 1, but
			// the file system is nearly full.
			h.diskFree = 9
			h.server("fsn1-01", roomy(), "sha256:1")
		}, "fsn1-01 is low on disk (9 GiB free)"},
		"image not ready": {func(h *schedHarness) { h.server("fsn1-01", roomy()) }, "image isn't ready at 20 GiB"},
		"no room": {func(h *schedHarness) {
			small := roomy()
			small.MemoryMiB = 4096 // the runner's 4096 plus 64 MiB don't fit
			h.server("fsn1-01", small, "sha256:1")
		}, "room for 2 vCPUs, 4096 MiB"},
		"paused": {func(h *schedHarness) {
			h.server("fsn1-01", roomy(), "sha256:1")
			h.tx(func(q *db.Queries, _ int64) error {
				_, err := q.SetScaleSetPaused(context.Background(), db.SetScaleSetPausedParams{Paused: 1, Name: "linux"})
				return err
			})
		}, "it's paused"},
		"no listener": {func(h *schedHarness) {
			h.server("fsn1-01", roomy(), "sha256:1")
			h.s.listening = func(string) bool { return false }
		}, "no live listener"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newSchedHarness(t, "spread")
			h.scaleSet("linux", nil, "sha256:1")
			tc.setup(h)
			h.pending("linux", "fc-1", 4096)
			h.pass()
			if server, _ := h.placedOn("fc-1"); server != "" {
				t.Fatalf("placed on %s", server)
			}
			if why := h.s.reason("fc-1"); !strings.Contains(why, tc.want) {
				t.Fatalf("reason %q, want %q", why, tc.want)
			}
		})
	}
}

func TestSchedulerWaitsForAnImageCheck(t *testing.T) {
	h := newSchedHarness(t, "spread")
	h.scaleSet("linux", nil)
	h.server("fsn1-01", roomy(), "sha256:1")
	h.pending("linux", "fc-1", 4096)
	h.pass()
	if why := h.s.reason("fc-1"); !strings.Contains(why, "hasn't passed the image check") {
		t.Fatalf("reason %q", why)
	}
}

func TestSchedulerFollowsLabels(t *testing.T) {
	h := newSchedHarness(t, "spread")
	h.scaleSet("plain", nil, "sha256:1")
	h.scaleSet("large", func(c *ScaleSetConfig) { c.ServerLabels = map[string]string{"pool": "large"} }, "sha256:1")
	h.server("fsn1-01", roomy(), "sha256:1")
	// The dedicated server has the most room, so spread would pick it.
	bigger := roomy()
	bigger.MemoryMiB *= 2
	h.server("fsn1-02", bigger, "sha256:1")
	h.tx(func(q *db.Queries, _ int64) error {
		_, err := q.SetServerLabels(context.Background(), db.SetServerLabelsParams{Labels: `{"pool":"large"}`, Dedicated: `["pool"]`, Name: "fsn1-02"})
		return err
	})
	h.pending("plain", "fc-plain", 4096)
	h.pending("large", "fc-large", 4096)
	h.pass()
	// fsn1-02 is dedicated to pool: only scale sets asking for it go there.
	if server, _ := h.placedOn("fc-plain"); server != "fsn1-01" {
		t.Errorf("the plain runner went to %q", server)
	}
	if server, _ := h.placedOn("fc-large"); server != "fsn1-02" {
		t.Errorf("the large runner went to %q", server)
	}
}

func TestSchedulerUsesTheNewestDigestReadyOnAServer(t *testing.T) {
	h := newSchedHarness(t, "spread")
	h.scaleSet("linux", nil, "sha256:3", "sha256:2", "sha256:1")
	h.server("fsn1-01", roomy(), "sha256:1", "sha256:2")
	h.pending("linux", "fc-1", 4096)
	h.pass()
	if _, image := h.placedOn("fc-1"); image != repo+"@sha256:2" {
		t.Fatalf("placed with %q, want the newest ready", image)
	}
}

func TestSchedulerSpreadsOrPacks(t *testing.T) {
	for strategy, want := range map[string]string{"spread": "fsn1-02", "pack": "fsn1-01"} {
		h := newSchedHarness(t, strategy)
		h.scaleSet("linux", nil, "sha256:1")
		small := roomy()
		small.MemoryMiB = 16384
		h.server("fsn1-01", small, "sha256:1")
		h.server("fsn1-02", roomy(), "sha256:1")
		h.pending("linux", "fc-1", 4096)
		h.pass()
		if server, _ := h.placedOn("fc-1"); server != want {
			t.Errorf("%s: placed on %q, want %s", strategy, server, want)
		}
	}
}

func TestSchedulerCountsWhatEachPlacementTakes(t *testing.T) {
	h := newSchedHarness(t, "spread")
	h.scaleSet("linux", nil, "sha256:1")
	two := roomy()
	two.MemoryMiB = 2 * (4096 + vmOverheadMiB)
	h.server("fsn1-01", two, "sha256:1")
	for _, name := range []string{"fc-1", "fc-2", "fc-3"} {
		h.pending("linux", name, 4096)
	}
	h.pass()
	if a, b, c := h.runner("fc-1").Phase, h.runner("fc-2").Phase, h.runner("fc-3").Phase; a != "registering" || b != "registering" || c != "pending" {
		t.Fatalf("phases %s %s %s: room for two", a, b, c)
	}
	// The next pass counts them from the database.
	h.pass()
	if rn := h.runner("fc-3"); rn.Phase != "pending" {
		t.Fatal("placed a third runner on a full server")
	}
}

func TestSchedulerLimitsLaunchesAndRegistrations(t *testing.T) {
	h := newSchedHarness(t, "spread")
	h.scaleSet("linux", nil, "sha256:1")
	h.scaleSet("other", nil, "sha256:1")
	one := roomy()
	one.ParallelLaunches = 4 // twice that may be launching
	h.server("fsn1-01", one, "sha256:1")
	for i := range 9 {
		h.pending("linux", "fc-l"+string(rune('a'+i)), 1024)
	}
	h.pending("other", "fc-other", 1024)
	h.pass()
	count := map[string]int{}
	for i := range 9 {
		count[h.runner("fc-l"+string(rune('a'+i))).Phase]++
	}
	// At most 5 of a scale set registering; the other scale set gets its
	// turn first, not after the 9.
	if count["registering"] != maxRegistering {
		t.Fatalf("%d of linux's runners registering, want %d", count["registering"], maxRegistering)
	}
	if h.runner("fc-other").Phase != "registering" {
		t.Fatal("the other scale set waited behind linux's matrix")
	}
	if why := h.s.reason("fc-lf"); !strings.Contains(why, "registering already") {
		t.Fatalf("reason %q", why)
	}
}

func TestSchedulerSkipsAHeldServer(t *testing.T) {
	h := newSchedHarness(t, "spread")
	h.scaleSet("linux", nil, "sha256:1")
	a, r := h.server("fsn1-01", roomy(), "sha256:1")
	h.place(a, "fc-0", nil)
	refused := vm("fc-0", agentapi.VMRefused)
	r.seq++
	rev, _ := h.st.Read.CurrentRevision(context.Background())
	if _, _, err := r.c.Status(context.Background(), agentapi.Status{Seq: r.seq, ObservedController: h.srv.instance, ObservedRevision: rev, Host: hostJSON(t, 8), Images: json.RawMessage(`[]`), MicroVMs: []agentapi.MicroVM{refused}}); err != nil {
		t.Fatal(err)
	}
	h.pending("linux", "fc-1", 4096)
	h.pass()
	if why := h.s.reason("fc-1"); !strings.Contains(why, "held") {
		t.Fatalf("reason %q", why)
	}
}

func TestImagesForAServer(t *testing.T) {
	h := newSchedHarness(t, "spread")
	h.scaleSet("linux", nil, "sha256:2", "sha256:1")
	h.scaleSet("big", func(c *ScaleSetConfig) { c.DiskGiB = 75 }, "sha256:2", "sha256:1")
	h.scaleSet("elsewhere", func(c *ScaleSetConfig) {
		c.Image = "ghcr.io/other/image:latest"
		c.ServerLabels = map[string]string{"pool": "gpu"}
	}, "sha256:9")
	a, _ := h.server("fsn1-01", roomy(), "sha256:1")
	server, err := h.st.Read.GetServer(context.Background(), a.id)
	if err != nil {
		t.Fatal(err)
	}
	got, err := h.s.imagesFor(context.Background(), server)
	if err != nil {
		t.Fatal(err)
	}
	// The current digest at both sizes; the earlier one only at the size
	// it's ready at, until the current one is; nothing for a scale set
	// whose labels the server lacks.
	want := []agentapi.ImageSpec{
		{Reference: repo + "@sha256:1", DiskGiB: []int{20}},
		{Reference: repo + "@sha256:2", DiskGiB: []int{20, 75}},
	}
	gotJSON, _ := json.Marshal(got)
	wantJSON, _ := json.Marshal(want)
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("images:\n%s\nwant\n%s", gotJSON, wantJSON)
	}
}

func TestSchedulerTakesScaleSetsInTurn(t *testing.T) {
	h := newSchedHarness(t, "spread")
	h.scaleSet("matrix", nil, "sha256:1")
	h.scaleSet("other", nil, "sha256:1")
	two := roomy()
	two.MemoryMiB = 2 * (4096 + vmOverheadMiB)
	h.server("fsn1-01", two, "sha256:1")
	// matrix's runners are older, but room for two goes one each.
	h.pending("matrix", "fc-m1", 4096)
	h.pending("matrix", "fc-m2", 4096)
	h.pending("matrix", "fc-m3", 4096)
	h.pending("other", "fc-o1", 4096)
	h.pass()
	if h.runner("fc-m1").Phase != "registering" || h.runner("fc-o1").Phase != "registering" || h.runner("fc-m2").Phase != "pending" {
		t.Fatal("the scale sets weren't taken in turn")
	}
}

func TestSchedulerWaitsForARestartedAgentsFirstReport(t *testing.T) {
	h := newSchedHarness(t, "spread")
	h.scaleSet("linux", nil, "sha256:1")
	a, _ := h.server("fsn1-01", roomy(), "sha256:1")
	// The database still has the old run's figures.
	c := h.connect(a, agentapi.Run{Number: 2, ID: "bbbb"})
	h.pending("linux", "fc-1", 4096)
	h.pass()
	if server, why := h.placedOn("fc-1"); server != "" || !strings.Contains(why, "no ready server") {
		t.Fatalf("placed on %q before the new run reported (%s)", server, why)
	}
	h.report(&reporter{h: h.harness, c: c}, roomy(), nil, "sha256:1")
	h.pass()
	if server, _ := h.placedOn("fc-1"); server != "fsn1-01" {
		t.Fatalf("not placed after the first report: %q", server)
	}
}

func TestSchedulerUsesTheReportThatClearedAHold(t *testing.T) {
	h := newSchedHarness(t, "spread")
	h.scaleSet("linux", nil, "sha256:1")
	a, r := h.server("fsn1-01", roomy(), "sha256:1")
	h.place(a, "fc-0", nil)
	rev, _ := h.st.Read.CurrentRevision(context.Background())
	status := func(alloc agentapi.Allocatable, vms ...agentapi.MicroVM) {
		t.Helper()
		host, _ := json.Marshal(agentapi.Host{CPUs: 16, Allocatable: alloc, Usage: agentapi.Usage{DiskFreeGiB: 500}})
		r.seq++
		if _, _, err := r.c.Status(context.Background(), agentapi.Status{
			Seq: r.seq, ObservedController: h.srv.instance, ObservedRevision: rev, Host: host,
			Images: json.RawMessage(`[{"digest":"sha256:1","diskGiB":20,"state":"ready"}]`), MicroVMs: vms,
		}); err != nil {
			t.Fatal(err)
		}
	}
	status(roomy(), vm("fc-0", agentapi.VMRefused))
	// A second later, fresh figures: no room. The database's copy isn't
	// written again yet.
	h.advance(time.Second)
	full := roomy()
	full.MemoryMiB = 1024
	status(full, vm("fc-0", agentapi.VMRefused))
	h.pending("linux", "fc-1", 4096)
	h.pass()
	if server, why := h.placedOn("fc-1"); server != "" {
		t.Fatalf("placed by the figures before the refusal (%s)", why)
	}
}

func TestSchedulerTurnsCarryOverBetweenPasses(t *testing.T) {
	h := newSchedHarness(t, "spread")
	h.scaleSet("a-matrix", nil, "sha256:1")
	h.scaleSet("b-other", nil, "sha256:1")
	one := roomy()
	one.MicroVMs = 1
	h.server("fsn1-01", one, "sha256:1")
	h.pending("a-matrix", "fc-a1", 4096)
	h.pending("a-matrix", "fc-a2", 4096)
	h.pending("a-matrix", "fc-a3", 4096)
	h.pending("b-other", "fc-b1", 4096)
	ctx := context.Background()
	free := func(name string) {
		h.tx(func(q *db.Queries, rev int64) error {
			_, err := q.StopRegisteringRunner(ctx, db.StopRegisteringRunnerParams{EndReason: "test", Now: 1, Revision: rev, Name: name})
			return err
		})
	}
	h.pass()
	if h.runner("fc-a1").Phase != "registering" {
		t.Fatal("the first pass didn't place a-matrix's oldest runner")
	}
	free("fc-a1")
	h.pass()
	if h.runner("fc-b1").Phase != "registering" {
		t.Fatal("a-matrix took the only slot again before b-other had a turn")
	}
}

func TestSchedulerLimitsLaunchesPerServer(t *testing.T) {
	h := newSchedHarness(t, "spread")
	h.scaleSet("linux", nil, "sha256:1")
	one := roomy()
	one.ParallelLaunches = 1 // twice that may be registering or starting
	a, _ := h.server("fsn1-01", one, "sha256:1")
	h.place(a, "fc-starting", nil)
	for _, name := range []string{"fc-1", "fc-2"} {
		h.pending("linux", name, 1024)
	}
	h.pass()
	if h.runner("fc-1").Phase != "registering" || h.runner("fc-2").Phase != "pending" {
		t.Fatal("more than twice the server's parallel launches were placed")
	}
	if why := h.s.reason("fc-2"); !strings.Contains(why, "busy launching") {
		t.Fatalf("reason %q", why)
	}
}

func TestSchedulerReadsAReportAndItsHoldTogether(t *testing.T) {
	h := newSchedHarness(t, "spread")
	h.scaleSet("linux", nil, "sha256:1")
	a, r := h.server("fsn1-01", roomy(), "sha256:1")
	h.place(a, "fc-0", nil)
	rev, _ := h.st.Read.CurrentRevision(context.Background())
	status := func(alloc agentapi.Allocatable, vms ...agentapi.MicroVM) {
		host, _ := json.Marshal(agentapi.Host{CPUs: 16, Allocatable: alloc, Usage: agentapi.Usage{DiskFreeGiB: 500}})
		r.seq++
		if _, _, err := r.c.Status(context.Background(), agentapi.Status{
			Seq: r.seq, ObservedController: h.srv.instance, ObservedRevision: rev, Host: host,
			Images: json.RawMessage(`[{"digest":"sha256:1","diskGiB":20,"state":"ready"}]`), MicroVMs: vms,
		}); err != nil {
			t.Error(err)
		}
	}
	status(roomy(), vm("fc-0", agentapi.VMRefused))
	// The next report, with no room, lands while a pass is reading the
	// refusal report's figures.
	full := roomy()
	full.MemoryMiB = 1024
	h.s.afterRead = func(string) {
		h.s.afterRead = nil
		status(full, vm("fc-0", agentapi.VMRefused))
	}
	h.pending("linux", "fc-1", 4096)
	h.pass()
	if server, why := h.placedOn("fc-1"); server != "" {
		t.Fatalf("placed by the refusal report's figures once its hold was gone (%s)", why)
	}
}

// statusFn sends reports for a server with these figures and microVMs.
func (h *schedHarness) statusFn(r *reporter) func(alloc agentapi.Allocatable, vms ...agentapi.MicroVM) {
	return func(alloc agentapi.Allocatable, vms ...agentapi.MicroVM) {
		rev, _ := h.st.Read.CurrentRevision(context.Background())
		host, _ := json.Marshal(agentapi.Host{CPUs: 16, Allocatable: alloc, Usage: agentapi.Usage{DiskFreeGiB: 500}})
		r.seq++
		if _, _, err := r.c.Status(context.Background(), agentapi.Status{
			Seq: r.seq, ObservedController: h.srv.instance, ObservedRevision: rev, Host: host,
			Images: json.RawMessage(`[{"digest":"sha256:1","diskGiB":20,"state":"ready"}]`), MicroVMs: vms,
		}); err != nil {
			h.t.Error(err)
		}
	}
}

func TestSchedulerDropsAPlacementWhoseServerReportedMeanwhile(t *testing.T) {
	h := newSchedHarness(t, "spread")
	h.scaleSet("linux", nil, "sha256:1")
	_, r := h.server("fsn1-01", roomy(), "sha256:1")
	status := h.statusFn(r)
	full := roomy()
	full.MemoryMiB = 1024
	h.s.afterRead = func(string) {
		h.s.afterRead = nil
		status(full)
	}
	h.pending("linux", "fc-1", 4096)
	h.pass()
	if server, _ := h.placedOn("fc-1"); server != "" {
		t.Fatal("placed by figures a newer report had replaced")
	}
	h.pass()
	if server, why := h.placedOn("fc-1"); server != "" || !strings.Contains(why, "room") {
		t.Fatalf("the next pass: %q (%s)", server, why)
	}
}

func TestSchedulerDropsAPlacementWhoseServerReconnectedMeanwhile(t *testing.T) {
	h := newSchedHarness(t, "spread")
	h.scaleSet("linux", nil, "sha256:1")
	a, _ := h.server("fsn1-01", roomy(), "sha256:1")
	h.s.afterRead = func(string) {
		h.s.afterRead = nil
		h.connect(a, agentapi.Run{Number: 2, ID: "bbbb"})
	}
	h.pending("linux", "fc-1", 4096)
	h.pass()
	if server, _ := h.placedOn("fc-1"); server != "" {
		t.Fatal("placed by the old run's figures after a new run connected")
	}
}

func TestAPassStartedByARefusalSeesItsHold(t *testing.T) {
	h := newSchedHarness(t, "spread")
	h.scaleSet("linux", nil, "sha256:1")
	a, r := h.server("fsn1-01", roomy(), "sha256:1")
	h.place(a, "fc-0", nil)
	h.pending("linux", "fc-1", 4096)
	done := make(chan error, 1)
	h.srv.fleet.wake = func(string) {
		h.srv.fleet.wake = nil
		go func() { done <- h.s.pass(context.Background()) }()
	}
	h.statusFn(r)(roomy(), vm("fc-0", agentapi.VMRefused))
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if server, why := h.placedOn("fc-1"); server != "" || !strings.Contains(why, "held") {
		t.Fatalf("a pass woken by the refusal placed on %q (%s)", server, why)
	}
}

func TestImagesForKeepARegisteringRunnersImage(t *testing.T) {
	h := newSchedHarness(t, "spread")
	h.scaleSet("linux", nil, "sha256:1")
	a, r := h.server("fsn1-01", roomy(), "sha256:1")
	h.pending("linux", "fc-1", 4096)
	h.pass()
	if _, image := h.placedOn("fc-1"); image != repo+"@sha256:1" {
		t.Fatalf("placed with %q", image)
	}
	// A rollout while fc-1 registers: the new digest becomes ready there.
	h.scaleSet("linux", nil, "sha256:2", "sha256:1")
	h.report(r, roomy(), nil, "sha256:1", "sha256:2")
	server, err := h.st.Read.GetServer(context.Background(), a.id)
	if err != nil {
		t.Fatal(err)
	}
	got, err := h.s.imagesFor(context.Background(), server)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(got, func(i agentapi.ImageSpec) bool {
		return i.Reference == repo+"@sha256:1" && slices.Contains(i.DiskGiB, 20)
	}) {
		t.Fatalf("the registering runner's image was dropped: %+v", got)
	}
}

func TestADiskLoweredBelowTheImageMakesAScaleSetUnschedulable(t *testing.T) {
	h := newSchedHarness(t, "spread")
	h.scaleSet("linux", nil, "sha256:1")
	h.tx(func(q *db.Queries, _ int64) error {
		return q.SetScaleSetImage(context.Background(), db.SetScaleSetImageParams{ImageDigest: "sha256:1", ImageRootfsBytes: 21 << 30, RecentDigests: `["sha256:1"]`, Name: "linux"})
	})
	h.server("fsn1-01", roomy(), "sha256:1")
	h.pending("linux", "fc-1", 4096)
	h.pass()
	if why := h.s.reason("fc-1"); !strings.Contains(why, "bigger than its 20 GiB disk") {
		t.Fatalf("reason %q", why)
	}
}

func TestImagesForSkipAnImageTooBigForItsDisk(t *testing.T) {
	ctx := context.Background()
	for name, state := range map[string]func(q *db.Queries) error{
		"active": func(*db.Queries) error { return nil },
		"paused": func(q *db.Queries) error {
			_, err := q.SetScaleSetPaused(ctx, db.SetScaleSetPausedParams{Paused: 1, Name: "linux"})
			return err
		},
		"removed": func(q *db.Queries) error {
			_, err := q.MarkScaleSetRemoved(ctx, db.MarkScaleSetRemovedParams{Now: 1, Name: "linux"})
			return err
		},
	} {
		h := newSchedHarness(t, "spread")
		h.scaleSet("linux", nil, "sha256:1")
		h.tx(func(q *db.Queries, _ int64) error {
			if err := q.SetScaleSetImage(ctx, db.SetScaleSetImageParams{ImageDigest: "sha256:1", ImageRootfsBytes: 21 << 30, RecentDigests: `["sha256:1"]`, Name: "linux"}); err != nil {
				return err
			}
			return state(q)
		})
		a, _ := h.server("fsn1-01", roomy())
		server, _ := h.st.Read.GetServer(ctx, a.id)
		got, err := h.s.imagesFor(ctx, server)
		if err != nil || len(got) != 0 {
			t.Fatalf("%s: agents asked to prepare an image that can't fit: %+v, %v", name, got, err)
		}
	}
}

func TestAnAcceptedImageKeepsItsRepository(t *testing.T) {
	h := newSchedHarness(t, "spread")
	moved := "ghcr.io/acme/new-images"
	// Accepted under repo, then the configuration moves to another
	// repository whose image is rejected: the scale set keeps running the
	// accepted one, under the repository it came from.
	h.scaleSet("linux", func(c *ScaleSetConfig) { c.Image = moved + ":latest" }, "sha256:1")
	h.tx(func(q *db.Queries, _ int64) error {
		return q.SetScaleSetImage(context.Background(), db.SetScaleSetImageParams{ImageDigest: "sha256:1", RecentDigests: `["` + repo + `@sha256:1"]`, Name: "linux"})
	})
	a, _ := h.server("fsn1-01", roomy(), "sha256:1")
	server, _ := h.st.Read.GetServer(context.Background(), a.id)
	got, err := h.s.imagesFor(context.Background(), server)
	if err != nil || len(got) != 1 || got[0].Reference != repo+"@sha256:1" {
		t.Fatalf("images %+v, %v", got, err)
	}
	h.pending("linux", "fc-1", 4096)
	h.pass()
	if _, image := h.placedOn("fc-1"); image != repo+"@sha256:1" {
		t.Fatalf("placed with %q", image)
	}
}
