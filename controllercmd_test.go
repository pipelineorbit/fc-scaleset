package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/pipelineorbit/fc-scaleset/internal/controller"
)

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestAJoinTokenThatCantBeShownFails(t *testing.T) {
	tok := controller.JoinTokenResponse{ID: "abc", Token: "fcs1.abc.not-a-real-secret.ca", ExpiresAt: time.Unix(0, 0)}
	for _, asJSON := range []bool{false, true} {
		err := printJoinToken(brokenWriter{}, io.Discard, tok, asJSON)
		if err == nil || !strings.Contains(err.Error(), "join token abc was made but couldn't be shown") {
			t.Fatalf("json=%v: got %v", asJSON, err)
		}
		if strings.Contains(err.Error(), tok.Token) {
			t.Fatal("the error holds the token")
		}
	}
	var out bytes.Buffer
	if err := printJoinToken(&out, io.Discard, tok, false); err != nil || out.String() != tok.Token+"\n" {
		t.Fatalf("%q %v", out.String(), err)
	}
}

func TestControllerCommand(t *testing.T) {
	var got []ControllerConfig
	a := defaultActions()
	a.controller = func(_ context.Context, c ControllerConfig) error { got = append(got, c); return nil }
	for _, args := range [][]string{
		{"controller"},
		{"controller", "--config", "/tmp/c.yaml", "--admin-socket", "/tmp/c/c.sock", "--log-format", "json"},
	} {
		cmd := newCommand(a)
		cmd.SetArgs(args)
		require.NoError(t, cmd.Execute())
	}
	require.Len(t, got, 2)
	assert.Equal(t, "/etc/fc-scaleset/controller.yaml", got[0].ConfigFile)
	assert.Equal(t, controller.DefaultAdminSocket, got[0].AdminSocket)
	assert.Equal(t, "/tmp/c.yaml", got[1].ConfigFile)
	assert.Equal(t, "/tmp/c/c.sock", got[1].AdminSocket)
	assert.Equal(t, "json", got[1].LogFormat)
}

func TestCtlCommands(t *testing.T) {
	var tokens, servers []CtlConfig
	a := defaultActions()
	a.ctlJoinToken = func(_ context.Context, c CtlConfig) error { tokens = append(tokens, c); return nil }
	a.ctlServers = func(_ context.Context, c CtlConfig) error { servers = append(servers, c); return nil }
	for _, args := range [][]string{
		{"ctl", "join-token", "create"},
		{"ctl", "--admin-socket", "/tmp/c.sock", "join-token", "create", "--labels", "zone=fsn1,pool=big", "--dedicated", "pool", "--uses", "3", "--ttl", "7d", "--json"},
		{"ctl", "servers"},
		{"ctl", "servers", "--json", "--admin-socket", "/tmp/c.sock"},
	} {
		cmd := newCommand(a)
		cmd.SetArgs(args)
		require.NoError(t, cmd.Execute(), args)
	}
	require.Len(t, tokens, 2)
	assert.Equal(t, CtlConfig{AdminSocket: controller.DefaultAdminSocket, Uses: 1, TTL: "1h", Timeout: 2 * time.Hour}, tokens[0])
	assert.Equal(t, CtlConfig{AdminSocket: "/tmp/c.sock", Labels: []string{"zone=fsn1", "pool=big"}, Dedicated: []string{"pool"}, Uses: 3, TTL: "7d", JSON: true, Timeout: 2 * time.Hour}, tokens[1])
	require.Len(t, servers, 2)
	assert.Equal(t, CtlConfig{AdminSocket: controller.DefaultAdminSocket, Uses: 1, TTL: "1h", Timeout: 2 * time.Hour}, servers[0])
	assert.Equal(t, "/tmp/c.sock", servers[1].AdminSocket)
	assert.True(t, servers[1].JSON)

	// Labels are key=value, checked before the controller is asked.
	err := ctlJoinToken(context.Background(), CtlConfig{AdminSocket: "/nonexistent/c.sock", Labels: []string{"zone"}, Uses: 1, TTL: "1h"})
	require.ErrorContains(t, err, `label "zone" isn't key=value`)
}

