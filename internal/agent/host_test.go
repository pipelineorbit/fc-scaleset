package agent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
)

func TestAllocatable(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Reserved = Reserved{MemoryMiB: 4096, VCPUs: 1}
	cfg.CPUOvercommit, cfg.DiskOvercommit = 2, 1
	// A Hetzner AX41: 12 threads, 62 GiB, a 436 GiB file system.
	got := allocatable(&cfg, 12, 63488, 436, 30, 16384)
	assert.Equal(t, Resources{VCPUs: 23, MemoryMiB: 59392, DiskGiB: 385, MicroVMs: 16384}, got)

	cfg.MaxMicroVMs = 8
	assert.Equal(t, 8, allocatable(&cfg, 12, 63488, 436, 30, 16384).MicroVMs)
	assert.Equal(t, Resources{MicroVMs: 8}, allocatable(&cfg, 0, 1024, 5, 30, 16384), "never negative")
}

func TestFirecrackerIsReportedAsACheck(t *testing.T) {
	cfg := DefaultConfig()
	h := newHostView(&cfg)
	check := func() agentapi.Check {
		cs := h.Host().Checks
		return cs[len(cs)-1]
	}
	assert.Equal(t, agentapi.Check{Name: "firecracker", Message: "not installed yet"}, check())
	h.firecrackerErr = "this agent doesn't know Firecracker 1.19.0's SHA-256"
	assert.Equal(t, agentapi.Check{Name: "firecracker", Message: h.firecrackerErr}, check())
	h.firecrackerErr, h.firecracker = "", FirecrackerBins{Version: "1.18.0"}
	assert.Equal(t, agentapi.Check{Name: "firecracker", OK: true, Message: "1.18.0"}, check())
}

func TestMeminfo(t *testing.T) {
	path := filepath.Join(t.TempDir(), "meminfo")
	require.NoError(t, os.WriteFile(path, []byte("MemTotal:       65769984 kB\nMemFree:         1048576 kB\nMemAvailable:   64000000 kB\nHugePages_Total:       0\n"), 0o644))
	mem := meminfo(path)
	assert.Equal(t, int64(65769984)<<10, mem["MemTotal"])
	assert.Equal(t, 64228, int(mem["MemTotal"]>>20), "MiB")
}

func TestJailUIDsFree(t *testing.T) {
	dir := t.TempDir()
	passwd := filepath.Join(dir, "passwd")
	require.NoError(t, os.WriteFile(passwd, []byte("root:x:0:0::/root:/bin/bash\nfcs-image:x:999:999::/:/usr/sbin/nologin\n"), 0o644))
	assert.NoError(t, jailUIDsFree(10000, 16384, passwd))
	require.NoError(t, os.WriteFile(passwd, []byte("dev:x:10007:10007::/home/dev:/bin/bash\n"), 0o644))
	assert.ErrorContains(t, jailUIDsFree(10000, 16384, passwd), "dev with ID 10007")
}

func TestHostViewReadiness(t *testing.T) {
	cfg := DefaultConfig()
	h := newHostView(&cfg)
	assert.Equal(t, "its checks haven't run yet", h.NotReady())
	h.checks = []agentapi.Check{{Name: "kvm", OK: true}, {Name: "tools", Message: "missing e2fsck"}}
	assert.Equal(t, "tools: missing e2fsck", h.NotReady())
	h.checks[1].OK = true
	assert.Equal(t, "Firecracker isn't installed yet", h.NotReady())
	h.firecracker = FirecrackerBins{Version: "1.18.0"}
	assert.Empty(t, h.NotReady())

	ref := "ghcr.io/acme/runner@sha256:3b1f"
	h.images[imageKey{"sha256:3b1f", 40}] = &imageState{status: agentapi.ImageStatus{Digest: "sha256:3b1f", DiskGiB: 40, State: agentapi.ImagePulling}}
	assert.False(t, h.ImageReady(ref, 40))
	h.images[imageKey{"sha256:3b1f", 40}] = &imageState{status: agentapi.ImageStatus{Digest: "sha256:3b1f", DiskGiB: 40, State: agentapi.ImageReady}, kernel: "/k", rootfs: "/r"}
	assert.True(t, h.ImageReady(ref, 40))
	assert.False(t, h.ImageReady(ref, 75), "only at the sizes prepared")
	kernel, rootfs, ok := h.prepared(ref, 40)
	assert.True(t, ok)
	assert.Equal(t, "/k", kernel)
	assert.Equal(t, "/r", rootfs)
}
