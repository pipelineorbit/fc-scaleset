package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
	"github.com/pipelineorbit/fc-scaleset/internal/image"
	"github.com/pipelineorbit/fc-scaleset/internal/store"
	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
)

// e2eController runs a whole controller with a fake GitHub and registry.
type e2eController struct {
	t       *testing.T
	gh      *fakeGitHub
	admin   *AdminClient
	socket  string
	agentAt string
	cancel  context.CancelFunc
	done    chan error
}

func startController(t *testing.T) *e2eController {
	return startControllerWith(t, nil)
}

func startControllerWith(t *testing.T, prepare func(*Config), configure ...func(*Options)) *e2eController {
	t.Helper()
	dir := t.TempDir()
	token := filepath.Join(dir, "token")
	require.NoError(t, os.WriteFile(token, []byte("ghp_notarealtoken"), 0o600))
	cfg, err := ParseConfig([]byte(strings.NewReplacer("DIR", dir).Replace(`
agents:
  listen: 127.0.0.1:0
  url: https://127.0.0.1:8443
stateDir: DIR/state
firecracker:
  version: 1.18.0
github:
  - name: acme
    tokenFile: DIR/token
scaleSets:
  - name: linux
    url: https://github.com/acme
    github: acme
    maxRunners: 2
    vcpus: 2
    memoryMiB: 4096
    diskGiB: 20
`)), known)
	require.NoError(t, err)

	if prepare != nil {
		prepare(cfg)
	}
	// Unix socket paths are short, so not under the test's long temp dir.
	sockDir, err := os.MkdirTemp("", "fcs")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(sockDir) })

	c := &e2eController{t: t, gh: newFakeGitHub(), done: make(chan error, 1)}
	c.gh.sess = newFakeSession(1) // one job waiting
	listening := make(chan string, 1)
	ctx, cancel := context.WithCancel(context.Background())
	c.cancel = cancel
	socket := filepath.Join(sockDir, "c.sock")
	opts := Options{
		Logger: slog.New(slog.DiscardHandler), Version: "test", AdminSocket: socket,
		newGitHub: func(GitHubConfig, string) (gitHubAPI, string, error) { return c.gh, "", nil },
		fetch: func(context.Context, string) (ocispec.Descriptor, *image.Manifest, error) {
			return ocispec.Descriptor{Digest: digest.Digest(sha('a'))}, &image.Manifest{ContractVersion: 1, Rootfs: image.Layer{Uncompressed: 1 << 30}}, nil
		},
		listening: func(addr string) { listening <- addr },
	}
	for _, change := range configure {
		change(&opts)
	}
	go func() {
		c.done <- Run(ctx, cfg, opts)
	}()
	select {
	case c.agentAt = <-listening:
	case err := <-c.done:
		t.Fatalf("the controller stopped: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the controller never listened")
	}
	c.admin, c.socket = NewAdminClient(socket), socket
	t.Cleanup(c.stop)
	return c
}

func (c *e2eController) stop() {
	if c.cancel == nil {
		return
	}
	c.cancel()
	c.cancel = nil
	select {
	case err := <-c.done:
		if err != nil {
			c.t.Errorf("the controller: %v", err)
		}
	case <-time.After(30 * time.Second):
		c.t.Error("the controller didn't stop")
	}
}

// e2eAgent is an agent made of the protocol's client.
type e2eAgent struct {
	t        *testing.T
	c        *agentapi.Client
	instance string
	revision int64
	seq      int64
	full     bool
	vms      map[string]agentapi.MicroVM
	images   []agentapi.ImageStatus
}