func TestCtlServerAndJoinTokenCommands(t *testing.T) {
	var got []CtlConfig
	record := func(_ context.Context, c CtlConfig) error { got = append(got, c); return nil }
	a := defaultActions()
	a.ctlServer, a.ctlJoinTokens, a.ctlJoinTokenDelete = record, record, record
	for _, args := range [][]string{
		{"ctl", "server", "cordon", "fsn1-01"},
		{"ctl", "server", "drain", "fsn1-02", "--wait", "--timeout", "30m"},
		{"ctl", "server", "uncordon", "fsn1-03"},
		{"ctl", "join-token", "list", "--json"},
		{"ctl", "join-token", "delete", "abc123"},
	} {
		cmd := newCommand(a)
		cmd.SetArgs(args)
		require.NoError(t, cmd.Execute(), args)
	}
	require.Len(t, got, 5)
	assert.Equal(t, [2]string{"fsn1-01", "cordon"}, [2]string{got[0].Target, got[0].Action})
	assert.Equal(t, [2]string{"fsn1-02", "drain"}, [2]string{got[1].Target, got[1].Action})
	assert.True(t, got[1].Wait)
	assert.Equal(t, 30*time.Minute, got[1].Timeout)
	assert.Equal(t, [2]string{"fsn1-03", "uncordon"}, [2]string{got[2].Target, got[2].Action})
	assert.True(t, got[3].JSON)
	assert.Equal(t, "abc123", got[4].Target)

	// A server name is required.
	cmd := newCommand(a)
	cmd.SetArgs([]string{"ctl", "server", "drain"})
	cmd.SetErr(io.Discard)
	require.Error(t, cmd.Execute())
}

func TestDrainWaitsUntilTheServerIsEmpty(t *testing.T) {
	dir, err := os.MkdirTemp("", "fcs")
	require.NoError(t, err)
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "c.sock")
	ln, err := net.Listen("unix", socket)
	require.NoError(t, err)
	var polls atomic.Int32
	drained := false
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/servers/fsn1-01/drain":
			drained = true
			_, _ = w.Write([]byte(`{}`))
		case "/servers/fsn1-01/runners":
			if polls.Add(1) < 3 {
				_, _ = w.Write([]byte(`[{"name":"fc-1","scaleSet":"linux","phase":"busy"}]`))
				return
			}
			_, _ = w.Write([]byte(`[]`))
		default:
			http.NotFound(w, r)
		}
	})}
	go srv.Serve(ln)
	defer srv.Close()
	drainPoll = 10 * time.Millisecond
	defer func() { drainPoll = 5 * time.Second }()

	c := CtlConfig{AdminSocket: socket, Target: "fsn1-01", Action: "drain", Wait: true, Timeout: time.Minute}
	require.NoError(t, ctlServer(context.Background(), c))
	require.True(t, drained)
	require.EqualValues(t, 3, polls.Load())

	// It gives up after its timeout.
	polls.Store(-1000)
	c.Timeout = 50 * time.Millisecond
	require.ErrorContains(t, ctlServer(context.Background(), c), "still had 1 runners after 50ms")
}

func TestAnInterruptedDrainWaitSaysSo(t *testing.T) {
	dir, err := os.MkdirTemp("", "fcs")
	require.NoError(t, err)
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "c.sock")
	ln, err := net.Listen("unix", socket)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/servers/s/runners" {
			// Interrupted while the runners are being listed.
			cancel()
			<-r.Context().Done()
			return
		}
		_, _ = w.Write([]byte(`{}`))
	})}
	go srv.Serve(ln)
	defer srv.Close()
	err = ctlServer(ctx, CtlConfig{AdminSocket: socket, Target: "s", Action: "drain", Wait: true, Timeout: time.Hour})
	require.ErrorIs(t, err, context.Canceled)
	require.NotContains(t, err.Error(), "after 1h")
}

