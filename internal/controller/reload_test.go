package controller

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/stretchr/testify/require"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
	"github.com/pipelineorbit/fc-scaleset/internal/pki"
	"github.com/pipelineorbit/fc-scaleset/internal/store"
	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
)

type reloadRequest struct {
	cfg *Config
	err error
}

type reloadHarness struct {
	*e2eController
	cfg     *Config
	workers *workerSupervisor
	hup     chan os.Signal
	load    chan reloadRequest
	st      *store.Store
}

func cloneConfig(t *testing.T, cfg *Config) *Config {
	t.Helper()
	raw, err := json.Marshal(cfg)
	require.NoError(t, err)
	var out Config
	require.NoError(t, json.Unmarshal(raw, &out))
	return &out
}

func newReloadHarness(t *testing.T, configure ...func(*Options)) *reloadHarness {
	h := &reloadHarness{hup: make(chan os.Signal, 1), load: make(chan reloadRequest, 1)}
	ready := make(chan *workerSupervisor, 1)
	h.e2eController = startControllerWith(t, func(cfg *Config) { h.cfg = cloneConfig(t, cfg) }, func(o *Options) {
		o.Reload = h.hup
		o.LoadConfig = func() (*Config, error) {
			request := <-h.load
			return request.cfg, request.err
		}
		o.beforeAdminServe = func(s *workerSupervisor) { ready <- s }
		fake := o.newGitHub
		o.newGitHub = func(g GitHubConfig, url string) (gitHubAPI, string, error) {
			// Exercise the real key, token and CA loading, but no network.
			_, ca, err := newGitHubClient(g, url, "test", o.Logger)
			if err != nil {
				return nil, "", err
			}
			gh, _, err := fake(g, url)
			return gh, ca, err
		}
		for _, change := range configure {
			change(o)
		}
	})
	h.workers = <-ready
	h.st = h.workers.get("linux").store
	require.Eventually(t, func() bool { return h.workers.listening("linux") }, 5*time.Second, time.Millisecond)
	return h
}

func TestReloadRechecksIdentityAfterStoppingItsWorker(t *testing.T) {
	var inject atomic.Bool
	var h *reloadHarness
	h = newReloadHarness(t, func(o *Options) {
		makeClient := o.newGitHub
		o.newGitHub = func(g GitHubConfig, url string) (gitHubAPI, string, error) {
			if inject.CompareAndSwap(true, false) {
				err := h.st.Tx(context.Background(), func(q *db.Queries) error {
					ctx := context.Background()
					const name = "fc-between-validations"
					if err := q.InsertRunner(ctx, db.InsertRunnerParams{
						Name: name, ScaleSet: "linux", VCPUs: 2, MemoryMiB: 4096, DiskGiB: 20, CreatedAt: 1,
					}); err != nil {
						return err
					}
					if _, err := q.MarkRegistering(ctx, db.MarkRegisteringParams{Name: name, Now: 1}); err != nil {
						return err
					}
					if _, err := q.MarkStarting(ctx, db.MarkStartingParams{Name: name, Now: 1}); err != nil {
						return err
					}
					_, err := q.MarkBusy(ctx, db.MarkBusyParams{Name: name, Now: 1})
					return err
				})
				if err != nil {
					return nil, "", err
				}
			}
			return makeClient(g, url)
		}
	})
	_, err := h.admin.PauseScaleSet(context.Background(), "linux", true)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		rows, err := h.st.Read.ListRunners(context.Background(), "linux")
		require.NoError(t, err)
		return len(rows) == 0
	}, 5*time.Second, time.Millisecond)
	w := h.workers.get("linux")
	next := cloneConfig(t, h.cfg)
	next.ScaleSets[0].RunnerGroup = "other"
	inject.Store(true)
	h.reload(next, nil, "configuration-reload-failed")
	require.Same(t, w, h.workers.get("linux"), "the old worker must be republished after final validation fails")
	require.Equal(t, h.cfg.ScaleSets[0], w.config())
	row, err := h.st.Read.GetScaleSet(context.Background(), "linux")
	require.NoError(t, err)
	var stored ScaleSetConfig
	require.NoError(t, json.Unmarshal([]byte(row.Config), &stored))
	require.Equal(t, h.cfg.ScaleSets[0], stored)
	require.NotZero(t, row.Paused)
}

