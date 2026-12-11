package controller

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
	"github.com/pipelineorbit/fc-scaleset/internal/store"
	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
)

// Settings agents get when they connect.
const (
	reportInterval = 10 * time.Second
	leaseDuration  = 40 * time.Second
	// touchEvery bounds how often a server's last-seen time and usage are
	// written: leases live in memory, and usage changes with every report.
	touchEvery = 30 * time.Second
	// factsEvery bounds how often changed facts are written, whatever an
	// agent sends. A change held back is written with a later report.
	factsEvery = 5 * time.Second
	// Rate limits (docs/design/04-agent-protocol.md#limits): reports, one
	// a second per server averaged over 10 seconds; join attempts, 10 a
	// minute per address.
	reportRate, reportBurst = 1.0, 10.0
	joinRate, joinBurst     = 10.0 / 60, 10.0
	// limiterKeys bounds each limiter's memory.
	limiterKeys = 65536
)

// agentServer answers the agents: join, connect, watch and status
// (docs/design/04-agent-protocol.md).
type agentServer struct {
	store    *store.Store
	notify   *notifier
	jit      *jitCache
	logger   *slog.Logger
	instance string
	now      func() time.Time
	// version is the controller's own, which decides the agent versions it
	// supports.
	version string

	// firecracker and images are what every assignments answer carries.
	firecracker func() string
	images      func(ctx context.Context, server db.Server) ([]agentapi.ImageSpec, error)

	// fleet applies accepted reports.
	fleet *fleet
	// reported, if set, is told when a report has been published: its
	// figures may let the scheduler place runners.
	reported func()

	joinLimit, reportLimit *limiter

	// closing is set at shutdown: polls answer at once instead of waiting,
	// including ones that arrive after the waiting ones were woken.
	closing atomic.Bool

	// beforeLock, if set, runs before a request takes a server's apply
	// lock: tests use it to change things in between.
	beforeLock func(serverID string)
	// timeout is each request's handling time, besides a long poll's wait.
	timeout time.Duration

	// started is when this controller started: every server's lease runs
	// from then at the earliest, so a restart doesn't make servers look
	// lost.
	started time.Time

	mu      sync.Mutex
	servers map[string]*serverState
}

// serverState is what the controller keeps in memory about a server.
type serverState struct {
	// apply serializes, per server, the work that depends on which run is
	// current: connect, applying reports, and building answers. Each
	// re-reads the server's run from the database under it, and connect
	// commits a new run under it, so work from a replaced run can't go
	// ahead once the new run has connected.
	apply sync.Mutex

	// Guarded by agentServer.mu.
	run agentapi.Run
	// accepted is the highest seq that renewed the lease, applied the
	// highest whose report was applied: a late report renews nothing, and
	// one overtaken while it waited for apply changes nothing.
	accepted, applied int64
	// touched is when last_seen_at and usage were last written, wrote when
	// the report was last written, and lastFacts what it held apart from
	// usage.
	renewed, touched, wrote time.Time
	lastFacts               string
	// joined is when the server joined, if it did since the controller
	// started.
	joined       time.Time
	agentVersion string
	clashAt      time.Time
	// poll is closed to end the server's waiting long poll when a new one
	// arrives.
	poll chan struct{}
	// gen goes up whenever latest changes: a new report published or a new
	// run. A placement made from an older generation is dropped.
	gen uint64
	// latest is the last report applied from this run, which the
	// scheduler places by: the database's copy is written less often.
	latest *latestReport
}

// latestReport is what a server last reported about itself, and whether
// that report refused a runner, which holds the server until the next one.
// They're published together, so the scheduler never pairs one report's
// figures with another's hold.
type latestReport struct {
	host   agentapi.Host
	images []agentapi.ImageStatus
	at     time.Time
	held   bool
	// strays is how many microVMs the server runs that the controller
	// gave up on, which its agent is stopping.
	strays    int
	gen       uint64
	clockSkew *float64
}