func TestCtlViewCommands(t *testing.T) {
	var got []CtlConfig
	record := func(_ context.Context, c CtlConfig) error { got = append(got, c); return nil }
	a := defaultActions()
	a.ctlStatus, a.ctlScaleSets, a.ctlRunners = record, record, record
	for _, args := range [][]string{
		{"ctl", "status", "--json"},
		{"ctl", "scalesets"},
		{"ctl", "runners", "--scale-set", "linux", "--server", "fsn1-01"},
	} {
		cmd := newCommand(a)
		cmd.SetArgs(args)
		require.NoError(t, cmd.Execute(), args)
	}
	require.Len(t, got, 3)
	assert.True(t, got[0].JSON)
	assert.Equal(t, "linux", got[2].ScaleSet)
	assert.Equal(t, "fsn1-01", got[2].Server)

	assert.Equal(t, "1 pending, 2 busy", phasesText(map[string]int64{"busy": 2, "pending": 1, "terminated": 9}))
	assert.Equal(t, "none", phasesText(nil))
	assert.Equal(t, "listening; breakers open on a,b", scaleSetState(controller.ScaleSetInfo{Listening: true, BreakersOpenOn: []string{"a", "b"}}))
	assert.Equal(t, "removed", scaleSetState(controller.ScaleSetInfo{Removed: true, Listening: true}))
	assert.Equal(t, "removed, draining", scaleSetState(controller.ScaleSetInfo{Removed: true, Phases: map[string]int64{"busy": 1}}))
	assert.Equal(t, "5ba2cbcecf2d", shortDigest("sha256:5ba2cbcecf2dbdcd686f71a7ba1823414ee90815d2150c0ba96052e8742e5d58"))
}

func TestStatusFindsWarningsBehindManyEvents(t *testing.T) {
	dir, err := os.MkdirTemp("", "fcs")
	require.NoError(t, err)
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "c.sock")
	ln, err := net.Listen("unix", socket)
	require.NoError(t, err)
	// 450 events, newest first: one warning behind 300 info events, then
	// one more than a day old.
	var all []controller.EventInfo
	now := time.Now()
	for i := range 450 {
		e := controller.EventInfo{ID: fmt.Sprintf("%04d", 1000-i), At: now.Add(-time.Duration(i) * time.Minute), Severity: "info", Kind: "x"}
		switch i {
		case 300:
			e.Severity, e.Kind = "warning", "server-lost"
		case 449:
			e.Severity, e.Kind, e.At = "warning", "old", now.Add(-25*time.Hour)
		}
		all = append(all, e)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		before := r.URL.Query().Get("before")
		var page []controller.EventInfo
		for _, e := range all {
			if (before == "" || e.ID < before) && len(page) < limit {
				page = append(page, e)
			}
		}
		_ = json.NewEncoder(w).Encode(page)
	})}
	go srv.Serve(ln)
	defer srv.Close()
	problems, err := recentProblems(context.Background(), controller.NewAdminClient(socket))
	require.NoError(t, err)
	require.Len(t, problems, 1)
	require.Equal(t, "server-lost", problems[0].Kind)
}

func TestEventTextIsMadeSafeForATerminal(t *testing.T) {
	assert.Equal(t, "duplicate layer type application/x evil[31m", printable("duplicate layer type application/x\x1b[2J\x1b]0;pwned\x07\nevil\u009b[31m"))
}

