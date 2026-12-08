package controller

import (
	"context"
	"encoding/json"
	"log/slog"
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
	go func() {
		c.done <- Run(ctx, cfg, Options{
			Logger: slog.New(slog.DiscardHandler), Version: "test", AdminSocket: socket,
			newGitHub: func(GitHubConfig, string) (gitHubAPI, string, error) { return c.gh, "", nil },
			fetch: func(context.Context, string) (ocispec.Descriptor, *image.Manifest, error) {
				return ocispec.Descriptor{Digest: digest.Digest(sha('a'))}, &image.Manifest{ContractVersion: 1, Rootfs: image.Layer{Uncompressed: 1 << 30}}, nil
			},
			listening: func(addr string) { listening <- addr },
		})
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
	if len(servers) != 1 || servers[0].Name != "fsn1-01" || servers[0].Labels["zone"] != "test" {
		t.Fatalf("servers %+v", servers)
	}
	c.stop()
	if _, err := os.Stat(c.socket); !os.IsNotExist(err) {
		t.Fatalf("the admin socket was left behind: %v", err)
	}
}