func newAgentServer(st *store.Store, logger *slog.Logger) *agentServer {
	id := make([]byte, 8)
	rand.Read(id)
	s := &agentServer{
		store: st, notify: newNotifier(), jit: newJITCache(), logger: logger,
		instance: hex.EncodeToString(id), now: time.Now, timeout: requestTimeout, started: time.Now(),
		firecracker: func() string { return "" },
		images:      func(context.Context, db.Server) ([]agentapi.ImageSpec, error) { return []agentapi.ImageSpec{}, nil },
		servers:     map[string]*serverState{},
		joinLimit:   newLimiter(joinRate, joinBurst, limiterKeys),
		reportLimit: newLimiter(reportRate, reportBurst, limiterKeys),
	}
	newFleet(s)
	return s
}

// ensureRevision makes sure the revision counter is at least 1, so a full
// list at revision 0 only ever means a controller with nothing yet, which
// the agent paces.
func ensureRevision(ctx context.Context, st *store.Store) error {
	return st.Tx(ctx, func(q *db.Queries) error {
		rev, err := q.CurrentRevision(ctx)
		if err != nil || rev > 0 {
			return err
		}
		_, err = q.NextRevision(ctx)
		return err
	})
}

func (s *agentServer) handler() http.Handler {
	mux := http.NewServeMux()
	healthRoutes(func(p string, h func(http.ResponseWriter, *http.Request)) { mux.HandleFunc("GET "+p, h) }, s.store)
	mux.HandleFunc("POST "+agentapi.PathJoin, s.join)
	mux.HandleFunc("POST "+agentapi.PathConnect, s.connect)
	mux.HandleFunc("GET "+agentapi.PathAssignments, s.assignments)
	mux.HandleFunc("PUT "+agentapi.PathStatus, s.status)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Set outside the timeout, so its 503 carries them too.
		w.Header().Set(agentapi.HeaderController, s.instance)
		w.Header().Set("Cache-Control", "no-store")
		withRequestTimeout(mux, s.timeout).ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// decode reads a request body of at most limit bytes.
func decode(w http.ResponseWriter, r *http.Request, limit int64, v any) bool {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(err, &tooBig):
		agentapi.WriteError(w, http.StatusRequestEntityTooLarge, agentapi.CodeTooLarge, fmt.Sprintf("at most %d bytes", limit), 0)
		return false
	case err != nil:
		agentapi.WriteError(w, http.StatusBadRequest, agentapi.CodeBadRequest, "can't read the request", 0)
		return false
	}
	if err := json.Unmarshal(body, v); err != nil {
		agentapi.WriteError(w, http.StatusBadRequest, agentapi.CodeBadRequest, "the request isn't JSON of the right shape", 0)
		return false
	}
	return true
}

func (s *agentServer) unavailable(w http.ResponseWriter, what string, err error) {
	s.logger.Error("failed to answer an agent", "request", what, "error", err)
	agentapi.WriteError(w, http.StatusServiceUnavailable, agentapi.CodeUnavailable, "", 5*time.Second)
}

// limited answers 429 when key is over its limit.
func (s *agentServer) limited(w http.ResponseWriter, l *limiter, key string) bool {
	ok, wait := l.allow(key, s.now())
	if !ok {
		agentapi.WriteError(w, http.StatusTooManyRequests, agentapi.CodeTooManyRequests, "", wait)
	}
	return !ok
}

