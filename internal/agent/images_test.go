package agent

import (
	"context"
	"os"
	"path/filepath"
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
	assert.True(t, host.ImageReady("x@sha256:running", 75), "an image in use stays ready")
	assert.False(t, host.ImageReady(ref, 40))
}

func TestFirecrackerFromTheConfiguration(t *testing.T) {
	a := newTestAgent(t, newFakeController(t), "a1")
	bin := filepath.Join(t.TempDir(), "firecracker")
	require.NoError(t, os.WriteFile(bin, []byte("#!/bin/sh\necho 'Firecracker v1.17.2'\n"), 0o755))
	a.cfg.Firecracker = FirecrackerConfig{FirecrackerBin: bin, JailerBin: "/opt/jailer"}
	host := newHostView(a.cfg)
	s := newImageSync(a.Agent, host, &image.Store{Dir: t.TempDir()}, func() map[string]bool { return nil })
	s.syncFirecracker(context.Background(), "1.18.0")
	assert.Equal(t, FirecrackerBins{Version: "1.17.2", Firecracker: bin, Jailer: "/opt/jailer"}, host.firecrackerBins(), "the configured binaries win over the pinned release")

	a.cfg.Firecracker = FirecrackerConfig{}
	host.checks = []agentapi.Check{}
	s.syncFirecracker(context.Background(), "1.19.0")
	assert.Contains(t, host.NotReady(), "doesn't know Firecracker 1.19.0's SHA-256")
}