func (c *e2eController) joinAgent(name string) *e2eAgent {
	t := c.t
	t.Helper()
	ctx := context.Background()
	tok, err := c.admin.CreateJoinToken(ctx, JoinTokenRequest{Uses: 1, TTL: "1h", Labels: map[string]string{"zone": "test"}})
	require.NoError(t, err)
	parsed, err := agentapi.ParseJoinToken(tok.Token)
	require.NoError(t, err)
	roots, err := agentapi.CAPool(parsed.CA)
	require.NoError(t, err)
	client, err := agentapi.NewClient("https://"+c.agentAt, roots)
	require.NoError(t, err)
	serverToken := agentapi.NewServerToken()
	_, err = client.Join(ctx, agentapi.JoinRequest{Token: tok.Token, Name: name, TokenHash: agentapi.HashServerToken(serverToken)})
	require.NoError(t, err)
	a := &e2eAgent{t: t, c: client.WithIdentity(serverToken, agentapi.Run{Number: 1, ID: "e2e"}), vms: map[string]agentapi.MicroVM{}}
	_, a.instance, err = a.c.Connect(ctx, agentapi.ConnectRequest{AgentVersion: "test"})
	require.NoError(t, err)
	return a
}

// poll applies one assignments answer, as the agent's watch loop does.
func (a *e2eAgent) poll(wait time.Duration) agentapi.Assignments {
	a.t.Helper()
	since := a.revision
	if !a.full {
		since = 0
	}
	got, _, err := a.c.Assignments(context.Background(), since, wait)
	require.NoError(a.t, err)
	a.revision, a.full = got.Revision, true
	return got
}

func (a *e2eAgent) report() agentapi.StatusResponse {
	a.t.Helper()
	a.seq++
	host, _ := json.Marshal(agentapi.Host{
		OS: "test", CPUs: 8, MemoryMiB: 32768,
		Allocatable: agentapi.Allocatable{VCPUs: 8, MemoryMiB: 30000, DiskGiB: 200, MicroVMs: 10, ParallelLaunches: 2},
		Usage:       agentapi.Usage{DiskFreeGiB: 200},
		Checks:      []agentapi.Check{{Name: "kvm", OK: true}},
	})
	images, _ := json.Marshal(a.images)
	var vms []agentapi.MicroVM
	for _, m := range a.vms {
		vms = append(vms, m)
	}
	resp, _, err := a.c.Status(context.Background(), agentapi.Status{
		Seq: a.seq, ObservedController: a.instance, ObservedRevision: a.revision, AgentTime: time.Now(),
		Host: host, Images: images, MicroVMs: vms,
	})
	require.NoError(a.t, err)
	for _, name := range resp.Done {
		delete(a.vms, name)
	}
	return resp
}

// until polls and reports until cond holds for an assignment.
func (a *e2eAgent) until(what string, cond func(agentapi.Assignments) bool) agentapi.Assignments {
	a.t.Helper()
	deadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deadline) {
		a.report()
		got := a.poll(2 * time.Second)
		if cond(got) {
			return got
		}
	}
	a.t.Fatalf("never: %s", what)
	return agentapi.Assignments{}
}

func runner(got agentapi.Assignments, phase string) *agentapi.Assignment {
	for i := range got.Runners {
		if got.Runners[i].Phase == phase {
			return &got.Runners[i]
		}
	}
	return nil
}