func (s *agentServer) join(w http.ResponseWriter, r *http.Request) {
	// Before anything else: a join needs no credentials, and a well-formed
	// one takes the store's only writer.
	if s.limited(w, s.joinLimit, clientKey(r)) {
		return
	}
	var req agentapi.JoinRequest
	if !decode(w, r, agentapi.MaxJoinBytes, &req) {
		return
	}
	tokenHash, hashErr := hex.DecodeString(req.TokenHash)
	if err := agentapi.ValidateServerName(req.Name); err != nil || hashErr != nil || len(tokenHash) != 32 {
		agentapi.WriteError(w, http.StatusBadRequest, agentapi.CodeBadRequest, "a join needs a valid name and a SHA-256 token hash", 0)
		return
	}
	tok, err := agentapi.ParseJoinToken(req.Token)
	if err != nil {
		agentapi.WriteError(w, http.StatusForbidden, agentapi.CodeJoinRefused, "not a join token", 0)
		return
	}
	ctx := r.Context()
	now := s.now().UnixMilli()
	var out agentapi.JoinResponse
	var refused, taken bool
	err = s.store.Tx(ctx, func(q *db.Queries) error {
		jt, err := q.GetJoinTokenByHash(ctx, tok.SecretHash())
		if errors.Is(err, sql.ErrNoRows) || (err == nil && (jt.ID != tok.ID || jt.ExpiresAt <= now)) {
			refused = true
			return nil
		}
		if err != nil {
			return err
		}
		// A retry with the same pair gets the same server, even after the
		// join token's last use, until the join token expires or goes.
		existing, err := q.GetServerByTokenHash(ctx, tokenHash)
		if err == nil {
			if existing.JoinTokenID != jt.ID || existing.Name != req.Name {
				refused = true
				return nil
			}
			out = agentapi.JoinResponse{ServerID: existing.ID, Labels: labelsOf(existing.Labels)}
			return nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if n, err := q.UseJoinToken(ctx, db.UseJoinTokenParams{ID: jt.ID, Now: now}); err != nil || n == 0 {
			refused = err == nil
			return err
		}
		if _, err := q.GetServerByName(ctx, req.Name); err == nil {
			taken = true
			return errTaken
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		id := make([]byte, 16)
		rand.Read(id)
		server := db.InsertServerParams{
			ID: hex.EncodeToString(id), Name: req.Name, TokenHash: tokenHash, JoinTokenID: jt.ID,
			Labels: jt.Labels, Dedicated: jt.Dedicated, JoinedAt: now,
		}
		if err := q.InsertServer(ctx, server); err != nil {
			return err
		}
		out = agentapi.JoinResponse{ServerID: server.ID, Labels: labelsOf(jt.Labels)}
		return nil
	})
	switch {
	case taken:
		agentapi.WriteError(w, http.StatusConflict, agentapi.CodeNameTaken, fmt.Sprintf("a server named %s is on the controller already", req.Name), 0)
	case refused:
		agentapi.WriteError(w, http.StatusForbidden, agentapi.CodeJoinRefused, "the join token is unknown, expired or used up", 0)
	case err != nil:
		s.unavailable(w, "join", err)
	default:
		// Its lease runs from its join at the earliest, like everyone's
		// from the controller's start.
		st := s.state(out.ServerID)
		s.mu.Lock()
		st.joined = s.now()
		s.mu.Unlock()
		s.logger.Info("a server joined", "server", req.Name, "serverID", out.ServerID)
		writeJSON(w, out)
	}
}

// serverFacts is what the servers table keeps of a report's host, apart
// from capacity and checks.
type serverFacts struct {
	OS          string                     `json:"os"`
	Kernel      string                     `json:"kernel"`
	CPUs        int                        `json:"cpus"`
	MemoryMiB   int                        `json:"memoryMiB"`
	Network     agentapi.HostNetwork       `json:"network"`
	Firecracker agentapi.FirecrackerStatus `json:"firecracker"`
	Usage       agentapi.Usage             `json:"usage"`
}

// validVersion checks an agent's version, which goes into logs and the UI.
func validVersion(v string) bool {
	if len(v) > 64 {
		return false
	}
	for i := 0; i < len(v); i++ {
		if v[i] <= ' ' || v[i] > '~' {
			return false
		}
	}
	return true
}

// errTaken rolls back a join whose name is taken, giving its use back.
var errTaken = errors.New("the name is taken")

func labelsOf(raw string) map[string]string {
	out := map[string]string{}
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}

// authenticate finds the request's server by its token and checks its run.
// connect is true for connect, which may start a newer run.
func (s *agentServer) authenticate(w http.ResponseWriter, r *http.Request, connect bool) (db.Server, agentapi.Run, bool) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		agentapi.WriteError(w, http.StatusUnauthorized, agentapi.CodeIdentityRevoked, "no server token", 0)
		return db.Server{}, agentapi.Run{}, false
	}
	hash, _ := hex.DecodeString(agentapi.HashServerToken(token))
	server, err := s.store.Read.GetServerByTokenHash(r.Context(), hash)
	if !s.found(w, err) {
		return db.Server{}, agentapi.Run{}, false
	}
	run, err := agentapi.ParseRun(r.Header.Get(agentapi.HeaderRun))
	if err != nil {
		agentapi.WriteError(w, http.StatusBadRequest, agentapi.CodeBadRequest, err.Error(), 0)
		return db.Server{}, agentapi.Run{}, false
	}
	if run.Number == server.RunNumber && run.ID != server.RunID {
		st := s.state(server.ID)
		s.mu.Lock()
		st.clashAt = s.now()
		s.mu.Unlock()
	}
	if !checkRun(w, server, run, connect) {
		return db.Server{}, agentapi.Run{}, false
	}
	return server, run, true
}

