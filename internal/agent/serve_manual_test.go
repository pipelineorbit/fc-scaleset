//go:build manual

package agent

// A manual test of the whole agent on a real server, against the fake
// controller: root, KVM, nftables, the fcs-image user, and a JIT config for
// a real runner in FCS_TEST_JITCONFIG. CI never builds it.
//
// The JIT config is a secret: export it in the shell, and let sudo keep it,
// rather than put it on a command line.
//
//	go test -c -tags manual -o agent.test ./internal/agent
//	read -rs FCS_TEST_JITCONFIG && export FCS_TEST_JITCONFIG
//	export FCS_TEST_IMAGE=ghcr.io/...@sha256:... FCS_TEST_FIRECRACKER_SHA256=...
//	sudo --preserve-env=FCS_TEST_JITCONFIG,FCS_TEST_IMAGE,FCS_TEST_FIRECRACKER_SHA256 \
//	  ./agent.test -test.run TestServeOnARealServer -test.v

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
)

func TestServeOnARealServer(t *testing.T) {
	jit, img := os.Getenv("FCS_TEST_JITCONFIG"), os.Getenv("FCS_TEST_IMAGE")
	if jit == "" || img == "" {
		t.Skip("set FCS_TEST_JITCONFIG and FCS_TEST_IMAGE")
	}
	f := newFakeController(t)
	f.firecracker = agentapi.FirecrackerSpec{Version: "1.18.0"}
	f.images = []agentapi.ImageSpec{{Reference: img, DiskGiB: []int{20}}}

	dir := t.TempDir()
	cfg := DefaultConfig()
	cfg.Controller = f.srv.URL
	cfg.Name = "manual"
	// Not under the test's own temporary directory: fcs-image must be able
	// to reach the images, as under /var/lib.
	cfg.StateDir = "/var/lib/fcs-manual-test"
	require.NoError(t, os.RemoveAll(cfg.StateDir))
	t.Cleanup(func() { os.RemoveAll(cfg.StateDir) })
	cfg.JoinTokenFile = filepath.Join(dir, "join-token")
	cfg.Network.TapPrefix = "fcm"
	cfg.Network.Subnet = "172.31.0.0/24"
	cfg.JailUIDBase = 40000
	require.NoError(t, cfg.Validate())
	require.NoError(t, os.WriteFile(cfg.JoinTokenFile, []byte(f.newJoinToken(1, nil).String()), 0o600))
	a := New(&cfg, slog.New(slog.NewTextHandler(os.Stderr, nil)), "manual", Releases{"1.18.0": os.Getenv("FCS_TEST_FIRECRACKER_SHA256")})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Serve(ctx) }()
	// Whatever fails below, the agent stops its microVMs before the state
	// directory goes (cleanups run last-in, first-out).
	stopped := false
	t.Cleanup(func() {
		if stopped {
			return
		}
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Minute):
			t.Error("the agent didn't stop")
		}
	})
	server := func() *fakeServer {
		for range 100 {
			if s := f.server("manual"); s != nil && s.run != nil {
				return s
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatal("the agent didn't connect")
		return nil
	}()

	state := func(name string) agentapi.MicroVM {
		st, _ := f.lastReport(server.id)
		for _, m := range st.MicroVMs {
			if m.Name == name {
				return m
			}
		}
		return agentapi.MicroVM{}
	}
	wait := func(what string, timeout time.Duration, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(timeout)
		for !cond() {
			if time.Now().After(deadline) {
				st, _ := f.lastReport(server.id)
				t.Fatalf("%s: timed out; last report: %+v\nhost: %s\nimages: %s", what, st.MicroVMs, st.Host, st.Images)
			}
			time.Sleep(time.Second)
		}
		t.Logf("%s", what)
	}

	// The controller only places runners on a server that's ready, with
	// the image ready.
	wait("the server is ready", 15*time.Minute, func() bool {
		st, ok := f.lastReport(server.id)
		if !ok {
			return false
		}
		var host agentapi.Host
		var images []agentapi.ImageStatus
		if json.Unmarshal(st.Host, &host) != nil || json.Unmarshal(st.Images, &images) != nil {
			return false
		}
		for _, c := range host.Checks {
			if !c.OK {
				return false
			}
		}
		return host.Firecracker.Version == "1.18.0" && len(images) == 1 && images[0].State == agentapi.ImageReady
	})
	st, _ := f.lastReport(server.id)
	t.Logf("host: %s", st.Host)

	f.assign(server.id, agentapi.Assignment{
		Name: "fc-manual-1", ScaleSet: "manual", Image: img,
		VCPUs: 2, MemoryMiB: 4096, DiskGiB: 20, JITConfig: jit,
	})
	wait("the runner is listening", 10*time.Minute, func() bool { return state("fc-manual-1").Listening })

	f.update("fc-manual-1", func(a *agentapi.Assignment) { a.Desired = agentapi.DesiredStopped; a.Phase = agentapi.PhaseStopping })
	wait("the microVM stopped", 2*time.Minute, func() bool { return state("fc-manual-1").State == agentapi.VMExited })
	t.Logf("exit: %s", state("fc-manual-1").Exit)

	cancel()
	stopped = true
	require.NoError(t, <-done)
}
