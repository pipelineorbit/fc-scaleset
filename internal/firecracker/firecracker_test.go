package firecracker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pipelineorbit/fc-scaleset/internal/network"
)

type recordedRequest struct {
	Method, Path string
	Body         map[string]any
}

// fakeAPI serves Firecracker's API on a Unix socket and records requests.
type fakeAPI struct {
	mu       sync.Mutex
	requests []recordedRequest
	fail     map[string]string
}

func startFakeAPI(t *testing.T, api *fakeAPI) string {
	t.Helper()
	// Unix socket paths are limited to about 100 bytes, so not t.TempDir().
	dir, err := os.MkdirTemp("/tmp", "fc")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "api.sock")
	ln, err := net.Listen("unix", socket)
	require.NoError(t, err)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(data, &body)
		api.mu.Lock()
		api.requests = append(api.requests, recordedRequest{Method: r.Method, Path: r.URL.Path, Body: body})
		fault, failed := api.fail[r.URL.Path]
		api.mu.Unlock()
		if failed {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"fault_message":"` + fault + `"}`))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { srv.Close() })
	return socket
}

func testSpec(t *testing.T) Spec {
	t.Helper()
	slot, err := network.SlotFor(netip.MustParsePrefix("172.16.0.0/16"), "fcs", 3)
	require.NoError(t, err)
	return Spec{ID: "fc-1234abcd", Slot: slot, Metadata: map[string]any{"runner": map[string]string{"jitconfig": "secret"}}}
}

func TestConfigure(t *testing.T) {
	api := &fakeAPI{}
	socket := startFakeAPI(t, api)
	l := NewLauncher(Config{
		VCPUs:         2,
		MemoryMiB:     4096,
		DNS:           []netip.Addr{netip.MustParseAddr("1.1.1.1")},
		ExtraBootArgs: " quiet ",
	})

	require.NoError(t, l.configure(context.Background(), NewClient(socket), testSpec(t)))

	var calls []string
	for _, r := range api.requests {
		calls = append(calls, r.Method+" "+r.Path)
	}
	assert.Equal(t, []string{
		"PUT /machine-config",
		"PUT /boot-source",
		"PUT /drives/rootfs",
		"PUT /network-interfaces/eth0",
		"PUT /entropy",
		"PUT /mmds/config",
		"PUT /mmds",
		"PUT /actions",
	}, calls)

	body := func(path string) map[string]any {
		for _, r := range api.requests {
			if r.Path == path {
				return r.Body
			}
		}
		return nil
	}
	assert.Equal(t, map[string]any{"vcpu_count": 2.0, "mem_size_mib": 4096.0, "smt": false}, body("/machine-config"))
	assert.Equal(t, map[string]any{
		"kernel_image_path": "vmlinux",
		"boot_args":         "console=ttyS0 reboot=k panic=1 pci=off ip=172.16.0.14::172.16.0.13:255.255.255.252:fc-1234abcd:eth0:off:1.1.1.1 quiet",
	}, body("/boot-source"))
	assert.Equal(t, map[string]any{"drive_id": "rootfs", "path_on_host": "rootfs.ext4", "is_root_device": true, "is_read_only": false}, body("/drives/rootfs"))
	assert.Equal(t, map[string]any{"iface_id": "eth0", "host_dev_name": "fcs3", "guest_mac": "06:00:ac:10:00:0e"}, body("/network-interfaces/eth0"))
	assert.Equal(t, map[string]any{"version": "V2", "network_interfaces": []any{"eth0"}}, body("/mmds/config"))
	assert.Equal(t, map[string]any{"runner": map[string]any{"jitconfig": "secret"}}, body("/mmds"))
	assert.Equal(t, map[string]any{"action_type": "InstanceStart"}, body("/actions"))
}

func TestASpecOverridesTheConfig(t *testing.T) {
	api := &fakeAPI{}
	socket := startFakeAPI(t, api)
	l := NewLauncher(Config{VCPUs: 2, MemoryMiB: 4096, ExtraBootArgs: "quiet", DNS: []netip.Addr{netip.MustParseAddr("1.1.1.1")}})
	spec := testSpec(t)
	spec.VCPUs, spec.MemoryMiB, spec.ExtraBootArgs = 8, 32768, "systemd.unified_cgroup_hierarchy=1"

	require.NoError(t, l.configure(context.Background(), NewClient(socket), spec))
	for _, r := range api.requests {
		switch r.Path {
		case "/machine-config":
			assert.Equal(t, map[string]any{"vcpu_count": 8.0, "mem_size_mib": 32768.0, "smt": false}, r.Body)
		case "/boot-source":
			assert.True(t, strings.HasSuffix(r.Body["boot_args"].(string), ":1.1.1.1 systemd.unified_cgroup_hierarchy=1"), r.Body["boot_args"])
		}
	}
}

func TestStartRefusesABinaryWithAnotherName(t *testing.T) {
	l := NewLauncher(Config{FirecrackerBin: "/usr/local/bin/firecracker", JailerBin: "/usr/local/bin/jailer"})
	spec := testSpec(t)
	spec.FirecrackerBin = "/opt/fc/firecracker-v1.18.0"
	_, err := l.Start(context.Background(), spec)
	assert.ErrorContains(t, err, "must be named firecracker")

	// With no binary in the Config, the name is still firecracker.
	bare := NewLauncher(Config{})
	assert.Equal(t, "firecracker", bare.execName())
	_, err = bare.Start(context.Background(), spec)
	assert.ErrorContains(t, err, "must be named firecracker")
}

func TestJailerCommandUsesTheSpecsBinaries(t *testing.T) {
	cfg := Config{FirecrackerBin: "/usr/local/bin/firecracker", JailerBin: "/usr/local/bin/jailer", ChrootBase: "/srv/jail"}
	spec := testSpec(t)
	for name, tc := range map[string]struct {
		cfg                 Config
		firecracker, jailer string
		want                [2]string
	}{
		"the Config's":     {cfg: cfg, want: [2]string{"/usr/local/bin/jailer", "/usr/local/bin/firecracker"}},
		"the Spec's":       {cfg: cfg, firecracker: "/var/lib/fcs/bin/firecracker-1.18.0/firecracker", jailer: "/var/lib/fcs/bin/firecracker-1.18.0/jailer", want: [2]string{"/var/lib/fcs/bin/firecracker-1.18.0/jailer", "/var/lib/fcs/bin/firecracker-1.18.0/firecracker"}},
		"an empty Config":  {firecracker: "/opt/fc/firecracker", jailer: "/opt/fc/jailer", want: [2]string{"/opt/fc/jailer", "/opt/fc/firecracker"}},
		"one of each kind": {cfg: cfg, jailer: "/opt/fc/jailer", want: [2]string{"/opt/fc/jailer", "/usr/local/bin/firecracker"}},
	} {
		s := spec
		s.FirecrackerBin, s.JailerBin = tc.firecracker, tc.jailer
		cmd := NewLauncher(tc.cfg).jailerCommand(s, 10003)
		assert.Equal(t, tc.want[0], cmd.Path, name)
		args := strings.Join(cmd.Args, " ")
		assert.Contains(t, args, "--exec-file "+tc.want[1]+" ", name)
		assert.Contains(t, args, "--id fc-1234abcd --exec-file", name)
		assert.Contains(t, args, "--uid 10003 --gid 10003", name)
	}
}

func TestTailBuffer(t *testing.T) {
	tb := &tailBuffer{max: 8}
	for _, s := range []string{"abc", "defg", "hij"} {
		n, err := tb.Write([]byte(s))
		require.NoError(t, err)
		assert.Equal(t, len(s), n)
	}
	assert.Equal(t, "cdefghij", tb.String())
	_, _ = tb.Write([]byte("0123456789"))
	assert.Equal(t, "23456789", tb.String())
}

func TestStartErrorKeepsTheTailOutOfItsMessage(t *testing.T) {
	err := error(&StartError{Err: errors.New("firecracker exited before its API socket appeared"), tail: "panic: no rootfs"})
	assert.Equal(t, "firecracker exited before its API socket appeared", err.Error())
	var withTail interface{ ConsoleTail() string }
	require.ErrorAs(t, err, &withTail)
	assert.Equal(t, "panic: no rootfs", withTail.ConsoleTail())
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("broken") }

func TestAFailingConsoleStopsNothing(t *testing.T) {
	tb := &tailBuffer{max: 64}
	w := io.MultiWriter(ignoreErrors{failingWriter{}}, tb)
	n, err := w.Write([]byte("still here"))
	require.NoError(t, err)
	assert.Equal(t, 10, n)
	assert.Equal(t, "still here", tb.String())
}

func TestConfigureStopsAtFirstError(t *testing.T) {
	api := &fakeAPI{fail: map[string]string{"/drives/rootfs": "Unable to open the block device"}}
	socket := startFakeAPI(t, api)
	l := NewLauncher(Config{VCPUs: 2, MemoryMiB: 1024})

	err := l.configure(context.Background(), NewClient(socket), testSpec(t))

	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
	assert.Equal(t, "Unable to open the block device", apiErr.Fault)
	assert.Len(t, api.requests, 3)
}

func TestWaitForSocket(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "api.sock")

	exited := make(chan struct{})
	close(exited)
	assert.ErrorContains(t, waitForSocket(context.Background(), path, exited, time.Second), "exited")

	assert.ErrorContains(t, waitForSocket(context.Background(), path, nil, 50*time.Millisecond), "did not appear")

	go func() {
		time.Sleep(50 * time.Millisecond)
		_ = os.WriteFile(path, nil, 0o600)
	}()
	assert.NoError(t, waitForSocket(context.Background(), path, nil, 5*time.Second))
}

func TestFindJailedProcesses(t *testing.T) {
	proc := t.TempDir()
	write := func(pid, cmdline string) {
		require.NoError(t, os.MkdirAll(filepath.Join(proc, pid), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(proc, pid, "cmdline"), []byte(cmdline), 0o644))
	}
	// As jailer v1.18 execs it.
	write("100", "/firecracker\x00--id\x00fc-a\x00--start-time-us\x001\x00--start-time-cpu-us\x002\x00--api-sock\x00/api.sock\x00")
	write("101", "/firecracker\x00--id=fc-b\x00")
	write("102", "bash\x00--id\x00fc-a\x00")
	write("103", "/firecracker\x00--id\x00fc-ab\x00")
	write("104", "/firecracker\x00--api-sock\x00fc-a\x00--id\x00")
	write("self", "/firecracker\x00--id\x00fc-a\x00")

	assert.Equal(t, []int{100}, findJailedProcesses(proc, "firecracker", "fc-a"))
	assert.Equal(t, []int{101}, findJailedProcesses(proc, "firecracker", "fc-b"))
	assert.Empty(t, findJailedProcesses(proc, "firecracker", "fc-c"))
}

func TestPruneLogs(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "fc-old.log")
	recent := filepath.Join(dir, "fc-new.log")
	other := filepath.Join(dir, "notes.txt")
	for _, f := range []string{old, recent, other} {
		require.NoError(t, os.WriteFile(f, nil, 0o644))
	}
	past := time.Now().Add(-8 * 24 * time.Hour)
	require.NoError(t, os.Chtimes(old, past, past))
	require.NoError(t, os.Chtimes(other, past, past))

	require.NoError(t, PruneLogs(dir, 7*24*time.Hour))

	assert.NoFileExists(t, old)
	assert.FileExists(t, recent)
	assert.FileExists(t, other)
	assert.NoError(t, PruneLogs(filepath.Join(dir, "missing"), time.Hour))
}

func TestCappedWriter(t *testing.T) {
	var buf strings.Builder
	w := &cappedWriter{w: &buf, remaining: 10}
	for _, chunk := range []string{"12345", "67890ab", "cd"} {
		n, err := w.Write([]byte(chunk))
		require.NoError(t, err)
		assert.Equal(t, len(chunk), n)
	}
	assert.Equal(t, "1234567890\n[fc-scaleset: console log limit reached; further output dropped]\n", buf.String())
}

func TestStartRejectsInvalidID(t *testing.T) {
	_, err := NewLauncher(Config{}).Start(context.Background(), Spec{ID: "bad id/../x"})
	assert.ErrorContains(t, err, "invalid microVM ID")
	assert.False(t, strings.Contains(err.Error(), "jailer"))
}

func TestWaitGone(t *testing.T) {
	proc := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(proc, "42"), 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(proc, "43"), 0o755))
	go func() {
		time.Sleep(100 * time.Millisecond)
		os.Remove(filepath.Join(proc, "43"))
	}()
	assert.Equal(t, []int{42}, waitGone(context.Background(), proc, []int{42, 43}, 300*time.Millisecond), "42 is stuck")
	assert.Empty(t, waitGone(context.Background(), proc, []int{43}, time.Second))
}