func (h *reloadHarness) events(kind string) []db.Event {
	h.t.Helper()
	events, err := h.st.Read.ListEvents(context.Background(), db.ListEventsParams{Before: "~", PageSize: 100})
	require.NoError(h.t, err)
	var out []db.Event
	for _, ev := range events {
		if ev.Kind == kind {
			out = append(out, ev)
		}
	}
	return out
}

func (h *reloadHarness) reload(next *Config, loadErr error, want string) {
	h.t.Helper()
	n := len(h.events(want))
	h.load <- reloadRequest{cfg: next, err: loadErr}
	h.hup <- syscall.SIGHUP
	require.Eventually(h.t, func() bool { return len(h.events(want)) > n }, 10*time.Second, time.Millisecond)
	h.workers.changeMu.Lock()
	h.workers.changeMu.Unlock()
	if loadErr == nil && want == "configuration-reloaded" {
		h.cfg = cloneConfig(h.t, next)
	}
}

func (h *reloadHarness) pending() []db.Runner {
	h.t.Helper()
	rows, err := h.st.Read.PendingRunners(context.Background())
	require.NoError(h.t, err)
	return rows
}

func TestReloadUpdatesLimitsShapeAndListenerWithoutRestartingIt(t *testing.T) {
	h := newReloadHarness(t)
	w := h.workers.get("linux")
	require.Eventually(t, func() bool { return len(h.pending()) == 1 }, 5*time.Second, time.Millisecond)
	old := h.pending()[0]
	next := cloneConfig(t, h.cfg)
	ss := &next.ScaleSets[0]
	ss.MinRunners, ss.MaxRunners = 2, 5
	ss.DiskGiB, ss.MemoryMiB, ss.BootArgs = 30, 6144, "quiet"
	ss.ServerLabels, ss.Labels = map[string]string{"pool": "new"}, []string{"new-label"}
	h.reload(next, nil, "configuration-reloaded")
	require.Same(t, w, h.workers.get("linux"))
	require.Equal(t, *ss, w.config())
	rn, err := w.store.Read.GetRunner(context.Background(), old.Name)
	require.NoError(t, err)
	require.Equal(t, "terminated", rn.Phase)
	require.Equal(t, endReconfigured, rn.EndReason)
	require.Eventually(t, func() bool { return len(h.pending()) == 3 }, 5*time.Second, time.Millisecond)
	for _, rn := range h.pending() {
		require.EqualValues(t, 30, rn.DiskGiB)
		require.EqualValues(t, 6144, rn.MemoryMiB)
		require.Equal(t, "quiet", rn.BootArgs)
	}
	// Complete the outstanding old-capacity poll and inspect the next one.
	h.gh.sess.messages <- nil
	require.Eventually(t, func() bool {
		h.gh.sess.mu.Lock()
		defer h.gh.sess.mu.Unlock()
		return len(h.gh.sess.capacities) > 1 && h.gh.sess.capacities[len(h.gh.sess.capacities)-1] == 5
	}, 5*time.Second, time.Millisecond)
	h.gh.mu.Lock()
	require.Equal(t, 1, h.gh.opened)
	h.gh.mu.Unlock()
	w.mu.Lock()
	require.Equal(t, []string{"linux"}, w.labelsOnGitHub)
	w.mu.Unlock()
}