func TestTheControllerRunsAJobEndToEnd(t *testing.T) {
	c := startController(t)
	a := c.joinAgent("fsn1-01")

	// The image is listed for the server to prepare; once it's ready, the
	// waiting job's runner is placed and registered.
	got := a.until("the image is listed", func(got agentapi.Assignments) bool {
		return len(got.Images) == 1 && got.Images[0].Reference == repo+"@"+sha('a') && got.Firecracker.Version == "1.18.0"
	})
	a.images = []agentapi.ImageStatus{{Digest: sha('a'), DiskGiB: 20, State: agentapi.ImageReady}}
	got = a.until("a runner is assigned", func(got agentapi.Assignments) bool { return runner(got, agentapi.PhaseStarting) != nil })
	r := runner(got, agentapi.PhaseStarting)
	require.Equal(t, "fake-jit-"+r.Name, r.JITConfig)
	require.Equal(t, repo+"@"+sha('a'), r.Image)
	require.Equal(t, 4096, r.MemoryMiB)
	name := r.Name

	// It boots and listens.
	a.vms[name] = agentapi.MicroVM{Name: name, State: agentapi.VMRunning, Listening: true, Since: time.Now()}
	a.until("the runner is idle", func(got agentapi.Assignments) bool { return runner(got, agentapi.PhaseIdle) != nil })

	// GitHub gives it the job, which completes.
	job := scaleset.JobMessageBase{RunnerRequestID: 1, OwnerName: "acme", RepositoryName: "app", WorkflowRunID: 7}
	c.gh.sess.messages <- &scaleset.RunnerScaleSetMessage{MessageID: 1, JobStartedMessages: []*scaleset.JobStarted{{RunnerName: name, JobMessageBase: job}}}
	a.until("the runner is busy", func(got agentapi.Assignments) bool { return runner(got, agentapi.PhaseBusy) != nil })
	c.gh.sess.messages <- &scaleset.RunnerScaleSetMessage{
		MessageID: 2, Statistics: &scaleset.RunnerScaleSetStatistic{},
		JobCompletedMessages: []*scaleset.JobCompleted{{RunnerName: name, Result: "succeeded", JobMessageBase: job}},
	}
	a.until("the runner is stopping", func(got agentapi.Assignments) bool { return runner(got, agentapi.PhaseStopping) != nil })

	// The guest exits; the runner ends, and the agent is told it's done.
	a.vms[name] = agentapi.MicroVM{Name: name, State: agentapi.VMExited, Exit: agentapi.ExitGuestReboot, Since: time.Now()}
	a.until("the runner is terminated", func(got agentapi.Assignments) bool { return runner(got, agentapi.PhaseTerminated) != nil })
	a.report()
	if len(a.vms) != 0 {
		t.Fatalf("the agent wasn't told the microVM is done: %v", a.vms)
	}

	servers, err := c.admin.Servers(context.Background())
	require.NoError(t, err)
	if len(servers) != 1 || servers[0].Name != "fsn1-01" || servers[0].Labels["zone"] != "test" || servers[0].Health != healthReady {
		t.Fatalf("servers %+v", servers)
	}
	c.stop()
	if _, err := os.Stat(c.socket); !os.IsNotExist(err) {
		t.Fatalf("the admin socket was left behind: %v", err)
	}
}

func TestAgentRequestsAreAnsweredInTime(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	h := withRequestTimeout(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case agentapi.PathStatus:
			// Waits on something other than its context, such as a lock.
			<-release
		case agentapi.PathAssignments:
			if r.URL.Query().Get("stuck") != "" {
				<-release
			}
			time.Sleep(100 * time.Millisecond)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}), 50*time.Millisecond)

	rec := httptest.NewRecorder()
	start := time.Now()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, agentapi.PathStatus, nil))
	require.Less(t, time.Since(start), 5*time.Second)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	require.Contains(t, rec.Body.String(), agentapi.CodeUnavailable)
	require.Equal(t, "5", rec.Header().Get("Retry-After"))

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, agentapi.PathJoin, nil))
	require.Equal(t, http.StatusCreated, rec.Code)
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	require.Equal(t, `{"ok":true}`, rec.Body.String())

	// A long poll's wait doesn't count, but the rest of its handling does.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, agentapi.PathAssignments+"?wait=200ms", nil))
	require.Equal(t, http.StatusNoContent, rec.Code)
	rec = httptest.NewRecorder()
	start = time.Now()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, agentapi.PathAssignments+"?wait=100ms&stuck=1", nil))
	require.Less(t, time.Since(start), 5*time.Second)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
}

