package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/pipelineorbit/fc-scaleset/internal/image"
	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
)

func sha(c byte) string { return "sha256:" + strings.Repeat(string(c), 64) }

// fakeRegistry answers manifest fetches from a table.
type fakeRegistry struct {
	digest string
	rootfs int64
	err    error
	calls  int
}

func (f *fakeRegistry) fetch(_ context.Context, _ string) (ocispec.Descriptor, *image.Manifest, error) {
	f.calls++
	desc := ocispec.Descriptor{Digest: digest.Digest(f.digest)}
	if f.err != nil {
		return desc, nil, f.err
	}
	return desc, &image.Manifest{ContractVersion: 1, Rootfs: image.Layer{Uncompressed: f.rootfs},
		Annotations: map[string]string{ocispec.AnnotationVersion: "20261208.1",
			ocispec.AnnotationSource: "https://github.example/owner/images?token=fake-image-secret"}}, nil
}

type resolverHarness struct {
	*harness
	reg      *fakeRegistry
	r        *imageResolver
	cfg      ScaleSetConfig
	rolled   []string
	everyone <-chan struct{}
}

func newResolverHarness(t *testing.T) *resolverHarness {
	h := &resolverHarness{harness: newHarness(t), reg: &fakeRegistry{digest: sha('a'), rootfs: 1 << 30}}
	h.cfg = ScaleSetConfig{Name: "linux", RunnerShape: RunnerShape{Image: repo + ":latest", DiskGiB: 20}}
	raw, _ := json.Marshal(h.cfg)
	h.tx(func(q *db.Queries, _ int64) error {
		return q.UpsertScaleSet(context.Background(), db.UpsertScaleSetParams{Name: "linux", Config: string(raw), Now: 1})
	})
	h.r = &imageResolver{
		store: h.st, fetch: h.reg.fetch, notify: h.srv.notify, logger: slog.New(slog.DiscardHandler), now: time.Now,
		rolledOut: func(name string) { h.rolled = append(h.rolled, name) },
	}
	_, h.everyone = h.srv.notify.server("any")
	return h
}

func (h *resolverHarness) resolve() error {
	raw, err := json.Marshal(h.cfg)
	if err != nil {
		return err
	}
	h.tx(func(q *db.Queries, now int64) error {
		return q.UpsertScaleSet(context.Background(), db.UpsertScaleSetParams{Name: h.cfg.Name, Config: string(raw), Now: now})
	})
	return h.r.resolve(context.Background(), h.cfg)
}

func (h *resolverHarness) row() db.ScaleSet {
	h.t.Helper()
	row, err := h.st.Read.GetScaleSet(context.Background(), "linux")
	if err != nil {
		h.t.Fatal(err)
	}
	return row
}