// found answers a failed server lookup.
func (s *agentServer) found(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, sql.ErrNoRows):
		agentapi.WriteError(w, http.StatusUnauthorized, agentapi.CodeIdentityRevoked, "this server isn't on the controller: join it again", 0)
		return false
	case err != nil:
		s.unavailable(w, "authenticate", err)
		return false
	}
	return true
}

// supported refuses an agent version this controller doesn't support, asking
// it to retry in a minute, as agents do after a refused connect anyway. Only
// a refused connect is logged: reports come every 10 seconds.
func (s *agentServer) supported(w http.ResponseWriter, server db.Server, version string, log bool) bool {
	err := agentapi.SupportedAgent(s.version, version)
	if err == nil {
		return true
	}
	if log {
		s.logger.Warn("refused an agent's version", "server", server.Name, "error", err)
	}
	agentapi.WriteError(w, http.StatusUpgradeRequired, agentapi.CodeVersionUnsupported, err.Error(), time.Minute)
	return false
}

// checkRun compares a request's run with the server's.
func checkRun(w http.ResponseWriter, server db.Server, run agentapi.Run, connect bool) bool {
	current := agentapi.Run{Number: server.RunNumber, ID: server.RunID}
	switch c := run.Compare(current); {
	case server.RunNumber == 0 && !connect, c > 0 && !connect:
		// A run the database doesn't know yet: restored from a backup.
		agentapi.WriteError(w, http.StatusConflict, agentapi.CodeReconnectRequired, "", 0)
		return false
	case c < 0:
		agentapi.WriteError(w, http.StatusConflict, agentapi.CodeRunSuperseded, fmt.Sprintf("run %s connected since", current), 0)
		return false
	}
	return true
}

// state returns a server's in-memory state.
func (s *agentServer) state(serverID string) *serverState {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.servers[serverID]
	if !ok {
		st = &serverState{}
		s.servers[serverID] = st
	}
	return st
}

// lockCurrent takes the server's apply lock and checks the request's run
// again against the database, which a connect may have changed since the
// request was authenticated. On success the caller holds st.apply, and st
// is for this run.
func (s *agentServer) lockCurrent(w http.ResponseWriter, r *http.Request, serverID string, run agentapi.Run) (db.Server, *serverState, bool) {
	st := s.state(serverID)
	if s.beforeLock != nil {
		s.beforeLock(serverID)
	}
	st.apply.Lock()
	server, err := s.store.Read.GetServer(r.Context(), serverID)
	if !s.found(w, err) || !checkRun(w, server, run, false) {
		st.apply.Unlock()
		return db.Server{}, nil, false
	}
	s.mu.Lock()
	if st.run != run {
		// The first request from this run since the controller started:
		// the database says it's current, and connect can't change that
		// while apply is held.
		st.reset(run, time.Time{})
	}
	s.mu.Unlock()
	return server, st, true
}

// reset starts the state of a new run, keeping the waiting poll so that a
// newer one can still end it. The caller holds agentServer.mu.
func (st *serverState) reset(run agentapi.Run, renewed time.Time) {
	st.run = run
	st.accepted, st.applied = 0, 0
	st.renewed, st.touched, st.wrote = renewed, time.Time{}, time.Time{}
	st.lastFacts = ""
	st.latest = nil
	st.agentVersion = ""
	st.gen++
}