func TestScaleSetsWithRunnersKeepTheirIdentity(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	shape := RunnerShape{VCPUs: 2, MemoryMiB: 4096, DiskGiB: 20}
	a := ScaleSetConfig{Name: "a", URL: "https://github.com/one", GitHub: "main", Labels: []string{"x"}, RunnerShape: shape}
	b := ScaleSetConfig{Name: "b", URL: "https://github.com/one", GitHub: "main", RunnerShape: shape}
	c := ScaleSetConfig{Name: "c", URL: "https://github.com/one", GitHub: "main", RunnerShape: shape}
	githubs := []GitHubConfig{{Name: "main"}}
	require.NoError(t, syncScaleSets(ctx, st, []ScaleSetConfig{a, b, c}, githubs))
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		for _, ss := range []string{"a", "b"} {
			if err := q.InsertRunner(ctx, db.InsertRunnerParams{Name: "r-" + ss, ScaleSet: ss, VCPUs: 2, MemoryMiB: 4096, DiskGiB: 20, CreatedAt: 1}); err != nil {
				return err
			}
		}
		return nil
	}))
	config := func(name string) ScaleSetConfig {
		row, err := st.Read.GetScaleSet(ctx, name)
		require.NoError(t, err)
		var cfg ScaleSetConfig
		require.NoError(t, json.Unmarshal([]byte(row.Config), &cfg))
		return cfg
	}

	for name, change := range map[string]func(*ScaleSetConfig){
		"url":          func(s *ScaleSetConfig) { s.URL = "https://github.com/two" },
		"github":       func(s *ScaleSetConfig) { s.GitHub = "other" },
		"runnerGroup":  func(s *ScaleSetConfig) { s.RunnerGroup = "big" },
		"scaleSetName": func(s *ScaleSetConfig) { s.ScaleSetName = "renamed" },
	} {
		changed := a
		change(&changed)
		err := syncScaleSets(ctx, st, []ScaleSetConfig{changed, b, c}, githubs)
		require.ErrorContains(t, err, "scale set a: "+name+" can't change while it has runners (1)")
		require.Equal(t, a.URL, config("a").URL)
		require.Equal(t, a.GitHub, config("a").GitHub)
	}

	err := syncScaleSets(ctx, st, []ScaleSetConfig{a}, nil)
	require.ErrorContains(t, err, "add github entry main back")
	for _, name := range []string{"b", "c"} {
		row, err := st.Read.GetScaleSet(ctx, name)
		require.NoError(t, err)
		require.Nil(t, row.RemovedAt, "nothing is written when the start is refused")
	}

	// Anything else may change, and one without runners may go.
	changed := a
	changed.Labels, changed.MaxRunners, changed.RunnerGroup = []string{"y"}, 5, scaleset.DefaultRunnerGroup
	require.NoError(t, syncScaleSets(ctx, st, []ScaleSetConfig{changed, b}, githubs))
	require.Equal(t, 5, config("a").MaxRunners)
	rn, err := st.Read.GetRunner(ctx, "r-a")
	require.NoError(t, err)
	require.Equal(t, "pending", rn.Phase)
	row, err := st.Read.GetScaleSet(ctx, "c")
	require.NoError(t, err)
	require.NotNil(t, row.RemovedAt)

	// A removed scale set with runners drains with its stored identity.
	require.NoError(t, syncScaleSets(ctx, st, []ScaleSetConfig{changed}, githubs))
	row, err = st.Read.GetScaleSet(ctx, "b")
	require.NoError(t, err)
	require.NotNil(t, row.RemovedAt)
	require.Equal(t, b.URL, config("b").URL)
	// Already removed rows still need their credentials while draining.
	require.ErrorContains(t, syncScaleSets(ctx, st, []ScaleSetConfig{changed}, nil), "add github entry main back")
}