func TestCtlChangeCommands(t *testing.T) {
	var got []CtlConfig
	record := func(_ context.Context, c CtlConfig) error { got = append(got, c); return nil }
	a := defaultActions()
	a.ctlServerLabel, a.ctlServerDelete, a.ctlRunnerStop, a.ctlScaleSetPause = record, record, record, record
	a.ctlScaleSetRemove = record
	for _, args := range [][]string{
		{"ctl", "server", "label", "fsn1-01", "pool=big", "zone-", "--dedicated", "pool"},
		{"ctl", "server", "label", "fsn1-02", "--dedicated", ""},
		{"ctl", "server", "delete", "fsn1-03", "--force"},
		{"ctl", "runner", "stop", "fc-1"},
		{"ctl", "scaleset", "pause", "linux"},
		{"ctl", "scaleset", "resume", "linux"},
		{"ctl", "scaleset", "delete", "linux"},
		{"ctl", "scaleset", "forget", "linux"},
	} {
		cmd := newCommand(a)
		cmd.SetArgs(args)
		require.NoError(t, cmd.Execute(), args)
	}
	require.Len(t, got, 8)
	assert.Equal(t, "fsn1-01", got[0].Target)
	assert.Equal(t, []string{"pool=big", "zone-"}, got[0].LabelArgs)
	assert.True(t, got[0].SetDedicated)
	assert.Equal(t, []string{"pool"}, got[0].Dedicated)
	assert.True(t, got[1].SetDedicated)
	assert.True(t, got[2].Force)
	assert.Equal(t, "fc-1", got[3].Target)
	assert.Equal(t, "linux", got[4].Target)
	assert.Equal(t, "pause", got[4].Action)
	assert.Equal(t, "resume", got[5].Action)
	assert.Equal(t, "delete", got[6].Action)
	assert.Equal(t, "linux", got[6].Target)
	assert.Equal(t, "forget", got[7].Action)

	// Nothing to change is an error.
	cmd := newCommand(a)
	cmd.SetArgs([]string{"ctl", "server", "label", "fsn1-01"})
	require.Error(t, cmd.Execute())

	set, remove, err := parseLabelArgs([]string{"a=b", "c-", "d="})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"a": "b", "d": ""}, set)
	assert.Equal(t, []string{"c"}, remove)
	_, _, err = parseLabelArgs([]string{"oops"})
	require.Error(t, err)
}

func TestCheckConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "controller.yaml")
	write := func(version, extra string) {
		raw, err := os.ReadFile("host/controller.yaml.example")
		require.NoError(t, err)
		raw = regexp.MustCompile(`(?m)^  version:.*$`).ReplaceAll(raw, []byte("  version: "+version))
		raw = regexp.MustCompile(`(?m)^stateDir:.*$`).ReplaceAll(raw, []byte("stateDir: "+filepath.Join(dir, "state")))
		require.NoError(t, os.WriteFile(path, append(raw, extra...), 0o644))
	}
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		cmd := newCommand(defaultActions())
		cmd.SetOut(&out)
		cmd.SetArgs(append([]string{"controller", "check-config", "--config", path}, args...))
		err := cmd.Execute()
		return out.String(), err
	}
	current := versions()["FIRECRACKER_VERSION"]

	write(current, "")
	out, err := run()
	require.NoError(t, err)
	assert.Contains(t, out, "controller.yaml is valid for fc-scaleset")
	out, err = run("--print-state-dir")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(dir, "state")+"\n", out, "for the installer")

	// What an upgraded controller would refuse on its start.
	write("1.0.0", "")
	_, err = run()
	assert.ErrorContains(t, err, "firecracker.version 1.0.0 isn't a release this build knows")

	password := filepath.Join(dir, "password")
	write(current, "web:\n  passwordFile: "+password+"\n")
	require.NoError(t, os.WriteFile(password, []byte("not-a-hash\n"), 0o600))
	_, err = run()
	assert.ErrorContains(t, err, "bcrypt hash", "checked on the start, not only for being readable")
	hash, err := bcrypt.GenerateFromPassword([]byte("not-a-real-password"), bcrypt.MinCost)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(password, hash, 0o600))
	_, err = run()
	require.NoError(t, err)

	// A scale set's credentials, which the controller turns into a client on
	// its start.
	token := filepath.Join(dir, "token")
	write(current, "")
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	raw = []byte(strings.NewReplacer(
		"github: []\n", "github:\n  - {name: acme, tokenFile: "+token+"}\n",
		"scaleSets: []\n", "scaleSets:\n  - {name: fc, url: https://github.com/acme, github: acme, maxRunners: 1, vcpus: 2, memoryMiB: 4096, diskGiB: 20}\n",
	).Replace(string(raw)))
	require.NoError(t, os.WriteFile(path, raw, 0o644))
	require.NoError(t, os.WriteFile(token, []byte(" \n"), 0o600))
	_, err = run()
	assert.ErrorContains(t, err, "scale set fc: github acme tokenFile is empty")
	require.NoError(t, os.WriteFile(token, []byte("not-a-real-token\n"), 0o600))
	_, err = run()
	require.NoError(t, err)
}