func (s *agentServer) connect(w http.ResponseWriter, r *http.Request) {
	server, run, ok := s.authenticate(w, r, true)
	if !ok {
		return
	}
	var req agentapi.ConnectRequest
	if !decode(w, r, agentapi.MaxJoinBytes, &req) {
		return
	}
	if !validVersion(req.AgentVersion) {
		agentapi.WriteError(w, http.StatusBadRequest, agentapi.CodeBadRequest, "agentVersion must be at most 64 printable ASCII characters", 0)
		return
	}
	if !s.supported(w, server, req.AgentVersion, true) {
		return
	}
	ctx := r.Context()
	st := s.state(server.ID)
	if s.beforeLock != nil {
		s.beforeLock(server.ID)
	}
	st.apply.Lock()
	defer st.apply.Unlock()
	// Read again under the lock: a concurrent connect from the same run
	// may have committed it, which makes this one a retry.
	server, err := s.store.Read.GetServer(ctx, server.ID)
	if !s.found(w, err) || !checkRun(w, server, run, true) {
		return
	}
	if run.Compare(agentapi.Run{Number: server.RunNumber, ID: server.RunID}) > 0 {
		// A new run: the agent killed every microVM when it started, so the
		// runners placed there are gone. Then it lists its assignments.
		var stopped []db.Runner
		var ended []db.Runner
		if err := s.store.Tx(ctx, func(q *db.Queries) error {
			stopped = stopped[:0]
			ended = ended[:0]
			rev, err := q.NextRevision(ctx)
			if err != nil {
				return err
			}
			now := s.now().UnixMilli()
			n, err := q.ConnectServer(ctx, db.ConnectServerParams{RunNumber: run.Number, RunID: run.ID, Now: now, ID: server.ID})
			if err != nil {
				return err
			}
			if n == 0 {
				return errors.New("the server's run changed under the apply lock")
			}
			runners, err := q.ListServerRunners(ctx, &server.ID)
			if err != nil {
				return err
			}
			for _, rn := range runners {
				// A registering runner never reached the agent: its
				// registration is cleaned up rather than handed to the
				// new run.
				if rn.Phase == "registering" {
					_, err = q.StopRegisteringRunner(ctx, db.StopRegisteringRunnerParams{EndReason: endAgentRestarted, Now: now, Revision: rev, Name: rn.Name})
				} else {
					_, err = q.StopRunner(ctx, db.StopRunnerParams{EndReason: endAgentRestarted, Now: now, Revision: rev, Name: rn.Name})
				}
				if err != nil {
					return err
				}
				// Their microVMs are gone, so their room is free, and those
				// with no registration left end here.
				if _, err := q.MarkVMGone(ctx, db.MarkVMGoneParams{Now: now, Name: rn.Name}); err != nil {
					return err
				}
				n, err := q.TerminateRunner(ctx, db.TerminateRunnerParams{Now: now, Revision: rev, Name: rn.Name})
				if err != nil {
					return err
				}
				if n != 0 {
					ended = append(ended, rn)
				}
				stopped = append(stopped, rn)
			}
			return nil
		}); err != nil {
			s.unavailable(w, "connect", err)
			return
		}
		// Their JIT configs go at once, not when an answer next shows them
		// past starting: the agent may never ask again. Their ends count
		// against nobody, and a breaker's trial among them is freed.
		for _, rn := range stopped {
			s.jit.drop(rn.Name)
			if s.fleet.breakers != nil {
				s.fleet.breakers.forget(rn.Name)
			}
		}
		for _, rn := range ended {
			reason := rn.EndReason
			if reason == "" {
				reason = endAgentRestarted
			}
			s.fleet.metricEvents.runnerEnded(rn.ScaleSet, reason)
		}
		s.mu.Lock()
		st.reset(run, s.now())
		s.mu.Unlock()
		// The old run's waiting poll wakes, checks its run and is refused.
		s.notify.changed(server.ID)
		s.logger.Info("a server connected", "server", server.Name, "run", run.String(), "agentVersion", req.AgentVersion)
	}
	s.mu.Lock()
	st.agentVersion = req.AgentVersion
	s.mu.Unlock()
	writeJSON(w, agentapi.ConnectResponse{
		Server: server.Name, ReportInterval: agentapi.Duration(reportInterval), LeaseDuration: agentapi.Duration(leaseDuration),
	})
}