func TestPendingRunnersTakeANewShape(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	ss := ScaleSetConfig{Name: "a", URL: "https://github.com/one", GitHub: "main",
		RunnerShape: RunnerShape{Image: "img", VCPUs: 2, MemoryMiB: 4096, DiskGiB: 20}}
	require.NoError(t, syncScaleSets(ctx, st, []ScaleSetConfig{ss}, nil))
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		return q.InsertRunner(ctx, db.InsertRunnerParams{Name: "r", ScaleSet: "a", Image: "img", VCPUs: 2, MemoryMiB: 4096, DiskGiB: 20, CreatedAt: 1})
	}))
	phase := func() (string, string) {
		rn, err := st.Read.GetRunner(ctx, "r")
		require.NoError(t, err)
		return rn.Phase, rn.EndReason
	}

	// The same shape, and other changes, leave it be.
	ss.MaxRunners = 3
	require.NoError(t, syncScaleSets(ctx, st, []ScaleSetConfig{ss}, nil))
	p, _ := phase()
	require.Equal(t, "pending", p)

	ss.DiskGiB = 30
	require.NoError(t, syncScaleSets(ctx, st, []ScaleSetConfig{ss}, nil))
	p, reason := phase()
	require.Equal(t, "terminated", p)
	require.Equal(t, endReconfigured, reason)
}

func TestTheControllerDrainsARemovedScaleSetAtStart(t *testing.T) {
	ctx := context.Background()
	ready := make(chan bool, 1)
	c := startControllerWith(t, func(cfg *Config) {
		st, err := store.Open(ctx, cfg.StateDir, store.Options{})
		require.NoError(t, err)
		defer st.Close()
		removed := cfg.ScaleSets[0]
		removed.Name = "removed"
		empty := removed
		empty.Name = "empty"
		require.NoError(t, syncScaleSets(ctx, st, []ScaleSetConfig{removed, empty}, cfg.GitHub))
		require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
			if err := q.SetScaleSetStatus(ctx, db.SetScaleSetStatusParams{Name: "empty", Status: `{"listening":true,"desired":1,"phases":{"idle":1}}`}); err != nil {
				return err
			}
			return q.InsertRunner(ctx, db.InsertRunnerParams{Name: "fc-pending", ScaleSet: removed.Name, VCPUs: 2, MemoryMiB: 4096, DiskGiB: 20, CreatedAt: 1})
		}))
	}, func(opts *Options) {
		opts.beforeAdminServe = func(s *workerSupervisor) {
			ready <- s.get("removed") != nil && s.get("linux") != nil
		}
	})
	require.True(t, <-ready, "initial workers must be published before the admin API serves removals")
	require.Eventually(t, func() bool {
		runners, err := c.admin.Runners(ctx, "removed", "")
		require.NoError(t, err)
		return len(runners) == 0
	}, 5*time.Second, 10*time.Millisecond)
	sets, err := c.admin.ScaleSets(ctx)
	require.NoError(t, err)
	for _, ss := range sets {
		if ss.Name == "empty" {
			require.True(t, ss.Removed)
			require.False(t, ss.Listening)
			require.Zero(t, ss.Desired)
			require.Empty(t, ss.Phases, "an empty removed set has no worker to refresh old counts")
		}
		if ss.Name == "removed" {
			require.True(t, ss.Removed)
			require.False(t, ss.Listening)
		}
	}
	c.gh.mu.Lock()
	_, created := c.gh.scaleSets["removed"]
	c.gh.mu.Unlock()
	require.False(t, created, "a draining worker must never find or create its scale set on GitHub")
	require.NoError(t, c.admin.DeleteScaleSet(ctx, "removed"))
}

func TestRetainedScaleSetsBindCredentialsToTheirHost(t *testing.T) {
	for _, runners := range []bool{false, true} {
		t.Run(fmt.Sprintf("runners=%t", runners), func(t *testing.T) {
			ctx := context.Background()
			st := openStore(t)
			old := ScaleSetConfig{Name: "old", URL: "https://ghes-a.example/acme", GitHub: "shared"}
			entries := []GitHubConfig{{Name: "shared"}}
			require.NoError(t, syncScaleSets(ctx, st, []ScaleSetConfig{old}, entries))
			if runners {
				require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
					return q.InsertRunner(ctx, db.InsertRunnerParams{Name: "fc-pending", ScaleSet: "old", VCPUs: 2, MemoryMiB: 4096, DiskGiB: 20, CreatedAt: 1})
				}))
			}
			cur := ScaleSetConfig{Name: "new", URL: "https://ghes-b.example/acme", GitHub: "shared"}
			require.ErrorContains(t, syncScaleSets(ctx, st, []ScaleSetConfig{cur}, entries), "use separate entries")
			row, err := st.Read.GetScaleSet(ctx, "old")
			require.NoError(t, err)
			require.Nil(t, row.RemovedAt, "a rejected configuration must be atomic")
			cur.GitHub = "separate"
			require.NoError(t, syncScaleSets(ctx, st, []ScaleSetConfig{cur}, append(entries, GitHubConfig{Name: "separate"})))
		})
	}
}