// eventsOf are the scale set's events of a kind: two in the same
// millisecond can list in either order.
func (h *resolverHarness) eventsOf(kind string) []db.Event {
	h.t.Helper()
	var out []db.Event
	for _, e := range h.events() {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

func (h *resolverHarness) rejected() rejection {
	h.t.Helper()
	var rej rejection
	_ = json.Unmarshal([]byte(h.row().RejectedDigest), &rej)
	return rej
}

func (h *resolverHarness) events() []db.Event {
	h.t.Helper()
	events, err := h.st.Read.ListEvents(context.Background(), db.ListEventsParams{Before: "~", Object: "scaleset/linux", PageSize: 100})
	if err != nil {
		h.t.Fatal(err)
	}
	return events
}

func TestANewDigestRollsOut(t *testing.T) {
	h := newResolverHarness(t)
	if err := h.resolve(); err != nil {
		t.Fatal(err)
	}
	row := h.row()
	if row.ImageDigest != sha('a') || row.RecentDigests != fmt.Sprintf(`[%q]`, repo+"@"+sha('a')) {
		t.Fatalf("digest %s, recent %s", row.ImageDigest, row.RecentDigests)
	}
	var metadata imageMetadata
	if err := json.Unmarshal([]byte(row.ImageMetadata), &metadata); err != nil ||
		metadata.Version != "20261208.1" || metadata.Source != "https://github.example/owner/images" {
		t.Fatalf("image metadata: %+v, %v", metadata, err)
	}
	select {
	case <-h.everyone:
	default:
		t.Fatal("agents weren't told about the new image")
	}
	if ev := h.eventsOf("image-rollout"); len(h.rolled) != 1 || len(ev) != 1 || !strings.Contains(ev[0].Message, "20261208.1") || h.row().ImageRootfsBytes != 1<<30 {
		t.Fatalf("rolled out %v, events %+v", h.rolled, h.events())
	}
	// The same digest again changes nothing.
	if err := h.resolve(); err != nil || len(h.events()) != 1 {
		t.Fatalf("resolving the same digest: %v, %d events", err, len(h.events()))
	}
	// Newer ones keep the last few, newest first.
	for _, c := range []byte("bcdefg") {
		h.reg.digest = sha(c)
		if err := h.resolve(); err != nil {
			t.Fatal(err)
		}
	}
	var recent []string
	_ = json.Unmarshal([]byte(h.row().RecentDigests), &recent)
	if len(recent) != recentDigests || recent[0] != repo+"@"+sha('g') || recent[4] != repo+"@"+sha('c') {
		t.Fatalf("recent %v", recent)
	}
}

func TestAnImageThatFailsTheCheckIsntRolledOut(t *testing.T) {
	for name, setup := range map[string]func(r *fakeRegistry){
		"not a runner image":   func(r *fakeRegistry) { r.err = fmt.Errorf("artifact type x: %w", image.ErrNotRunnerImage) },
		"too big for the disk": func(r *fakeRegistry) { r.rootfs = 21 << 30 },
	} {
		t.Run(name, func(t *testing.T) {
			h := newResolverHarness(t)
			if err := h.resolve(); err != nil {
				t.Fatal(err)
			}
			h.reg.digest = sha('b')
			setup(h.reg)
			for range 2 {
				if err := h.resolve(); err != nil {
					t.Fatal(err)
				}
			}
			row := h.row()
			var rej rejection
			_ = json.Unmarshal([]byte(row.RejectedDigest), &rej)
			if row.ImageDigest != sha('a') || rej.Digest != sha('b') || rej.Reason == "" {
				t.Fatalf("digest %s, rejected %s", row.ImageDigest, row.RejectedDigest)
			}
			if ev := h.eventsOf("image-rejected"); len(ev) != 1 || ev[0].Severity != "warning" {
				t.Fatalf("events %+v: want one rejection", h.events())
			}
		})
	}
}

func TestARegistryThatCantBeReachedChangesNothing(t *testing.T) {
	h := newResolverHarness(t)
	h.reg.err = errors.New("dial tcp: connection refused")
	if err := h.resolve(); err == nil {
		t.Fatal("no error")
	}
	if row := h.row(); row.ImageDigest != "" || row.RejectedDigest != "{}" || len(h.events()) != 0 {
		t.Fatalf("changed: %+v", row)
	}
}

func TestAPinnedDigestIsntResolvedAgain(t *testing.T) {
	h := newResolverHarness(t)
	h.cfg.Image = repo + "@" + sha('a')
	if err := h.resolve(); err != nil || h.row().ImageDigest != sha('a') {
		t.Fatalf("%v, digest %s", err, h.row().ImageDigest)
	}
	if err := h.resolve(); err != nil || h.reg.calls != 1 {
		t.Fatalf("fetched %d times", h.reg.calls)
	}
	// A registry that answers a pinned digest with another isn't believed.
	h.cfg.Image = repo + "@" + sha('c')
	h.reg.digest = sha('d')
	if err := h.resolve(); err != nil || h.row().ImageDigest != sha('a') {
		t.Fatalf("%v, digest %s", err, h.row().ImageDigest)
	}
}

func TestARejectionIsClearedOnceTheConfigurationResolvesToTheCurrentImage(t *testing.T) {
	h := newResolverHarness(t)
	if err := h.resolve(); err != nil {
		t.Fatal(err)
	}
	reject := func() {
		h.reg.digest, h.reg.err = sha('b'), fmt.Errorf("x: %w", image.ErrNotRunnerImage)
		if err := h.resolve(); err != nil || h.rejected().Digest != sha('b') {
			t.Fatalf("%v, rejected %+v", err, h.rejected())
		}
		h.reg.digest, h.reg.err = sha('a'), nil
	}
	// The tag moves back to the running image.
	reject()
	if err := h.resolve(); err != nil || h.rejected().Digest != "" {
		t.Fatalf("%v, rejected %+v", err, h.rejected())
	}
	// Or the configuration pins it, without fetching it again.
	reject()
	calls := h.reg.calls
	h.cfg.Image = repo + "@" + sha('a')
	if err := h.resolve(); err != nil || h.rejected().Digest != "" || h.reg.calls != calls {
		t.Fatalf("%v, rejected %+v, fetched %d more", err, h.rejected(), h.reg.calls-calls)
	}
	if n := len(h.eventsOf("image-rollout")); n != 1 {
		t.Fatalf("%d rollouts recorded", n)
	}
}

func TestAPinThatTheRegistryAnswersWithTheCurrentImageIsRejected(t *testing.T) {
	h := newResolverHarness(t)
	if err := h.resolve(); err != nil {
		t.Fatal(err)
	}
	h.cfg.Image = repo + "@" + sha('b')
	if err := h.resolve(); err != nil || h.rejected().Digest != sha('a') || !strings.Contains(h.rejected().Reason, sha('b')) {
		t.Fatalf("%v, rejected %+v", err, h.rejected())
	}
}

func TestARejectionIsRecordedOncePerDigest(t *testing.T) {
	h := newResolverHarness(t)
	h.reg.digest = sha('b')
	for _, missing := range []string{"kernel", "rootfs", "kernel"} {
		h.reg.err = fmt.Errorf("no %s layer: %w", missing, image.ErrNotRunnerImage)
		if err := h.resolve(); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(h.eventsOf("image-rejected")); n != 1 {
		t.Fatalf("%d rejection events for one digest", n)
	}
	if !strings.Contains(h.rejected().Reason, "kernel") {
		t.Fatalf("the stored reason isn't the latest: %q", h.rejected().Reason)
	}
}

func TestTheResolverRunsAtStartOnRequestAndPeriodically(t *testing.T) {
	h := newResolverHarness(t)
	var mu sync.Mutex
	digests := map[string]bool{}
	h.r.rolledOut = func(string) {
		mu.Lock()
		digests[h.row().ImageDigest] = true
		mu.Unlock()
	}
	waitFor := func(d string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			ok := digests[d]
			mu.Unlock()
			if ok {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("%s never rolled out", d)
	}
	var regMu sync.Mutex
	set := func(d string) { regMu.Lock(); h.reg.digest = d; regMu.Unlock() }
	h.r.fetch = func(ctx context.Context, ref string) (ocispec.Descriptor, *image.Manifest, error) {
		regMu.Lock()
		defer regMu.Unlock()
		return h.reg.fetch(ctx, ref)
	}
	ctx, cancel := context.WithCancel(context.Background())
	again := make(chan struct{}, 1)
	done := make(chan struct{})

	// On request: an hour between passes otherwise.
	h.r.every = time.Hour
	go func() {
		h.r.run(ctx, func() []ScaleSetConfig { return []ScaleSetConfig{h.cfg} }, again)
		close(done)
	}()
	waitFor(sha('a')) // at start
	set(sha('b'))
	again <- struct{}{}
	waitFor(sha('b'))
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("run didn't stop when its context ended")
	}

	// Periodically, with nobody asking: the new digest appears only after
	// the start-up pass has fetched, so only the timer can find it.
	fetched := func() int {
		regMu.Lock()
		defer regMu.Unlock()
		return h.reg.calls
	}
	before := fetched()
	h.r.every = 50 * time.Millisecond
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	go h.r.run(ctx, func() []ScaleSetConfig { return []ScaleSetConfig{h.cfg} }, nil)
	for deadline := time.Now().Add(5 * time.Second); fetched() == before; {
		if time.Now().After(deadline) {
			t.Fatal("the start-up pass never fetched")
		}
		time.Sleep(time.Millisecond)
	}
	set(sha('c'))
	waitFor(sha('c'))
}

func TestAnImageCopiedToAnotherRepositoryMovesThere(t *testing.T) {
	moved := "ghcr.io/acme/new-images"
	for _, image := range []string{moved + ":latest", moved + "@" + sha('a')} {
		h := newResolverHarness(t)
		if err := h.resolve(); err != nil {
			t.Fatal(err)
		}

		h.cfg.Image = image
		if err := h.resolve(); err != nil {
			t.Fatal(err)
		}
		var recent []string
		_ = json.Unmarshal([]byte(h.row().RecentDigests), &recent)
		if len(recent) != 1 || recent[0] != moved+"@"+sha('a') || h.reg.calls != 2 {
			t.Fatalf("%s: recent %v after %d fetches", image, recent, h.reg.calls)
		}
		// And once there, it's unchanged.
		if err := h.resolve(); err != nil || (strings.Contains(image, "@") && h.reg.calls != 2) {
			t.Fatalf("%s: %v, %d fetches", image, err, h.reg.calls)
		}
	}
}

func TestAQueuedResolutionCannotRollBackTheReloadedImage(t *testing.T) {
	h := newResolverHarness(t)
	old := h.cfg
	h.cfg.Image = "ghcr.io/acme/new-images:latest"
	h.reg.digest = sha('b')
	if err := h.resolve(); err != nil {
		t.Fatal(err)
	}
	h.reg.digest = sha('a')
	calls := h.reg.calls
	if err := h.r.resolve(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	if h.reg.calls != calls || h.row().ImageDigest != sha('b') {
		t.Fatal("a queued old-config resolution overwrote the new image")
	}
}