func (s *agentServer) assignments(w http.ResponseWriter, r *http.Request) {
	server, run, ok := s.authenticate(w, r, false)
	if !ok {
		return
	}
	since, err := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	wait, err2 := time.ParseDuration(r.URL.Query().Get("wait"))
	if err != nil || err2 != nil || since < 0 || wait < 0 {
		agentapi.WriteError(w, http.StatusBadRequest, agentapi.CodeBadRequest, "since and wait are required", 0)
		return
	}
	wait = min(wait, agentapi.MaxWait)
	ctx := r.Context()
	deadline := time.NewTimer(wait)
	defer deadline.Stop()

	// One long poll per server: a new one ends the last at once.
	mine := make(chan struct{})
	var st *serverState
	defer func() {
		if st == nil {
			return
		}
		s.mu.Lock()
		if st.poll == mine {
			st.poll = nil
		}
		s.mu.Unlock()
	}()
	final := false
	for {
		// The answer is built under the apply lock, after checking the run
		// again: a poll that waited while its run was replaced, or its
		// server deleted, gets the error rather than assignments, whatever
		// woke it.
		cur, locked, ok := s.lockCurrent(w, r, server.ID, run)
		if !ok {
			return
		}
		server, st = cur, locked
		// The wake channels are taken before the poll shows as registered
		// and before the answer is read, so no change after either is
		// missed.
		changed, everyone := s.notify.server(server.ID)
		s.mu.Lock()
		// A newer poll closes mine under s.mu. A replaced poll answers and
		// never takes the slot back, so the slot never holds a closed
		// channel.
		replaced := false
		select {
		case <-mine:
			replaced = true
		default:
			if st.poll != mine {
				if st.poll != nil {
					close(st.poll)
				}
				st.poll = mine
			}
		}
		s.mu.Unlock()
		answer, err := s.answer(ctx, server, since)
		st.apply.Unlock()
		if err != nil {
			s.unavailable(w, "assignments", err)
			return
		}
		if final || replaced || s.closing.Load() || answer.Full || len(answer.Runners) > 0 {
			writeJSON(w, answer)
			return
		}
		select {
		case <-changed:
		case <-everyone:
			// Images, the Firecracker release, or shutdown: answer with
			// what's current now, even if no runner changed.
			final = true
		case <-deadline.C:
			final = true
		case <-mine:
			final = true
		case <-ctx.Done():
			return
		}
	}
}

// answer reads a server's assignments: the counter first, then the rows,
// so everything at or below the revision it returns is in the answer.
func (s *agentServer) answer(ctx context.Context, server db.Server, since int64) (agentapi.Assignments, error) {
	rev, err := s.store.Read.CurrentRevision(ctx)
	if err != nil {
		return agentapi.Assignments{}, err
	}
	var rows []db.Runner
	if since == 0 {
		rows, err = s.store.Read.AllAssignments(ctx, &server.ID)
	} else {
		rows, err = s.store.Read.AssignmentsSince(ctx, db.AssignmentsSinceParams{ServerID: &server.ID, Since: since})
	}
	if err != nil {
		return agentapi.Assignments{}, err
	}
	images, err := s.images(ctx, server)
	if err != nil {
		return agentapi.Assignments{}, err
	}
	now := s.now()
	out := agentapi.Assignments{
		Revision: rev, Full: since == 0, Runners: make([]agentapi.Assignment, 0, len(rows)),
		Firecracker: agentapi.FirecrackerSpec{Version: s.firecracker()}, Images: images,
	}
	for _, rn := range rows {
		a := agentapi.Assignment{
			Name: rn.Name, Revision: rn.Revision, ScaleSet: rn.ScaleSet, Phase: rn.Phase, Desired: rn.Desired,
			Image: rn.Image, VCPUs: int(rn.VCPUs), MemoryMiB: int(rn.MemoryMiB), DiskGiB: int(rn.DiskGiB), BootArgs: rn.BootArgs,
		}
		if rn.StopAt != nil {
			left := max(time.UnixMilli(*rn.StopAt).Sub(now)/time.Second, 0)
			stopIn := int64(left)
			a.StopIn = &stopIn
		}
		if rn.Phase == agentapi.PhaseStarting {
			a.JITConfig, a.CACerts = s.jit.get(rn.Name)
		} else {
			s.jit.drop(rn.Name)
		}
		out.Runners = append(out.Runners, a)
	}
	return out, nil
}

