package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
	"github.com/pipelineorbit/fc-scaleset/internal/image"
)

func TestImageSync(t *testing.T) {
	a := newTestAgent(t, newFakeController(t), "a1")
	host := newHostView(a.cfg)
	store := &image.Store{Dir: filepath.Join(t.TempDir(), "images")}
	inUse := map[string]bool{}
	s := newImageSync(a.Agent, host, store, func() map[string]bool { return inUse })
	// Whether or not this machine has the user.
	s.lookupUser = func() (*syscall.Credential, error) {
		return nil, errors.New("the fcs-image user is missing (host/install.sh creates it)")
	}
	ctx := context.Background()
	ref := "127.0.0.1:1/acme/runner@sha256:" + "ab"
	specs := []agentapi.ImageSpec{{Reference: ref, DiskGiB: []int{40}}}

	// Without the unprivileged user, nothing is prepared, not even as root.
	s.want(agentapi.FirecrackerSpec{}, specs)
	s.sync(ctx)
	st := host.Images()
	require.Len(t, st, 1)
	assert.Equal(t, agentapi.ImageFailed, st[0].State)
	assert.Contains(t, st[0].Error, "the fcs-image user is missing")

	// A registry that isn't there fails the image, which is retried with
	// backoff, not at every sync.
	store.User = &syscall.Credential{Uid: uint32(os.Getuid()), Gid: uint32(os.Getgid())}
	now := time.Now()
	s.now = func() time.Time { return now }
	s.sync(ctx)
	st = host.Images()
	require.Len(t, st, 1)
	assert.Contains(t, st[0].Error, "the fcs-image user is missing", "not retried yet")
	now = now.Add(time.Minute)
	s.sync(ctx)
	st = host.Images()
	require.Len(t, st, 1)
	assert.Equal(t, agentapi.ImageFailed, st[0].State)
	assert.NotContains(t, st[0].Error, "fcs-image", "retried after a minute")
	state := host.images[imageKey{"sha256:ab", 40}]
	assert.Equal(t, 2, state.failures)
	assert.Equal(t, now.Add(2*time.Minute), state.retryAt, "then two")

	// Images that are neither listed nor in use go; those in use stay.
	require.NoError(t, os.MkdirAll(filepath.Join(store.Dir, "sha256-old"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(store.Dir, "sha256-running"), 0o755))
	inUse["sha256:running"] = true
	host.images[imageKey{"sha256:running", 75}] = &imageState{status: agentapi.ImageStatus{State: agentapi.ImageReady}}
	s.want(agentapi.FirecrackerSpec{}, []agentapi.ImageSpec{})
	s.sync(ctx)
	entries, err := os.ReadDir(store.Dir)
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	assert.Equal(t, []string{"sha256-running"}, names)
	_, _, ok := host.prepared("x@sha256:running", 75)
	assert.True(t, ok, "an image in use stays for its runners")
	assert.False(t, host.ImageReady("x@sha256:running", 75), "but takes no new ones")
	assert.False(t, host.ImageReady(ref, 40))
}

func TestFirecrackerFromTheConfiguration(t *testing.T) {
	a := newTestAgent(t, newFakeController(t), "a1")
	dir := t.TempDir()
	bin, jailer := filepath.Join(dir, "firecracker"), filepath.Join(dir, "jailer")
	require.NoError(t, os.WriteFile(bin, []byte("#!/bin/sh\necho 'Firecracker v1.17.2'\n"), 0o755))
	require.NoError(t, os.WriteFile(jailer, []byte("#!/bin/sh\necho 'Jailer v1.17.2'\n"), 0o755))
	a.cfg.Firecracker = FirecrackerConfig{FirecrackerBin: bin, JailerBin: jailer}
	host := newHostView(a.cfg)
	s := newImageSync(a.Agent, host, &image.Store{Dir: t.TempDir()}, func() map[string]bool { return nil })
	s.syncFirecracker(context.Background(), "1.18.0")
	assert.Equal(t, FirecrackerBins{Version: "1.17.2", Firecracker: bin, Jailer: jailer}, host.firecrackerBins(), "the configured binaries win over the pinned release")

	// A jailer that doesn't run is as bad as no Firecracker.
	require.NoError(t, os.Chmod(jailer, 0o644))
	a.cfg.Firecracker = FirecrackerConfig{FirecrackerBin: bin, JailerBin: jailer}
	host.checks = []agentapi.Check{}
	s.syncFirecracker(context.Background(), "")
	assert.Contains(t, host.NotReady(), jailer+" --version failed")
	require.NoError(t, os.Chmod(jailer, 0o755))

	a.cfg.Firecracker = FirecrackerConfig{}
	host.checks = []agentapi.Check{}
	s.syncFirecracker(context.Background(), "1.19.0")
	assert.Contains(t, host.NotReady(), "doesn't know Firecracker 1.19.0's SHA-256")
}

func TestImagesOfTakenRunnersAreKept(t *testing.T) {
	a := newTestAgent(t, newFakeController(t), "a1")
	host := newHostView(a.cfg)
	store := &image.Store{Dir: filepath.Join(t.TempDir(), "images")}
	var s *imageSync
	inUse := map[string]bool{}
	s = newImageSync(a.Agent, host, store, func() map[string]bool {
		// By the time the runners' images are asked for, a dropped image
		// takes no new runners.
		assert.False(t, host.ImageReady("x@sha256:queued", 40), "draining")
		return inUse
	})
	for _, d := range []string{"sha256:queued", "sha256:dropped"} {
		require.NoError(t, os.MkdirAll(filepath.Join(store.Dir, strings.ReplaceAll(d, ":", "-")), 0o755))
		host.images[imageKey{d, 40}] = &imageState{status: agentapi.ImageStatus{State: agentapi.ImageReady}, kernel: "/k", rootfs: "/r"}
	}
	// A runner was taken for this image, and waits for a launch slot.
	inUse["sha256:queued"] = true
	s.want(agentapi.FirecrackerSpec{}, []agentapi.ImageSpec{})
	s.sync(context.Background())
	_, _, ok := host.prepared("x@sha256:queued", 40)
	assert.True(t, ok, "the queued runner still boots from it")
	assert.False(t, host.ImageReady("x@sha256:queued", 40), "but no new runner takes it")
	_, err := os.Stat(filepath.Join(store.Dir, "sha256-queued"))
	assert.NoError(t, err)
	_, err = os.Stat(filepath.Join(store.Dir, "sha256-dropped"))
	assert.True(t, os.IsNotExist(err))
}

func TestImagesNeedRoomAndTheUser(t *testing.T) {
	a := newTestAgent(t, newFakeController(t), "a1")
	host := newHostView(a.cfg)
	store := &image.Store{Dir: filepath.Join(t.TempDir(), "images")}
	s := newImageSync(a.Agent, host, store, func() map[string]bool { return nil })
	// The image is in the store already: a copy of its 3 GiB root file
	// system needs 3 GiB.
	digest := "sha256:ab"
	dir := filepath.Join(store.Dir, "sha256-ab")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, image.RootfsFile), nil, 0o644))
	require.NoError(t, os.Truncate(filepath.Join(dir, image.RootfsFile), 3<<30))

	// The user didn't exist at start, but does now.
	lookups := 0
	s.lookupUser = func() (*syscall.Credential, error) {
		lookups++
		return &syscall.Credential{Uid: uint32(os.Getuid()), Gid: uint32(os.Getgid())}, nil
	}
	s.freeGiB = func() int { return 2 }
	s.want(agentapi.FirecrackerSpec{}, []agentapi.ImageSpec{{Reference: "127.0.0.1:1/x@" + digest, DiskGiB: []int{40}}})
	s.sync(context.Background())
	st := host.Images()
	require.Len(t, st, 1)
	assert.Equal(t, "no space: needs 3 GiB, 2 GiB free", st[0].Error)
	assert.Equal(t, 1, lookups)
	assert.NotNil(t, store.User, "looked up once it exists")
}

func TestAConfiguredFirecrackerThatDoesntRun(t *testing.T) {
	a := newTestAgent(t, newFakeController(t), "a1")
	a.cfg.Firecracker = FirecrackerConfig{FirecrackerBin: filepath.Join(t.TempDir(), "missing"), JailerBin: "/opt/jailer"}
	host := newHostView(a.cfg)
	host.checks = []agentapi.Check{}
	s := newImageSync(a.Agent, host, &image.Store{Dir: t.TempDir()}, func() map[string]bool { return nil })
	s.syncFirecracker(context.Background(), "")
	assert.Contains(t, host.NotReady(), "--version failed")
}
