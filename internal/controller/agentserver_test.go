package controller

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
	"github.com/pipelineorbit/fc-scaleset/internal/store"
	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
)

// harness is a real agent API server over TLS, with a temporary store, and
// the real client.
type harness struct {
	t      *testing.T
	st     *store.Store
	srv    *agentServer
	url    string
	roots  *x509.CertPool
	tokens []agentapi.JoinToken
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	ctx := context.Background()
	st := openStore(t)
	if err := ensureRevision(ctx, st); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conf, caDER, err := agentTLS(ctx, st, AgentsConfig{URL: "https://" + ln.Addr().String()}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	srv := newAgentServer(st, slog.New(slog.DiscardHandler))
	hs := &http.Server{Handler: srv.handler(), ErrorLog: log.New(io.Discard, "", 0)}
	go hs.Serve(tls.NewListener(ln, conf))
	t.Cleanup(func() {
		srv.shutdown()
		hs.Close()
	})
	roots, err := agentapi.CAPool(caDER)
	if err != nil {
		t.Fatal(err)
	}
	return &harness{t: t, st: st, srv: srv, url: "https://" + ln.Addr().String(), roots: roots}
}

func (h *harness) client() *agentapi.Client {
	c, err := agentapi.NewClient(h.url, h.roots)
	if err != nil {
		h.t.Fatal(err)
	}
	return c
}

// joinToken adds a join token to the store.
func (h *harness) joinToken(uses int64, ttl time.Duration, labels string) agentapi.JoinToken {
	h.t.Helper()
	tok := agentapi.NewJoinToken(nil)
	now := time.Now().UnixMilli()
	if err := h.st.Tx(context.Background(), func(q *db.Queries) error {
		return q.InsertJoinToken(context.Background(), db.InsertJoinTokenParams{
			ID: tok.ID, SecretHash: tok.SecretHash(), Labels: labels, Dedicated: "", UsesLeft: uses,
			CreatedAt: now, ExpiresAt: now + ttl.Milliseconds(),
		})
	}); err != nil {
		h.t.Fatal(err)
	}
	return tok
}

func (h *harness) usesLeft(id string) int64 {
	h.t.Helper()
	tokens, err := h.st.Read.ListJoinTokens(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	for _, tok := range tokens {
		if tok.ID == id {
			return tok.UsesLeft
		}
	}
	h.t.Fatalf("join token %s is gone", id)
	return 0
}

// agent is a joined server's identity.
type agent struct {
	id, name, token string
}

func (h *harness) join(name string) agent {
	h.t.Helper()
	tok := h.joinToken(1, time.Hour, `{"zone":"fsn1"}`)
	token := agentapi.NewServerToken()
	resp, err := h.client().Join(context.Background(), agentapi.JoinRequest{Token: tok.String(), Name: name, TokenHash: agentapi.HashServerToken(token)})
	if err != nil {
		h.t.Fatal(err)
	}
	return agent{id: resp.ServerID, name: name, token: token}
}

func (h *harness) as(a agent, run agentapi.Run) *agentapi.Client {
	return h.client().WithIdentity(a.token, run)
}

func (h *harness) connect(a agent, run agentapi.Run) *agentapi.Client {
	h.t.Helper()
	c := h.as(a, run)
	if _, _, err := c.Connect(context.Background(), agentapi.ConnectRequest{AgentVersion: "test"}); err != nil {
		h.t.Fatal(err)
	}
	return c
}

// place puts a runner on a server, as far as starting, and caches its JIT
// config.
func (h *harness) place(a agent, name string, stopAt *int64) {
	h.t.Helper()
	h.placeOnly(a, name, stopAt, true)
	h.srv.jit.put(name, "jit-"+name, "ca-certs")
	h.srv.notify.changed(a.id)
}

// placeOnly puts a runner on a server as far as registering, and on to
// starting if start is set.
func (h *harness) placeOnly(a agent, name string, stopAt *int64, start bool) {
	h.t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMilli()
	if err := h.st.Tx(ctx, func(q *db.Queries) error {
		if err := q.InsertRunner(ctx, db.InsertRunnerParams{Name: name, ScaleSet: "firecracker", Image: "img", VCPUs: 2, MemoryMiB: 4096, DiskGiB: 20, CreatedAt: now}); err != nil {
			return err
		}
		rev, err := q.NextRevision(ctx)
		if err != nil {
			return err
		}
		if _, err := q.MarkRegistering(ctx, db.MarkRegisteringParams{ServerID: &a.id, ServerName: a.name, Image: "img@sha256:1", Now: now, Revision: rev, Name: name}); err != nil {
			return err
		}
		if !start {
			return nil
		}
		_, err = q.MarkStarting(ctx, db.MarkStartingParams{GitHubRunnerID: 7, StopAt: stopAt, Revision: rev, Now: now, Name: name})
		return err
	}); err != nil {
		h.t.Fatal(err)
	}
}

// between runs fn once, the next time a request is about to take a
// server's apply lock: after it was authenticated, before it acts.
func (h *harness) between(fn func()) {
	var done atomic.Bool
	h.srv.beforeLock = func(string) {
		if done.CompareAndSwap(false, true) {
			fn()
		}
	}
}

// commitRun records a run as if its connect had just committed.
func (h *harness) commitRun(a agent, run agentapi.Run) {
	h.t.Helper()
	ctx := context.Background()
	if err := h.st.Tx(ctx, func(q *db.Queries) error {
		_, err := q.ConnectServer(ctx, db.ConnectServerParams{RunNumber: run.Number, RunID: run.ID, Now: time.Now().UnixMilli(), ID: a.id})
		return err
	}); err != nil {
		h.t.Error(err)
	}
}

// fakeClock makes the server's clock one the test moves, and returns the
// function that moves it.
func (h *harness) fakeClock() (advance func(time.Duration)) {
	var clock atomic.Int64
	clock.Store(time.Now().UnixMilli())
	h.srv.now = func() time.Time { return time.UnixMilli(clock.Load()) }
	return func(d time.Duration) { clock.Add(d.Milliseconds()) }
}

func (h *harness) facts(a agent) serverFacts {
	h.t.Helper()
	server, err := h.st.Read.GetServer(context.Background(), a.id)
	if err != nil {
		h.t.Fatal(err)
	}
	var facts serverFacts
	_ = json.Unmarshal([]byte(server.Facts), &facts)
	return facts
}

func (h *harness) runner(name string) db.Runner {
	h.t.Helper()
	rn, err := h.st.Read.GetRunner(context.Background(), name)
	if err != nil {
		h.t.Fatal(err)
	}
	return rn
}

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	if !agentapi.HasCode(err, code) {
		t.Fatalf("got %v, want %s", err, code)
	}
}

var run1 = agentapi.Run{Number: 1, ID: "aaaa"}

func TestJoin(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	c := h.client()
	tok := h.joinToken(1, time.Hour, `{"zone":"fsn1"}`)
	hash := agentapi.HashServerToken(agentapi.NewServerToken())

	first, err := c.Join(ctx, agentapi.JoinRequest{Token: tok.String(), Name: "fsn1-01", TokenHash: hash})
	if err != nil {
		t.Fatal(err)
	}
	if first.Labels["zone"] != "fsn1" || first.ServerID == "" {
		t.Fatalf("join answered %+v", first)
	}
	// A retry of a lost answer gets the same server, though the token is
	// used up.
	again, err := c.Join(ctx, agentapi.JoinRequest{Token: tok.String(), Name: "fsn1-01", TokenHash: hash})
	if err != nil || again.ServerID != first.ServerID {
		t.Fatalf("retry: %+v, %v", again, err)
	}
	if left := h.usesLeft(tok.ID); left != 0 {
		t.Fatalf("%d uses left after one join and a retry", left)
	}
	// The same token hash under another name isn't a retry.
	_, err = c.Join(ctx, agentapi.JoinRequest{Token: tok.String(), Name: "fsn1-02", TokenHash: hash})
	wantCode(t, err, agentapi.CodeJoinRefused)
	// A used-up token admits no one else.
	_, err = c.Join(ctx, agentapi.JoinRequest{Token: tok.String(), Name: "fsn1-02", TokenHash: agentapi.HashServerToken(agentapi.NewServerToken())})
	wantCode(t, err, agentapi.CodeJoinRefused)

	// A taken name gives the use back.
	two := h.joinToken(2, time.Hour, "{}")
	_, err = c.Join(ctx, agentapi.JoinRequest{Token: two.String(), Name: "fsn1-01", TokenHash: agentapi.HashServerToken(agentapi.NewServerToken())})
	wantCode(t, err, agentapi.CodeNameTaken)
	if left := h.usesLeft(two.ID); left != 2 {
		t.Fatalf("a refused join took a use: %d left", left)
	}
}

func TestJoinRefusesBadTokens(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	c := h.client()
	hash := agentapi.HashServerToken(agentapi.NewServerToken())

	expired := h.joinToken(1, -time.Second, "{}")
	_, err := c.Join(ctx, agentapi.JoinRequest{Token: expired.String(), Name: "a", TokenHash: hash})
	wantCode(t, err, agentapi.CodeJoinRefused)

	unknown := agentapi.NewJoinToken(nil)
	_, err = c.Join(ctx, agentapi.JoinRequest{Token: unknown.String(), Name: "a", TokenHash: hash})
	wantCode(t, err, agentapi.CodeJoinRefused)

	// The right secret under another ID.
	good := h.joinToken(1, time.Hour, "{}")
	forged := good
	forged.ID = "zzzzzzzz"
	_, err = c.Join(ctx, agentapi.JoinRequest{Token: forged.String(), Name: "a", TokenHash: hash})
	wantCode(t, err, agentapi.CodeJoinRefused)

	for _, req := range []agentapi.JoinRequest{
		{Token: good.String(), Name: "Not A Name", TokenHash: hash},
		{Token: good.String(), Name: "a", TokenHash: "abcd"},
		{Token: good.String(), Name: "a", TokenHash: "zz" + hash[2:]},
		// 32 bytes decode before the junk.
		{Token: good.String(), Name: "a", TokenHash: hash + "zz"},
	} {
		_, err = c.Join(ctx, req)
		wantCode(t, err, agentapi.CodeBadRequest)
	}
	if left := h.usesLeft(good.ID); left != 1 {
		t.Fatalf("refused joins took uses: %d left", left)
	}
}

func TestJoinsAreRateLimitedPerAddress(t *testing.T) {
	h := newHarness(t)
	advance := h.fakeClock()
	ctx := context.Background()
	c := h.client()
	req := agentapi.JoinRequest{Token: agentapi.NewJoinToken(nil).String(), Name: "a", TokenHash: agentapi.HashServerToken(agentapi.NewServerToken())}
	for range 10 {
		_, err := c.Join(ctx, req)
		wantCode(t, err, agentapi.CodeJoinRefused)
	}
	_, err := c.Join(ctx, req)
	wantCode(t, err, agentapi.CodeTooManyRequests)
	var apiErr *agentapi.Error
	if !errors.As(err, &apiErr) || apiErr.RetryAfter < 5*time.Second {
		t.Fatalf("Retry-After: %v", err)
	}
	advance(6 * time.Second)
	_, err = c.Join(ctx, req)
	wantCode(t, err, agentapi.CodeJoinRefused)
}

func TestReportsAreRateLimitedPerServer(t *testing.T) {
	h := newHarness(t)
	advance := h.fakeClock()
	ctx := context.Background()
	a, b := h.join("fsn1-01"), h.join("fsn1-02")
	ca, cb := h.connect(a, run1), h.connect(b, run1)
	report := func(c *agentapi.Client, seq int64) error {
		_, _, err := c.Status(ctx, agentapi.Status{Seq: seq, Host: hostJSON(t, 8), Images: json.RawMessage(`[]`)})
		return err
	}
	for seq := range int64(10) {
		if err := report(ca, seq+1); err != nil {
			t.Fatal(err)
		}
	}
	wantCode(t, report(ca, 11), agentapi.CodeTooManyRequests)
	if err := report(cb, 1); err != nil {
		t.Fatalf("another server was limited too: %v", err)
	}
	advance(time.Second)
	if err := report(ca, 12); err != nil {
		t.Fatalf("not let through after a second: %v", err)
	}
}

func TestRequestsNeedTheCurrentRun(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.join("fsn1-01")

	_, _, err := h.as(agent{token: agentapi.NewServerToken()}, run1).Assignments(ctx, 0, 0)
	wantCode(t, err, agentapi.CodeIdentityRevoked)
	// Before the first connect, the controller knows no run.
	_, _, err = h.as(a, run1).Assignments(ctx, 0, 0)
	wantCode(t, err, agentapi.CodeReconnectRequired)

	run2 := agentapi.Run{Number: 2, ID: "bbbb"}
	resp, instance, err := h.as(a, run2).Connect(ctx, agentapi.ConnectRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Server != "fsn1-01" || time.Duration(resp.ReportInterval) != reportInterval || time.Duration(resp.LeaseDuration) != leaseDuration {
		t.Fatalf("connect answered %+v", resp)
	}
	if instance != h.srv.instance {
		t.Fatalf("instance %q, want %q", instance, h.srv.instance)
	}
	// A retry of the same run is answered the same.
	if _, _, err := h.as(a, run2).Connect(ctx, agentapi.ConnectRequest{}); err != nil {
		t.Fatal(err)
	}
	for _, old := range []agentapi.Run{run1, {Number: 2, ID: "cccc"}} {
		_, _, err = h.as(a, old).Connect(ctx, agentapi.ConnectRequest{})
		wantCode(t, err, agentapi.CodeRunSuperseded)
		_, _, err = h.as(a, old).Assignments(ctx, 0, 0)
		wantCode(t, err, agentapi.CodeRunSuperseded)
	}
	// A newer run the controller hasn't seen connect, after a restore.
	_, _, err = h.as(a, agentapi.Run{Number: 3, ID: "dddd"}).Status(ctx, agentapi.Status{Seq: 1})
	wantCode(t, err, agentapi.CodeReconnectRequired)

	server, err := h.st.Read.GetServer(ctx, a.id)
	if err != nil {
		t.Fatal(err)
	}
	if server.RunNumber != 2 || server.RunID != "bbbb" {
		t.Fatalf("run is %d.%s", server.RunNumber, server.RunID)
	}
}

func TestConnectRefusesAStrangeVersion(t *testing.T) {
	h := newHarness(t)
	a := h.join("fsn1-01")
	for _, v := range []string{"0.4.0\nforged log line", strings.Repeat("9", 65)} {
		_, _, err := h.as(a, run1).Connect(context.Background(), agentapi.ConnectRequest{AgentVersion: v})
		wantCode(t, err, agentapi.CodeBadRequest)
	}
}

func TestConnectRefusesAnUnsupportedVersion(t *testing.T) {
	h := newHarness(t)
	h.srv.version = "v0.3.1"
	a := h.join("fsn1-01")
	_, _, err := h.as(a, run1).Connect(context.Background(), agentapi.ConnectRequest{AgentVersion: "v0.1.9"})
	wantCode(t, err, agentapi.CodeVersionUnsupported)
	var apiErr *agentapi.Error
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusUpgradeRequired || apiErr.RetryAfter != time.Minute ||
		!strings.Contains(apiErr.Message, "supports agents v0.2 and v0.3") {
		t.Fatalf("got %v", err)
	}
	c := h.as(a, run1)
	if _, _, err := c.Connect(context.Background(), agentapi.ConnectRequest{AgentVersion: "v0.2.4"}); err != nil {
		t.Fatalf("the minor version before: %v", err)
	}
	// A run connected before the controller's upgrade keeps reporting.
	h.srv.version = "v0.4.0"
	_, _, err = c.Status(context.Background(), agentapi.Status{Seq: 1, AgentVersion: "v0.2.4", AgentTime: h.srv.now(), Host: hostJSON(t, 16)})
	wantCode(t, err, agentapi.CodeVersionUnsupported)
}

func TestConnectFromANewRunStopsTheOldRunsRunners(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.join("fsn1-01")
	h.connect(a, run1)
	h.place(a, "fc-1", nil)

	c := h.connect(a, agentapi.Run{Number: 2, ID: "bbbb"})
	if h.srv.jit.size() != 0 {
		t.Fatal("the stopped runner's JIT config was kept")
	}
	// Its registration is still on GitHub, so it stays stopping until its
	// worker removes it, but its room is free.
	rn := h.runner("fc-1")
	if rn.VMGoneAt == nil {
		t.Fatal("the restarted agent's runner still holds room")
	}
	if rn.Phase != agentapi.PhaseStopping || rn.Desired != agentapi.DesiredStopped || rn.EndReason != "agent-restarted" {
		t.Fatalf("runner is %s, desired %s, ended %q", rn.Phase, rn.Desired, rn.EndReason)
	}
	got, _, err := c.Assignments(ctx, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Runners) != 1 || got.Runners[0].Phase != agentapi.PhaseStopping || got.Runners[0].JITConfig != "" {
		t.Fatalf("full list after the restart: %+v", got.Runners)
	}
}

func TestConnectFromANewRunStopsRegisteringRunners(t *testing.T) {
	h := newHarness(t)
	a := h.join("fsn1-01")
	h.connect(a, run1)
	h.placeOnly(a, "fc-1", nil, false)

	h.connect(a, agentapi.Run{Number: 2, ID: "bbbb"})
	// No registration was requested yet, and no microVM exists: nothing is
	// left of it.
	rn := h.runner("fc-1")
	if rn.Phase != agentapi.PhaseTerminated || rn.EndReason != "agent-restarted" || rn.VMGoneAt == nil {
		t.Fatalf("a registering runner survived the restart: %s, ended %q", rn.Phase, rn.EndReason)
	}
}

func TestConcurrentConnectsFromOneRun(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.join("fsn1-01")
	h.connect(a, run1)
	run2 := agentapi.Run{Number: 2, ID: "bbbb"}
	// Both are authenticated against run 1; the other commits first.
	h.between(func() {
		if _, _, err := h.as(a, run2).Connect(ctx, agentapi.ConnectRequest{}); err != nil {
			t.Error(err)
		}
	})
	if _, _, err := h.as(a, run2).Connect(ctx, agentapi.ConnectRequest{}); err != nil {
		t.Fatalf("a concurrent retry of the same run was refused: %v", err)
	}
}

func TestWorkFromAReplacedRunIsRefused(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.join("fsn1-01")
	c1 := h.connect(a, run1)
	h.place(a, "fc-1", nil)

	// Authenticated as run 1, then run 2 connects before it acts.
	run2 := agentapi.Run{Number: 2, ID: "bbbb"}
	h.between(func() { h.commitRun(a, run2) })
	_, _, err := c1.Status(ctx, agentapi.Status{Seq: 1, Host: hostJSON(t, 8), Images: json.RawMessage(`[]`)})
	wantCode(t, err, agentapi.CodeRunSuperseded)
	if facts := h.facts(a); facts.CPUs != 0 {
		t.Fatal("a replaced run's report was applied")
	}

	c2 := h.as(a, run2)
	h.between(func() { h.commitRun(a, agentapi.Run{Number: 3, ID: "cccc"}) })
	got, _, err := c2.Assignments(ctx, 0, 0)
	wantCode(t, err, agentapi.CodeRunSuperseded)
	if len(got.Runners) != 0 {
		t.Fatal("a replaced run was sent assignments")
	}
}

func TestReportsAreAppliedInOrder(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.join("fsn1-01")
	c := h.connect(a, run1)
	images := json.RawMessage(`[]`)

	// Report 5 is overtaken by report 6 while it waits to be applied.
	h.between(func() {
		if _, _, err := c.Status(ctx, agentapi.Status{Seq: 6, Host: hostJSON(t, 16), Images: images}); err != nil {
			t.Error(err)
		}
	})
	if _, _, err := c.Status(ctx, agentapi.Status{Seq: 5, Host: hostJSON(t, 8), Images: images}); err != nil {
		t.Fatal(err)
	}
	if facts := h.facts(a); facts.CPUs != 16 {
		t.Fatalf("the older report overwrote the newer: %d CPUs", facts.CPUs)
	}
}

func TestAssignments(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.srv.firecracker = func() string { return "1.18.0" }
	h.srv.images = func(context.Context, db.Server) ([]agentapi.ImageSpec, error) {
		return []agentapi.ImageSpec{{Reference: "img@sha256:1", DiskGiB: []int{20}}}, nil
	}
	a := h.join("fsn1-01")
	c := h.connect(a, run1)

	empty, _, err := c.Assignments(ctx, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !empty.Full || empty.Revision < 1 || len(empty.Runners) != 0 || empty.Firecracker.Version != "1.18.0" || len(empty.Images) != 1 {
		t.Fatalf("first full list: %+v", empty)
	}

	stopAt := time.Now().Add(time.Hour).UnixMilli()
	h.place(a, "fc-1", &stopAt)
	full, _, err := c.Assignments(ctx, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !full.Full || len(full.Runners) != 1 || full.Revision <= empty.Revision {
		t.Fatalf("full list: %+v", full)
	}
	r := full.Runners[0]
	if r.Phase != agentapi.PhaseStarting || r.JITConfig != "jit-fc-1" || r.CACerts != "ca-certs" || r.Image != "img@sha256:1" || r.VCPUs != 2 || r.MemoryMiB != 4096 || r.DiskGiB != 20 {
		t.Fatalf("assignment: %+v", r)
	}
	if r.StopIn == nil || *r.StopIn < 3590 || *r.StopIn > 3600 {
		t.Fatalf("stopIn = %v, want about an hour", r.StopIn)
	}

	// Nothing new: an empty answer at once with no wait.
	none, _, err := c.Assignments(ctx, full.Revision, 0)
	if err != nil || none.Full || len(none.Runners) != 0 || none.Revision != full.Revision {
		t.Fatalf("no changes: %+v, %v", none, err)
	}

	// Once idle, the JIT config isn't sent, and the watch hears about it.
	if err := h.st.Tx(ctx, func(q *db.Queries) error {
		rev, err := q.NextRevision(ctx)
		if err != nil {
			return err
		}
		_, err = q.MarkIdle(ctx, db.MarkIdleParams{Now: time.Now().UnixMilli(), Revision: rev, Name: "fc-1"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	idle, _, err := c.Assignments(ctx, full.Revision, 0)
	if err != nil || len(idle.Runners) != 1 || idle.Runners[0].Phase != agentapi.PhaseIdle || idle.Runners[0].JITConfig != "" {
		t.Fatalf("after idle: %+v, %v", idle, err)
	}
	if h.srv.jit.size() != 0 {
		t.Fatal("the JIT config was kept after its runner left starting")
	}
}

// poll starts a long poll and returns its result on a channel.
type pollResult struct {
	a   agentapi.Assignments
	err error
	in  time.Duration
}

func poll(c *agentapi.Client, since int64, wait time.Duration) <-chan pollResult {
	out := make(chan pollResult, 1)
	go func() {
		start := time.Now()
		a, _, err := c.Assignments(context.Background(), since, wait)
		out <- pollResult{a, err, time.Since(start)}
	}()
	return out
}

func waitFor(t *testing.T, ch <-chan pollResult) pollResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(10 * time.Second):
		t.Fatal("the long poll didn't end")
		return pollResult{}
	}
}

// waitPolling waits until the server's long poll is registered.
func (h *harness) waitPolling(serverID string) {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		h.srv.mu.Lock()
		st := h.srv.servers[serverID]
		polling := st != nil && st.poll != nil
		h.srv.mu.Unlock()
		if polling {
			// It took its wake channels before registering.
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.t.Fatal("the long poll never started")
}

func TestLongPollWakesOnAChange(t *testing.T) {
	h := newHarness(t)
	a := h.join("fsn1-01")
	c := h.connect(a, run1)
	rev, _ := h.st.Read.CurrentRevision(context.Background())

	ch := poll(c, rev, 30*time.Second)
	h.waitPolling(a.id)
	h.place(a, "fc-1", nil)
	r := waitFor(t, ch)
	if r.err != nil || len(r.a.Runners) != 1 || r.a.Runners[0].Name != "fc-1" {
		t.Fatalf("woken poll: %+v, %v", r.a, r.err)
	}
}

func TestLongPollWaitsThenAnswersEmpty(t *testing.T) {
	h := newHarness(t)
	a := h.join("fsn1-01")
	c := h.connect(a, run1)
	rev, _ := h.st.Read.CurrentRevision(context.Background())

	r := waitFor(t, poll(c, rev, 300*time.Millisecond))
	if r.err != nil || len(r.a.Runners) != 0 || r.in < 250*time.Millisecond {
		t.Fatalf("poll: %+v, %v after %s", r.a, r.err, r.in)
	}
}

func TestANewPollEndsThePrevious(t *testing.T) {
	h := newHarness(t)
	a := h.join("fsn1-01")
	c := h.connect(a, run1)
	rev, _ := h.st.Read.CurrentRevision(context.Background())

	first := poll(c, rev, 30*time.Second)
	h.waitPolling(a.id)
	second := poll(c, rev, 30*time.Second)
	r := waitFor(t, first)
	if r.err != nil || len(r.a.Runners) != 0 {
		t.Fatalf("the replaced poll: %+v, %v", r.a, r.err)
	}
	h.srv.shutdown()
	if r := waitFor(t, second); r.err != nil {
		t.Fatalf("shutdown: %v", r.err)
	}
	// A poll that arrives after shutdown began doesn't wait either.
	rev2, _ := h.st.Read.CurrentRevision(context.Background())
	if r := waitFor(t, poll(c, rev2, 30*time.Second)); r.err != nil || r.in > 5*time.Second {
		t.Fatalf("a poll after shutdown: %v after %s", r.err, r.in)
	}
}

func TestAnImageChangeWakesPollsWithTheNewImages(t *testing.T) {
	h := newHarness(t)
	var ref atomic.Pointer[string]
	old, updated := "img@sha256:1", "img@sha256:2"
	ref.Store(&old)
	h.srv.images = func(context.Context, db.Server) ([]agentapi.ImageSpec, error) {
		return []agentapi.ImageSpec{{Reference: *ref.Load(), DiskGiB: []int{20}}}, nil
	}
	a := h.join("fsn1-01")
	c := h.connect(a, run1)
	rev, _ := h.st.Read.CurrentRevision(context.Background())

	ch := poll(c, rev, 30*time.Second)
	h.waitPolling(a.id)
	ref.Store(&updated)
	h.srv.notify.changedAll()
	r := waitFor(t, ch)
	if r.err != nil || len(r.a.Images) != 1 || r.a.Images[0].Reference != updated {
		t.Fatalf("woken poll: %+v, %v", r.a, r.err)
	}
}

func TestAReplacedPollDoesntTakeTheSlotBack(t *testing.T) {
	h := newHarness(t)
	a := h.join("fsn1-01")
	c := h.connect(a, run1)
	rev, _ := h.st.Read.CurrentRevision(context.Background())

	first := poll(c, rev, 30*time.Second)
	h.waitPolling(a.id)
	h.srv.mu.Lock()
	firstSlot := h.srv.servers[a.id].poll
	h.srv.mu.Unlock()
	// The first poll wakes on a change, and before it goes round again a
	// second poll replaces it.
	handoff := make(chan (<-chan pollResult), 1)
	h.between(func() {
		handoff <- poll(c, rev, 30*time.Second)
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			h.srv.mu.Lock()
			slot := h.srv.servers[a.id].poll
			h.srv.mu.Unlock()
			if slot != nil && slot != firstSlot {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Error("the second poll never registered")
	})
	h.srv.notify.changed(a.id)
	if r := waitFor(t, first); r.err != nil {
		t.Fatal(r.err)
	}
	second := <-handoff
	select {
	case r := <-second:
		t.Fatalf("the replaced poll ended the newer one: %+v, %v", r.a, r.err)
	case <-time.After(300 * time.Millisecond):
	}
	// A third replaces the second without closing a closed channel.
	third := poll(c, rev, 30*time.Second)
	if r := waitFor(t, second); r.err != nil {
		t.Fatal(r.err)
	}
	h.srv.shutdown()
	if r := waitFor(t, third); r.err != nil {
		t.Fatal(r.err)
	}
}

func TestAPollThatTimesOutChecksItsRunAgain(t *testing.T) {
	h := newHarness(t)
	a := h.join("fsn1-01")
	c := h.connect(a, run1)
	rev, _ := h.st.Read.CurrentRevision(context.Background())

	ch := poll(c, rev, 500*time.Millisecond)
	h.waitPolling(a.id)
	// No notification: only the timeout wakes it.
	h.commitRun(a, agentapi.Run{Number: 2, ID: "bbbb"})
	wantCode(t, waitFor(t, ch).err, agentapi.CodeRunSuperseded)
}

func TestAWaitingPollSeesItsServerDeleted(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.join("fsn1-01")
	c := h.connect(a, run1)
	rev, _ := h.st.Read.CurrentRevision(ctx)

	ch := poll(c, rev, 30*time.Second)
	h.waitPolling(a.id)
	if err := h.st.Tx(ctx, func(q *db.Queries) error {
		_, err := q.DeleteServer(ctx, a.id)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	h.srv.notify.changed(a.id)
	wantCode(t, waitFor(t, ch).err, agentapi.CodeIdentityRevoked)
}

func hostJSON(t *testing.T, cpus int) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(agentapi.Host{
		OS: "Ubuntu 24.04", CPUs: cpus, MemoryMiB: 8192,
		Allocatable: agentapi.Allocatable{VCPUs: cpus, MemoryMiB: 4096, DiskGiB: 100, MicroVMs: 10, ParallelLaunches: 2},
		Checks:      []agentapi.Check{{Name: "kvm", OK: true}},
		Usage:       agentapi.Usage{DiskFreeGiB: 500},
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestStatus(t *testing.T) {
	h := newHarness(t)
	advance := h.fakeClock()
	ctx := context.Background()
	a := h.join("fsn1-01")
	c := h.connect(a, run1)
	images := json.RawMessage(`[{"digest":"sha256:1","diskGiB":20,"state":"ready"}]`)

	if _, _, err := c.Status(ctx, agentapi.Status{Seq: 5, Host: hostJSON(t, 8), Images: images}); err != nil {
		t.Fatal(err)
	}
	server, _ := h.st.Read.GetServer(ctx, a.id)
	var facts serverFacts
	var capacity agentapi.Allocatable
	if json.Unmarshal([]byte(server.Facts), &facts) != nil || json.Unmarshal([]byte(server.Capacity), &capacity) != nil {
		t.Fatalf("facts %q, capacity %q", server.Facts, server.Capacity)
	}
	if facts.CPUs != 8 || capacity.MemoryMiB != 4096 || server.LastSeenAt == 0 || server.Checks == "" || server.Images == "" {
		t.Fatalf("server after a report: %+v", server)
	}
	renewed, ok := h.srv.leaseRenewed(a.id)
	if !ok || time.Since(renewed) > time.Minute {
		t.Fatal("the report didn't renew the lease")
	}

	// A late or repeated report changes nothing.
	for _, seq := range []int64{5, 4} {
		if _, _, err := c.Status(ctx, agentapi.Status{Seq: seq, AgentVersion: "stale", Host: hostJSON(t, 99), Images: images}); err != nil {
			t.Fatal(err)
		}
	}
	if got := h.srv.webTelemetry(a.id).agentVersion; got != "test" {
		t.Fatalf("an old report changed the agent version to %q", got)
	}
	server, _ = h.st.Read.GetServer(ctx, a.id)
	_ = json.Unmarshal([]byte(server.Facts), &facts)
	if facts.CPUs != 8 {
		t.Fatalf("an old report was applied: %d CPUs", facts.CPUs)
	}
	advance(factsEvery)
	if _, _, err := c.Status(ctx, agentapi.Status{Seq: 6, AgentVersion: "updated", AgentTime: h.srv.now().Add(6 * time.Second), Host: hostJSON(t, 16), Images: images}); err != nil {
		t.Fatal(err)
	}
	telemetry := h.srv.webTelemetry(a.id)
	if telemetry.agentVersion != "updated" || telemetry.clockSkew == nil || *telemetry.clockSkew != 6 {
		t.Fatalf("the accepted report didn't publish version and clock skew: %+v", telemetry)
	}
	server, _ = h.st.Read.GetServer(ctx, a.id)
	_ = json.Unmarshal([]byte(server.Facts), &facts)
	if facts.CPUs != 16 {
		t.Fatalf("a newer report wasn't applied: %d CPUs", facts.CPUs)
	}

	_, _, err := c.Status(ctx, agentapi.Status{Seq: 7, Host: json.RawMessage(`{"cpus":"many"}`), Images: images})
	wantCode(t, err, agentapi.CodeBadRequest)
	big, _ := json.Marshal(agentapi.Host{OS: strings.Repeat("x", agentapi.MaxHostBytes)})
	_, _, err = c.Status(ctx, agentapi.Status{Seq: 8, Host: big, Images: images})
	wantCode(t, err, agentapi.CodeTooLarge)
}

func TestStatusRefusesANullHost(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.join("fsn1-01")
	c := h.connect(a, run1)
	if _, _, err := c.Status(ctx, agentapi.Status{Seq: 1, Host: hostJSON(t, 8), Images: json.RawMessage(`[]`)}); err != nil {
		t.Fatal(err)
	}
	_, _, err := c.Status(ctx, agentapi.Status{Seq: 2, Host: json.RawMessage(`null`), Images: json.RawMessage(`[]`)})
	wantCode(t, err, agentapi.CodeBadRequest)
	if facts := h.facts(a); facts.CPUs != 8 {
		t.Fatalf("a null host replaced the facts: %d CPUs", facts.CPUs)
	}
}

func TestLastSeenIsWrittenAtMostEvery30Seconds(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	var clock atomic.Int64
	start := time.Now()
	clock.Store(start.UnixMilli())
	h.srv.now = func() time.Time { return time.UnixMilli(clock.Load()) }
	a := h.join("fsn1-01")
	c := h.connect(a, run1)
	lastSeen := func() int64 {
		server, err := h.st.Read.GetServer(ctx, a.id)
		if err != nil {
			t.Fatal(err)
		}
		return server.LastSeenAt
	}
	report := func(seq int64, cpus int, after time.Duration) {
		t.Helper()
		clock.Store(start.Add(after).UnixMilli())
		if _, _, err := c.Status(ctx, agentapi.Status{Seq: seq, Host: hostJSON(t, cpus), Images: json.RawMessage(`[]`)}); err != nil {
			t.Fatal(err)
		}
	}
	report(1, 8, 0)
	first := lastSeen()
	// Changed facts 10 seconds later are written; the last-seen time isn't.
	report(2, 16, 10*time.Second)
	if got := lastSeen(); got != first {
		t.Fatalf("last seen moved %d ms after 10 seconds", got-first)
	}
	if facts := h.facts(a); facts.CPUs != 16 {
		t.Fatalf("changed facts weren't written: %d CPUs", facts.CPUs)
	}
	report(3, 16, 31*time.Second)
	if got := lastSeen(); got != start.Add(31*time.Second).UnixMilli() {
		t.Fatalf("last seen not written after 31 seconds: %d", got-first)
	}
}

func hostWithUsage(t *testing.T, cpus int, load float64) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(agentapi.Host{CPUs: cpus, Usage: agentapi.Usage{Load1: load}})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestFactWritesAreBounded(t *testing.T) {
	h := newHarness(t)
	advance := h.fakeClock()
	ctx := context.Background()
	a := h.join("fsn1-01")
	c := h.connect(a, run1)
	images := json.RawMessage(`[]`)
	seq := int64(0)
	report := func(host json.RawMessage) {
		t.Helper()
		seq++
		if _, _, err := c.Status(ctx, agentapi.Status{Seq: seq, Host: host, Images: images}); err != nil {
			t.Fatal(err)
		}
	}
	report(hostWithUsage(t, 8, 1))

	// Usage alone isn't a change: it's written with the last-seen time.
	advance(10 * time.Second)
	report(hostWithUsage(t, 8, 2))
	if f := h.facts(a); f.Usage.Load1 != 1 {
		t.Fatalf("usage alone was written after 10 seconds: load %v", f.Usage.Load1)
	}
	advance(25 * time.Second)
	report(hostWithUsage(t, 8, 3))
	if f := h.facts(a); f.Usage.Load1 != 3 {
		t.Fatalf("usage wasn't written with the last-seen time: load %v", f.Usage.Load1)
	}

	// Changed facts are written at most every factsEvery; one held back
	// goes with a later report.
	advance(time.Second)
	report(hostWithUsage(t, 16, 3))
	if f := h.facts(a); f.CPUs != 8 {
		t.Fatalf("facts were written a second after the last write: %d CPUs", f.CPUs)
	}
	advance(factsEvery)
	report(hostWithUsage(t, 16, 3))
	if f := h.facts(a); f.CPUs != 16 {
		t.Fatalf("held-back facts weren't written later: %d CPUs", f.CPUs)
	}
}

func TestStatusDoneAndResync(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.join("fsn1-01")
	b := h.join("fsn1-02")
	c := h.connect(a, run1)
	h.connect(b, run1)
	h.place(a, "fc-mine", nil)
	h.place(b, "fc-theirs", nil)
	images := json.RawMessage(`[]`)

	status := func(seq int64, vms ...agentapi.MicroVM) agentapi.StatusResponse {
		t.Helper()
		resp, _, err := c.Status(ctx, agentapi.Status{Seq: seq, Host: hostJSON(t, 8), Images: images, MicroVMs: vms})
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	// Expected and running, or ended but not yet finished with: nothing.
	resp := status(1, agentapi.MicroVM{Name: "fc-mine", State: agentapi.VMRunning})
	if len(resp.Done) != 0 || resp.Resync {
		t.Fatalf("expected microVM: %+v", resp)
	}
	resp = status(2, agentapi.MicroVM{Name: "fc-mine", State: agentapi.VMExited})
	if len(resp.Done) != 0 || resp.Resync {
		t.Fatalf("ended microVM whose runner isn't terminated: %+v", resp)
	}
	// Ended and unknown: done.
	resp = status(3, agentapi.MicroVM{Name: "fc-gone", State: agentapi.VMFailed})
	if len(resp.Done) != 1 || resp.Done[0] != "fc-gone" || resp.Resync {
		t.Fatalf("ended unknown microVM: %+v", resp)
	}
	// Running but unknown, or placed on another server: resync.
	for i, name := range []string{"fc-unknown", "fc-theirs"} {
		resp = status(int64(4+i), agentapi.MicroVM{Name: name, State: agentapi.VMBooting})
		if !resp.Resync || len(resp.Done) != 0 {
			t.Fatalf("%s: %+v", name, resp)
		}
	}
}

func TestEnsureRevisionStartsAtOne(t *testing.T) {
	st := openStore(t)
	ctx := context.Background()
	for range 2 {
		if err := ensureRevision(ctx, st); err != nil {
			t.Fatal(err)
		}
		if rev, _ := st.Read.CurrentRevision(ctx); rev != 1 {
			t.Fatalf("revision %d, want 1", rev)
		}
	}
}

func TestEveryAnswerNamesTheController(t *testing.T) {
	h := newHarness(t)
	req, _ := http.NewRequest(http.MethodGet, h.url+agentapi.PathAssignments, nil)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: tlsConfig(h.roots)}}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get(agentapi.HeaderController) != h.srv.instance {
		t.Fatalf("status %d, controller %q", resp.StatusCode, resp.Header.Get(agentapi.HeaderController))
	}
}

func TestATimedOutAnswerNamesTheController(t *testing.T) {
	h := newHarness(t)
	h.srv.timeout = 100 * time.Millisecond
	a := h.join("s1")
	c := h.connect(a, run1)
	release := make(chan struct{})
	defer close(release)
	// Held up before it takes the apply lock, past its handling time.
	h.between(func() { <-release })
	_, controller, err := c.Status(context.Background(), agentapi.Status{Seq: 1, Host: hostJSON(t, 8), Images: json.RawMessage(`[]`)})
	if !agentapi.HasCode(err, agentapi.CodeUnavailable) {
		t.Fatalf("got %v", err)
	}
	if controller != h.srv.instance {
		t.Fatalf("controller %q, want %q", controller, h.srv.instance)
	}
}