func TestRemovedClientFailureLeavesForgetAvailable(t *testing.T) {
	ctx := context.Background()
	c := startControllerWith(t, func(cfg *Config) {
		token := filepath.Join(t.TempDir(), "empty-token")
		require.NoError(t, os.WriteFile(token, nil, 0o600))
		cfg.GitHub = append(cfg.GitHub, GitHubConfig{Name: "broken", TokenFile: token})
		st, err := store.Open(ctx, cfg.StateDir, store.Options{})
		require.NoError(t, err)
		defer st.Close()
		removed := cfg.ScaleSets[0]
		removed.Name, removed.GitHub = "removed", "broken"
		require.NoError(t, syncScaleSets(ctx, st, []ScaleSetConfig{removed}, cfg.GitHub))
		require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
			return q.InsertRunner(ctx, db.InsertRunnerParams{Name: "fc-pending", ScaleSet: "removed", VCPUs: 2, MemoryMiB: 4096, DiskGiB: 20, CreatedAt: 1})
		}))
	}, func(opts *Options) {
		fake := opts.newGitHub
		opts.newGitHub = func(g GitHubConfig, url string) (gitHubAPI, string, error) {
			if g.Name == "broken" {
				return newGitHubClient(g, url, "test", slog.New(slog.DiscardHandler))
			}
			return fake(g, url)
		}
	})
	sets, err := c.admin.ScaleSets(ctx)
	require.NoError(t, err)
	found := false
	for _, ss := range sets {
		if ss.Name == "removed" {
			found = true
			require.Contains(t, ss.LastError, "tokenFile is empty")
			require.False(t, ss.Listening)
			require.EqualValues(t, 1, ss.Phases["pending"])
		}
	}
	require.True(t, found)
	events, err := c.admin.Events(ctx, 10, "")
	require.NoError(t, err)
	found = false
	for _, ev := range events {
		if ev.Kind == "scale-set-cleanup-blocked" && ev.Object == "scaleset/removed" {
			found = true
			require.Contains(t, ev.Message, "tokenFile is empty")
		}
	}
	require.True(t, found, "the cleanup failure must be recorded, independently of concurrent image-rollout events")
	require.NoError(t, c.admin.ForgetScaleSet(ctx, "removed"))
	require.Eventually(t, func() bool {
		sets, err := c.admin.ScaleSets(ctx)
		require.NoError(t, err)
		return len(sets) == 1 && sets[0].Name == "linux" && sets[0].Listening
	}, 5*time.Second, 10*time.Millisecond)
}

func TestConfiguredClientFailureStillRefusesStart(t *testing.T) {
	cfg := &Config{
		StateDir: t.TempDir(), Agents: AgentsConfig{URL: "https://127.0.0.1:8443"},
		ScaleSets: []ScaleSetConfig{{Name: "linux", URL: "https://github.com/acme", GitHub: "fake"}},
		GitHub:    []GitHubConfig{{Name: "fake"}},
	}
	err := Run(context.Background(), cfg, Options{newGitHub: func(GitHubConfig, string) (gitHubAPI, string, error) {
		return nil, "", errors.New("credentials unavailable")
	}})
	require.ErrorContains(t, err, "scale set linux: credentials unavailable")
}