func TestRejectedReloadKeepsTheWholeOldConfiguration(t *testing.T) {
	for _, name := range []string{"parse", "identity", "credential", "TLS", "listen", "url", "stateDir", "web", "host"} {
		t.Run(name, func(t *testing.T) {
			h := newReloadHarness(t)
			w := h.workers.get("linux")
			require.Eventually(t, func() bool { return len(h.pending()) == 1 }, 5*time.Second, time.Millisecond)
			first := h.pending()[0]
			next := cloneConfig(t, h.cfg)
			next.ScaleSets[0].DiskGiB = 30
			added := next.ScaleSets[0]
			added.Name = "added"
			next.ScaleSets = append(next.ScaleSets, added)
			var loadErr error
			switch name {
			case "parse":
				path := filepath.Join(t.TempDir(), "config.yaml")
				require.NoError(t, os.WriteFile(path, []byte("defaults: {vcpus: misplaced-secret}\n"), 0o600))
				_, loadErr = LoadConfig(path, known)
				require.Error(t, loadErr)
				require.NotContains(t, loadErr.Error(), "misplaced-secret")
			case "identity":
				next.ScaleSets[0].RunnerGroup = "other"
			case "credential":
				path := filepath.Join(t.TempDir(), "empty-token")
				require.NoError(t, os.WriteFile(path, nil, 0o600))
				next.GitHub[0].TokenFile = path
			case "TLS":
				dir := t.TempDir()
				next.Agents.CertFile, next.Agents.KeyFile = filepath.Join(dir, "bad.crt"), filepath.Join(dir, "bad.key")
				require.NoError(t, os.WriteFile(next.Agents.CertFile, []byte("not a certificate"), 0o600))
				require.NoError(t, os.WriteFile(next.Agents.KeyFile, []byte("not a key"), 0o600))
			case "listen":
				next.Agents.Listen = ":1234"
			case "url":
				next.Agents.URL = "https://new.example:8443"
			case "stateDir":
				next.StateDir = t.TempDir()
			case "web":
				next.Web = &WebConfig{Listen: defaultWebListen}
			case "host":
				next.ScaleSets[1].URL = "https://different.example/org"
			}
			h.reload(next, loadErr, "configuration-reload-failed")
			require.Same(t, w, h.workers.get("linux"))
			require.Equal(t, h.cfg.ScaleSets[0], w.config())
			require.Nil(t, h.workers.get("added"))
			row, err := w.store.Read.GetScaleSet(context.Background(), "linux")
			require.NoError(t, err)
			var stored ScaleSetConfig
			require.NoError(t, json.Unmarshal([]byte(row.Config), &stored))
			require.Equal(t, h.cfg.ScaleSets[0], stored)
			rn, err := w.store.Read.GetRunner(context.Background(), first.Name)
			require.NoError(t, err)
			require.Equal(t, "pending", rn.Phase)
			events, err := h.admin.Events(context.Background(), 100, "")
			require.NoError(t, err)
			require.NotEmpty(t, events)
		})
	}
}

func TestReloadRotatesCredentialContentsAndCAPreservingPause(t *testing.T) {
	h := newReloadHarness(t)
	ctx := context.Background()
	_, err := h.admin.PauseScaleSet(ctx, "linux", true)
	require.NoError(t, err)
	w := h.workers.get("linux")
	h.gh.mu.Lock()
	opened := h.gh.opened
	h.gh.mu.Unlock()
	path := h.cfg.GitHub[0].TokenFile
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte("ghp_anewfaketoken"), 0o600))
	require.NoError(t, os.Chtimes(path, info.ModTime(), info.ModTime()))
	next := cloneConfig(t, h.cfg)
	ca, err := pki.NewCA("test GitHub CA", time.Now(), time.Hour)
	require.NoError(t, err)
	next.GitHub[0].CAFile = filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(next.GitHub[0].CAFile, ca.CertPEM(), 0o600))
	h.reload(next, nil, "configuration-reloaded")
	require.NotSame(t, w, h.workers.get("linux"))
	require.Equal(t, string(ca.CertPEM()), h.workers.get("linux").caCerts)
	h.gh.mu.Lock()
	require.Equal(t, opened, h.gh.opened, "a paused replacement must never open a session")
	h.gh.mu.Unlock()
	_, err = h.admin.PauseScaleSet(ctx, "linux", false)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return h.workers.listening("linux") }, 5*time.Second, time.Millisecond)
	// Same paths, same mtimes and file size: content alone restarts it.
	w = h.workers.get("linux")
	require.NoError(t, os.WriteFile(path, []byte("ghp_morefakevalue"), 0o600))
	require.NoError(t, os.Chtimes(path, info.ModTime(), info.ModTime()))
	h.reload(cloneConfig(t, h.cfg), nil, "configuration-reloaded")
	require.NotSame(t, w, h.workers.get("linux"))
}