func (s *agentServer) status(w http.ResponseWriter, r *http.Request) {
	server, run, ok := s.authenticate(w, r, false)
	if !ok || s.limited(w, s.reportLimit, server.ID) {
		return
	}
	var report agentapi.Status
	if !decode(w, r, agentapi.MaxStatusBytes, &report) {
		return
	}
	if !validVersion(report.AgentVersion) {
		agentapi.WriteError(w, http.StatusBadRequest, agentapi.CodeBadRequest, "agentVersion must be at most 64 printable ASCII characters", 0)
		return
	}
	// A run that connected before the controller was upgraded doesn't
	// connect again, but every report says its version.
	if !s.supported(w, server, report.AgentVersion, false) {
		return
	}
	if len(report.Host) > agentapi.MaxHostBytes || len(report.Images) > agentapi.MaxImagesBytes {
		agentapi.WriteError(w, http.StatusRequestEntityTooLarge, agentapi.CodeTooLarge, "host or images too large", 0)
		return
	}
	var hostp *agentapi.Host
	var images []agentapi.ImageStatus
	if json.Unmarshal(report.Host, &hostp) != nil || hostp == nil || json.Unmarshal(report.Images, &images) != nil {
		agentapi.WriteError(w, http.StatusBadRequest, agentapi.CodeBadRequest, "host or images isn't JSON of the right shape", 0)
		return
	}
	host := *hostp
	if images == nil {
		images = []agentapi.ImageStatus{}
	}

	// A newer report from the run the controller knows renews the lease at
	// once, without waiting behind another report's writes.
	now := s.now()
	st := s.state(server.ID)
	s.mu.Lock()
	if st.run == run && report.Seq > st.accepted {
		st.accepted, st.renewed = report.Seq, now
	}
	s.mu.Unlock()

	// Applying it is ordered: only a report newer than the last applied
	// from this run changes anything.
	server, st, ok = s.lockCurrent(w, r, server.ID, run)
	if !ok {
		return
	}
	defer st.apply.Unlock()
	s.mu.Lock()
	if report.Seq <= st.applied {
		s.mu.Unlock()
		writeJSON(w, agentapi.StatusResponse{Done: []string{}})
		return
	}
	st.applied = report.Seq
	if report.Seq > st.accepted {
		st.accepted, st.renewed = report.Seq, now
	}
	// Usage changes with every report, so it's written with the last-seen
	// time rather than counting as a change.
	usage := host.Usage
	host.Usage = agentapi.Usage{}
	stable, _ := json.Marshal(struct {
		Host   agentapi.Host
		Images []agentapi.ImageStatus
	}{host, images})
	host.Usage = usage
	facts := string(stable)
	touch := now.Sub(st.touched) >= touchEvery
	changed := facts != st.lastFacts && now.Sub(st.wrote) >= factsEvery
	s.mu.Unlock()

	ctx := r.Context()
	if touch || changed {
		if err := s.store.Tx(ctx, func(q *db.Queries) error {
			if touch {
				if err := q.TouchServer(ctx, db.TouchServerParams{LastSeenAt: now.UnixMilli(), ID: server.ID}); err != nil {
					return err
				}
			}
			factsJSON, _ := json.Marshal(serverFacts{
				OS: host.OS, Kernel: host.Kernel, CPUs: host.CPUs, MemoryMiB: host.MemoryMiB,
				Network: host.Network, Firecracker: host.Firecracker, Usage: host.Usage,
			})
			capacity, _ := json.Marshal(host.Allocatable)
			checks, _ := json.Marshal(host.Checks)
			imagesJSON, _ := json.Marshal(images)
			return q.UpdateServerReport(ctx, db.UpdateServerReportParams{
				Facts: string(factsJSON), Capacity: string(capacity), Checks: string(checks), Images: string(imagesJSON), ID: server.ID,
			})
		}); err != nil {
			s.unavailable(w, "status", err)
			return
		}
		// Recorded only once written, so a failed write is tried again with
		// the next report.
		s.mu.Lock()
		if touch {
			st.touched = now
		}
		st.wrote, st.lastFacts = now, facts
		s.mu.Unlock()
	}
	result, err := s.fleet.report(ctx, server, report)
	if err != nil {
		s.unavailable(w, "status", err)
		return
	}
	// Published once applied: the report's figures and its hold together.
	var clockSkew *float64
	if !report.AgentTime.IsZero() {
		delta := report.AgentTime.Sub(now).Seconds()
		clockSkew = &delta
	}
	s.mu.Lock()
	st.gen++
	if report.AgentVersion != "" {
		st.agentVersion = report.AgentVersion
	}
	st.latest = &latestReport{host: host, images: images, at: now, held: result.refused, strays: result.strays, gen: st.gen, clockSkew: clockSkew}
	s.mu.Unlock()
	if s.fleet.wake != nil {
		for _, name := range result.woken {
			s.fleet.wake(name)
		}
	}
	if s.reported != nil {
		s.reported()
	}
	resp := result.resp
	writeJSON(w, resp)
}

