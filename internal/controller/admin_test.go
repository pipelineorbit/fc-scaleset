package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
)

func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "fcs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func TestTheAdminSocketIsPrivate(t *testing.T) {
	path := filepath.Join(shortDir(t), "run", "c.sock")
	// A socket left behind by a controller that stopped uncleanly.
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	stale, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	stale.(*net.UnixListener).SetUnlinkOnClose(false)
	stale.Close()

	ln, err := listenAdmin(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	for p, want := range map[string]os.FileMode{filepath.Dir(path): 0o700, path: 0o600} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s is %#o, want %#o", p, got, want)
		}
	}
}

func TestTheAdminSocketMakesItsDirectory(t *testing.T) {
	path := filepath.Join(shortDir(t), "a", "b", "c.sock")
	ln, err := listenAdmin(path)
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	if info, err := os.Stat(filepath.Dir(path)); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("%v %v", info.Mode(), err)
	}
}

func TestTheAdminSocketNeedsAPrivateDirectory(t *testing.T) {
	// Such as /run or /tmp: never made private, which would lock others out.
	shared := filepath.Join(shortDir(t), "shared")
	if err := os.Mkdir(shared, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(shared, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := listenAdmin(filepath.Join(shared, "c.sock")); err == nil || !strings.Contains(err.Error(), "mode 0700") {
		t.Fatalf("got %v", err)
	}
	if info, _ := os.Stat(shared); info.Mode().Perm() != 0o755 {
		t.Fatalf("the directory's mode changed to %#o", info.Mode().Perm())
	}
	if _, err := os.Lstat(filepath.Join(shared, "c.sock")); err == nil {
		t.Fatal("a socket was made")
	}
}

func TestTheAdminSocketLeavesALiveOneAlone(t *testing.T) {
	path := filepath.Join(shortDir(t), "c.sock")
	live, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	if _, err := listenAdmin(path); err == nil || !strings.Contains(err.Error(), "another controller is listening") {
		t.Fatalf("got %v", err)
	}
	// Still the first one's.
	go func() {
		if c, err := live.Accept(); err == nil {
			c.Close()
		}
	}()
	c, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("the live socket was replaced: %v", err)
	}
	c.Close()
}

func TestTheAdminSocketLeavesOtherFilesAlone(t *testing.T) {
	path := filepath.Join(shortDir(t), "c.sock")
	if err := os.WriteFile(path, []byte("important"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := listenAdmin(path); err == nil || !strings.Contains(err.Error(), "isn't a socket") {
		t.Fatalf("got %v", err)
	}
	if raw, _ := os.ReadFile(path); string(raw) != "important" {
		t.Fatal("the file was replaced")
	}
}

func TestJoinTokenRequestsAreChecked(t *testing.T) {
	ok := JoinTokenRequest{Uses: 1, TTL: "1h", Labels: map[string]string{"pool": "large"}, Dedicated: []string{"pool"}}
	if _, err := ok.check(); err != nil {
		t.Fatal(err)
	}
	// Whatever a scale set's serverLabels may ask for.
	long := strings.Repeat("a", 64)
	for _, labels := range []map[string]string{{"_pool": "large"}, {".a": "-b"}, {long: long}} {
		if _, err := (JoinTokenRequest{Uses: 1, TTL: "1h", Labels: labels}).check(); err != nil {
			t.Errorf("%v: %v", labels, err)
		}
		if !validLabel.MatchString(slices.Collect(maps.Keys(labels))[0]) {
			t.Errorf("%v: the config would reject it", labels)
		}
	}
	for name, req := range map[string]JoinTokenRequest{
		"no uses":                  {Uses: 0, TTL: "1h"},
		"too many uses":            {Uses: 1001, TTL: "1h"},
		"too short":                {Uses: 1, TTL: "30s"},
		"too long":                 {Uses: 1, TTL: "31d"},
		"not a duration":           {Uses: 1, TTL: "soon"},
		"a bad label":              {Uses: 1, TTL: "1h", Labels: map[string]string{"po ol": "x"}},
		"dedicated to a non-label": {Uses: 1, TTL: "1h", Dedicated: []string{"pool"}},
		"an empty label value":     {Uses: 1, TTL: "1h", Labels: map[string]string{"pool": ""}},
		"a label too long":         {Uses: 1, TTL: "1h", Labels: map[string]string{strings.Repeat("a", 65): "x"}},
	} {
		if _, err := req.check(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestTheAdminClientReadsALargeFleet(t *testing.T) {
	path := filepath.Join(shortDir(t), "c.sock")
	ln, err := listenAdmin(path)
	if err != nil {
		t.Fatal(err)
	}
	// Over the 4 MiB the client used to stop at.
	facts := json.RawMessage(`{"pad":"` + strings.Repeat("x", 4<<10) + `"}`)
	want := make([]ServerInfo, 1500)
	for i := range want {
		want[i] = ServerInfo{Name: fmt.Sprintf("s%d", i), Facts: facts}
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(want)
	})}
	go srv.Serve(ln)
	defer srv.Close()
	got, err := NewAdminClient(path).Servers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) || got[len(got)-1].Name != "s1499" {
		t.Fatalf("got %d servers", len(got))
	}
}

func TestOnlyOneControllerTakesTheAdminSocket(t *testing.T) {
	// Every start that finds the socket stale waits, so the others catch up.
	adminProbed = func() { time.Sleep(20 * time.Millisecond) }
	defer func() { adminProbed = nil }()
	for round := range 5 {
		path := filepath.Join(shortDir(t), "c.sock")
		stale, err := net.Listen("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		stale.(*net.UnixListener).SetUnlinkOnClose(false)
		stale.Close()

		const starts = 8
		results := make(chan net.Listener, starts)
		var ready sync.WaitGroup
		ready.Add(starts)
		begin := make(chan struct{})
		for range starts {
			go func() {
				ready.Done()
				<-begin
				ln, err := listenAdmin(path)
				if err != nil {
					ln = nil
				}
				results <- ln
			}()
		}
		ready.Wait()
		close(begin)
		var winners []net.Listener
		for range starts {
			if ln := <-results; ln != nil {
				winners = append(winners, ln)
			}
		}
		if len(winners) != 1 {
			for _, ln := range winners {
				ln.Close()
			}
			t.Fatalf("round %d: %d controllers listen", round, len(winners))
		}
		// The socket is the winner's.
		go func() {
			if c, err := winners[0].Accept(); err == nil {
				c.Close()
			}
		}()
		c, err := net.Dial("unix", path)
		if err != nil {
			t.Fatalf("round %d: the winner's socket is gone: %v", round, err)
		}
		c.Close()
		winners[0].Close()
		// Closing it lets the next controller start.
		ln, err := listenAdmin(path)
		if err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		ln.Close()
	}
}

func TestAdminServerActionsAndJoinTokens(t *testing.T) {
	h := newHarness(t)
	a := h.join("fsn1-01")
	h.place(a, "fc-1", nil)
	changed := 0
	path := filepath.Join(shortDir(t), "c.sock")
	ln, err := listenAdmin(path)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: adminHandler(adminDeps{
		store: h.st, caDER: []byte("ca"), logger: slog.New(slog.DiscardHandler),
		health: func(string) string { return healthReady }, changed: func() { changed++ },
	})}
	go srv.Serve(ln)
	defer srv.Close()
	c := NewAdminClient(path)
	ctx := context.Background()
	server := func() db.Server {
		s, err := h.st.Read.GetServerByName(ctx, "fsn1-01")
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	if err := c.ServerAction(ctx, "fsn1-01", "cordon"); err != nil || server().Cordoned != 1 || server().Draining != 0 {
		t.Fatalf("cordon: %v %+v", err, server())
	}
	if err := c.ServerAction(ctx, "fsn1-01", "drain"); err != nil || server().Cordoned != 1 || server().Draining != 1 {
		t.Fatalf("drain: %v %+v", err, server())
	}
	if err := c.ServerAction(ctx, "fsn1-01", "uncordon"); err != nil || server().Cordoned != 0 || server().Draining != 0 {
		t.Fatalf("uncordon: %v %+v", err, server())
	}
	if changed != 3 {
		t.Fatalf("told of %d changes", changed)
	}
	if err := c.ServerAction(ctx, "nope", "cordon"); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("unknown server: %v", err)
	}
	events, err := h.st.Read.ListEvents(ctx, db.ListEventsParams{Before: strings.Repeat("Z", 26), Object: "server/fsn1-01", PageSize: 10})
	if err != nil || len(events) != 3 {
		t.Fatalf("events %d %v", len(events), err)
	}

	runners, err := c.ServerRunners(ctx, "fsn1-01")
	if err != nil || len(runners) != 1 || runners[0].Name != "fc-1" || runners[0].Phase != "starting" {
		t.Fatalf("runners %+v %v", runners, err)
	}

	tok, err := c.CreateJoinToken(ctx, JoinTokenRequest{Uses: 2, TTL: "1h", Labels: map[string]string{"zone": "x"}})
	if err != nil {
		t.Fatal(err)
	}
	tokens, err := c.JoinTokens(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var found *JoinTokenInfo
	for i := range tokens {
		if tokens[i].ID == tok.ID {
			found = &tokens[i]
		}
	}
	if found == nil || found.UsesLeft != 2 || found.Labels["zone"] != "x" {
		t.Fatalf("tokens %+v", tokens)
	}
	raw, _ := json.Marshal(tokens)
	if strings.Contains(string(raw), tok.Token) {
		t.Fatal("the list holds a token's secret")
	}
	if err := c.DeleteJoinToken(ctx, tok.ID); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteJoinToken(ctx, tok.ID); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("deleted twice: %v", err)
	}
}

func TestAdminReadViews(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.join("fsn1-01")
	h.place(a, "fc-1", nil)
	h.tx(func(q *db.Queries, _ int64) error {
		cfg, _ := json.Marshal(ScaleSetConfig{Name: "other", MaxRunners: 3})
		if err := q.UpsertScaleSet(ctx, db.UpsertScaleSetParams{Name: "other", Config: string(cfg), Now: 1}); err != nil {
			return err
		}
		if err := q.InsertRunner(ctx, db.InsertRunnerParams{Name: "fc-2", ScaleSet: "other", VCPUs: 2, MemoryMiB: 4096, DiskGiB: 20, CreatedAt: 1}); err != nil {
			return err
		}
		status, _ := json.Marshal(workerStatus{Listening: true, Desired: 2, Assigned: 1, Phases: map[string]int64{"pending": 1}})
		if err := q.SetScaleSetStatus(ctx, db.SetScaleSetStatusParams{Status: string(status), Name: "other"}); err != nil {
			return err
		}
		return recordEvent(ctx, q, time.Now(), event{severity: "warning", kind: "server-lost", object: "server/fsn1-01", message: "gone"})
	})
	brk := newBreakers(slog.New(slog.DiscardHandler), time.Now)
	for _, name := range []string{"x", "y", "z"} {
		brk.ended(db.Runner{Name: name, ScaleSet: "other", ServerID: &a.id}, endExited)
	}
	path := filepath.Join(shortDir(t), "c.sock")
	ln, err := listenAdmin(path)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: adminHandler(adminDeps{
		store: h.st, logger: slog.New(slog.DiscardHandler), health: func(string) string { return healthReady }, breakers: brk.list,
	})}
	go srv.Serve(ln)
	defer srv.Close()
	c := NewAdminClient(path)

	sets, err := c.ScaleSets(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var other *ScaleSetInfo
	for i := range sets {
		if sets[i].Name == "other" {
			other = &sets[i]
		}
	}
	if other == nil || !other.Listening || other.Desired != 2 || other.MaxRunners != 3 || other.Phases["pending"] != 1 ||
		len(other.BreakersOpenOn) != 1 || other.BreakersOpenOn[0] != "fsn1-01" {
		t.Fatalf("scale sets %+v", sets)
	}

	all, err := c.Runners(ctx, "", "")
	if err != nil || len(all) != 2 {
		t.Fatalf("runners %+v %v", all, err)
	}
	some, err := c.Runners(ctx, "other", "")
	if err != nil || len(some) != 1 || some[0].Name != "fc-2" {
		t.Fatalf("by scale set %+v %v", some, err)
	}
	some, err = c.Runners(ctx, "", "fsn1-01")
	if err != nil || len(some) != 1 || some[0].Name != "fc-1" || some[0].Server != "fsn1-01" {
		t.Fatalf("by server %+v %v", some, err)
	}
	if some, err := c.Runners(ctx, "other", "fsn1-01"); err != nil || len(some) != 0 {
		t.Fatalf("by both %+v %v", some, err)
	}
	if _, err := c.Runners(ctx, "", "nope"); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("unknown server: %v", err)
	}

	breakers, err := c.Breakers(ctx)
	if err != nil || len(breakers) != 1 || breakers[0].ScaleSet != "other" || breakers[0].Server != "fsn1-01" || breakers[0].LastFailure != "z" {
		t.Fatalf("breakers %+v %v", breakers, err)
	}
	brk.sets[breakerKey{"other", a.id}].trial = "fc-probe"
	if breakers, err := c.Breakers(ctx); err != nil || breakers[0].Trial != "fc-probe" {
		t.Fatalf("breakers %+v %v", breakers, err)
	}
	events, err := c.Events(ctx, 5, "")
	if err != nil || len(events) != 1 || events[0].Kind != "server-lost" || events[0].Severity != "warning" {
		t.Fatalf("events %+v %v", events, err)
	}
}

func TestEventsKeepOnlySafeText(t *testing.T) {
	st := openStore(t)
	ctx := context.Background()
	if err := st.Tx(ctx, func(q *db.Queries) error {
		return recordEvent(ctx, q, time.Now(), event{severity: "warning", kind: "image-rejected", object: "scaleset/x", message: "bad\x1b[2Jtype\x07"})
	}); err != nil {
		t.Fatal(err)
	}
	events, err := st.Read.ListEvents(ctx, db.ListEventsParams{Before: strings.Repeat("Z", 26), PageSize: 1})
	if err != nil || len(events) != 1 || events[0].Message != "badtype" {
		t.Fatalf("%+v %v", events, err)
	}
}

func TestServersShowTheirAgentVersion(t *testing.T) {
	h := newHarness(t)
	h.connect(h.join("fsn1-01"), run1)
	h.join("fsn1-02")
	servers, err := adminFor(t, h).Servers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	versions := map[string]string{}
	for _, s := range servers {
		versions[s.Name] = s.AgentVersion
	}
	if want := map[string]string{"fsn1-01": "test", "fsn1-02": ""}; !maps.Equal(versions, want) {
		t.Fatalf("versions %v, want %v", versions, want)
	}
}