func TestReloadWaitsForAnOldReconcileBeforeCancellingItsPendingShape(t *testing.T) {
	h := newReloadHarness(t)
	w := h.workers.get("linux")
	entered, release := make(chan struct{}), make(chan struct{})
	var once atomic.Bool
	w.passMu.Lock()
	w.afterSnapshot = func() {
		if once.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
	}
	w.passMu.Unlock()
	w.wake()
	<-entered
	next := cloneConfig(t, h.cfg)
	next.ScaleSets[0].DiskGiB = 30
	h.load <- reloadRequest{cfg: next}
	h.hup <- syscall.SIGHUP
	require.Equal(t, 20, w.config().DiskGiB)
	close(release)
	require.Eventually(t, func() bool { return w.config().DiskGiB == 30 }, 5*time.Second, time.Millisecond)
	require.Eventually(t, func() bool {
		pending := h.pending()
		return len(pending) == 1 && pending[0].DiskGiB == 30
	}, 5*time.Second, time.Millisecond)
}

func TestReloadPublishesOnlyAValidatedTLSGeneration(t *testing.T) {
	h := newReloadHarness(t)
	ca, err := pki.NewCA("test operator CA", time.Now(), time.Hour)
	require.NoError(t, err)
	dir := t.TempDir()
	next := cloneConfig(t, h.cfg)
	next.Agents.CertFile, next.Agents.KeyFile = filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	write := func() *x509.Certificate {
		cert, err := ca.Issue([]string{"127.0.0.1"}, time.Now(), time.Hour)
		require.NoError(t, err)
		certPEM, keyPEM := pemPair(t, cert)
		require.NoError(t, os.WriteFile(next.Agents.CertFile, certPEM, 0o600))
		require.NoError(t, os.WriteFile(next.Agents.KeyFile, keyPEM, 0o600))
		return cert.Leaf
	}
	first := write()
	h.reload(next, nil, "configuration-reloaded")
	roots := x509.NewCertPool()
	roots.AddCert(ca.Cert)
	served := func() *x509.Certificate {
		conn, err := tls.Dial("tcp", h.agentAt, &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13})
		require.NoError(t, err)
		defer conn.Close()
		return conn.ConnectionState().PeerCertificates[0]
	}
	require.True(t, served().Equal(first))
	token, err := h.admin.CreateJoinToken(context.Background(), JoinTokenRequest{Uses: 1, TTL: "1h"})
	require.NoError(t, err)
	parsed, err := agentapi.ParseJoinToken(token.Token)
	require.NoError(t, err)
	require.Empty(t, parsed.CA, "an operator certificate must not distribute the controller CA")
	second := write()
	bad := cloneConfig(t, next)
	bad.StateDir = t.TempDir()
	h.reload(bad, nil, "configuration-reload-failed")
	require.True(t, served().Equal(first), "a rejected config must not expose changed certificate contents")
	h.reload(next, nil, "configuration-reloaded")
	require.True(t, served().Equal(second))
	require.NoError(t, os.WriteFile(next.Agents.KeyFile, []byte("not a key"), 0o600))
	h.reload(next, nil, "configuration-reload-failed")
	require.True(t, served().Equal(second))
}