func (s *agentServer) webTelemetry(id string) webServerTelemetry {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.servers[id]
	if !ok {
		return webServerTelemetry{}
	}
	out := webServerTelemetry{agentVersion: st.agentVersion, identityClash: !st.clashAt.IsZero() && s.now().Sub(st.clashAt) < leaseDuration}
	if st.latest != nil {
		out.clockSkew = st.latest.clockSkew
	}
	return out
}

// leaseRenewed is when a server's lease was last renewed, if it has one.
func (s *agentServer) leaseRenewed(serverID string) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.servers[serverID]
	if !ok || st.renewed.IsZero() {
		return time.Time{}, false
	}
	return st.renewed, true
}

// lost reports whether a server has been without a lease for after: its
// lease ran out (it renews with every report from its current run, and
// runs from this controller's start or the server's join at the latest)
// at least after ago.
func (s *agentServer) lost(serverID string, after time.Duration) bool {
	s.mu.Lock()
	since := s.started
	if st, ok := s.servers[serverID]; ok {
		for _, t := range []time.Time{st.joined, st.renewed} {
			if t.After(since) {
				since = t
			}
		}
	}
	s.mu.Unlock()
	return s.now().Sub(since) >= leaseDuration+after
}

// Server health, from its lease.
const (
	healthReady    = "ready"
	healthNotReady = "not ready"
	healthLost     = "lost"
)

// health says whether a server's lease is current (ready), ran out
// (not ready), or ran out at least lostAfter ago (lost).
func (s *agentServer) health(serverID string, lostAfter time.Duration) string {
	s.mu.Lock()
	var renewed time.Time
	if st, ok := s.servers[serverID]; ok {
		renewed = st.renewed
	}
	s.mu.Unlock()
	switch {
	case s.lost(serverID, lostAfter):
		return healthLost
	case !renewed.IsZero() && s.now().Sub(renewed) < leaseDuration:
		return healthReady
	}
	return healthNotReady
}

// latest returns the last report applied from a server's current run.
func (s *agentServer) latest(serverID string) (latestReport, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.servers[serverID]
	if !ok || st.latest == nil {
		return latestReport{}, false
	}
	return *st.latest, true
}

// generation is a server's current generation: see serverState.gen.
func (s *agentServer) generation(serverID string) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, ok := s.servers[serverID]; ok {
		return st.gen
	}
	return 0
}

// lockServers takes the apply locks of servers, in order, so a placement
// can be checked and written while no report is applied and no run
// connects on them.
func (s *agentServer) lockServers(ids []string) (unlock func()) {
	ids = slices.Sorted(slices.Values(ids))
	ids = slices.Compact(ids)
	states := make([]*serverState, len(ids))
	for i, id := range ids {
		states[i] = s.state(id)
		states[i].apply.Lock()
	}
	return func() {
		for i := len(states) - 1; i >= 0; i-- {
			states[i].apply.Unlock()
		}
	}
}

// shutdown ends every waiting poll at once, so a restart doesn't wait for
// them.
func (s *agentServer) shutdown() {
	s.closing.Store(true)
	s.notify.changedAll()
}