func TestReloadAddsAndRemovesWorkersWithoutStoppingABusyRunner(t *testing.T) {
	h := newReloadHarness(t)
	a := h.joinAgent("a1")
	a.until("images", func(g agentapi.Assignments) bool { return len(g.Images) != 0 })
	a.images = []agentapi.ImageStatus{{Digest: sha('a'), DiskGiB: 20, State: agentapi.ImageReady}}
	got := a.until("runner", func(g agentapi.Assignments) bool { return runner(g, agentapi.PhaseStarting) != nil })
	name := runner(got, agentapi.PhaseStarting).Name
	a.vms[name] = agentapi.MicroVM{Name: name, State: agentapi.VMRunning, Listening: true, Since: time.Now()}
	h.gh.sess.messages <- &scaleset.RunnerScaleSetMessage{MessageID: 1, JobStartedMessages: []*scaleset.JobStarted{{RunnerName: name}}}
	a.until("busy", func(g agentapi.Assignments) bool { return runner(g, agentapi.PhaseBusy) != nil })
	st := h.workers.get("linux").store
	next := cloneConfig(t, h.cfg)
	added := next.ScaleSets[0]
	added.Name, added.Labels = "added", []string{"added"}
	next.ScaleSets = []ScaleSetConfig{added}
	// events() uses linux, whose draining worker remains available.
	h.reload(next, nil, "configuration-reloaded")
	require.NotNil(t, h.workers.get("added"))
	require.True(t, h.workers.get("linux").removed)
	rn, err := st.Read.GetRunner(context.Background(), name)
	require.NoError(t, err)
	require.Equal(t, agentapi.PhaseBusy, rn.Phase)
	// A retained identity and credential entry are required even on reload.
	bad := cloneConfig(t, next)
	bad.GitHub = nil
	h.reload(bad, nil, "configuration-reload-failed")
	readd := cloneConfig(t, next)
	readd.ScaleSets = append(readd.ScaleSets, h.workers.get("linux").config())
	h.reload(readd, nil, "configuration-reload-failed")
	require.NoError(t, h.admin.ForgetScaleSet(context.Background(), "linux"))
}

func TestPendingLabelChangesAndLifetimeReload(t *testing.T) {
	ctx := context.Background()
	h := newWorkerHarness(t, nil)
	cfg := h.w.config()
	cfg.ServerLabels = map[string]string{"zone": "changed"}
	require.NoError(t, h.w.addPending(ctx, 1))
	pending, err := h.st.Read.PendingRunners(ctx)
	require.NoError(t, err)
	lt := Duration(time.Hour)
	cfg.MaxRunnerLifetime = &lt
	a := h.join("a1")
	h.registering(a, "idle")
	h.tx(func(q *db.Queries, rev int64) error {
		if _, err := q.MarkStarting(ctx, db.MarkStartingParams{Name: "idle", Now: time.Now().UnixMilli(), Revision: rev}); err != nil {
			return err
		}
		_, err := q.MarkIdle(ctx, db.MarkIdleParams{Name: "idle", Now: time.Now().UnixMilli(), Revision: rev})
		return err
	})
	require.NoError(t, syncScaleSets(ctx, h.st, []ScaleSetConfig{cfg}, []GitHubConfig{{Name: cfg.GitHub}}))
	rn, err := h.st.Read.GetRunner(ctx, pending[0].Name)
	require.NoError(t, err)
	require.Equal(t, endReconfigured, rn.EndReason)
	idle, err := h.st.Read.GetRunner(ctx, "idle")
	require.NoError(t, err)
	require.NotNil(t, idle.StartingAt)
	require.Equal(t, *idle.StartingAt+time.Hour.Milliseconds(), *idle.StopAt)
	lt = Duration(2 * time.Hour)
	require.NoError(t, syncScaleSets(ctx, h.st, []ScaleSetConfig{cfg}, []GitHubConfig{{Name: cfg.GitHub}}))
	idle, err = h.st.Read.GetRunner(ctx, "idle")
	require.NoError(t, err)
	require.Equal(t, *idle.StartingAt+time.Hour.Milliseconds(), *idle.StopAt, "deadlines never move later")
}
