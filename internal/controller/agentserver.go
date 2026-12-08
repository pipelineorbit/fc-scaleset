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
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
	"github.com/pipelineorbit/fc-scaleset/internal/store"
	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
)

// Settings agents get when they connect.
const (
	reportInterval = 10 * time.Second
	leaseDuration  = 40 * time.Second
	// touchEvery bounds how often a server's last-seen time is written:
	// leases live in memory.
	touchEvery = 30 * time.Second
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

	// firecracker and images are what every assignments answer carries.
	firecracker func() string
	images      func(server db.Server) []agentapi.ImageSpec

	// reports handles an accepted report: the fleet's work.
	reports func(ctx context.Context, server db.Server, st agentapi.Status) (agentapi.StatusResponse, error)

	mu     sync.Mutex
	leases map[string]*lease
}

// lease is what the controller keeps in memory about a server's run.
type lease struct {
	run       agentapi.Run
	seq       int64
	renewed   time.Time
	touched   time.Time
	lastFacts string
	// poll is closed to end the server's waiting long poll when a new one
	// arrives.
	poll chan struct{}
}

func newAgentServer(st *store.Store, logger *slog.Logger) *agentServer {
	id := make([]byte, 8)
	rand.Read(id)
	return &agentServer{
		store: st, notify: newNotifier(), jit: newJITCache(), logger: logger,
		instance: hex.EncodeToString(id), now: time.Now,
		firecracker: func() string { return "" },
		images:      func(db.Server) []agentapi.ImageSpec { return nil },
		leases:      map[string]*lease{},
	}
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
	mux.HandleFunc("POST "+agentapi.PathJoin, s.join)
	mux.HandleFunc("POST "+agentapi.PathConnect, s.connect)
	mux.HandleFunc("GET "+agentapi.PathAssignments, s.assignments)
	mux.HandleFunc("PUT "+agentapi.PathStatus, s.status)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(agentapi.HeaderController, s.instance)
		w.Header().Set("Cache-Control", "no-store")
		mux.ServeHTTP(w, r)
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

func (s *agentServer) join(w http.ResponseWriter, r *http.Request) {
	var req agentapi.JoinRequest
	if !decode(w, r, agentapi.MaxJoinBytes, &req) {
		return
	}
	tokenHash, err := hex.DecodeString(req.TokenHash)
	if err := agentapi.ValidateServerName(req.Name); err != nil || len(tokenHash) != 32 {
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
	if errors.Is(err, sql.ErrNoRows) {
		agentapi.WriteError(w, http.StatusUnauthorized, agentapi.CodeIdentityRevoked, "this server isn't on the controller: join it again", 0)
		return db.Server{}, agentapi.Run{}, false
	}
	if err != nil {
		s.unavailable(w, "authenticate", err)
		return db.Server{}, agentapi.Run{}, false
	}
	run, err := agentapi.ParseRun(r.Header.Get(agentapi.HeaderRun))
	if err != nil {
		agentapi.WriteError(w, http.StatusBadRequest, agentapi.CodeBadRequest, err.Error(), 0)
		return db.Server{}, agentapi.Run{}, false
	}
	current := agentapi.Run{Number: server.RunNumber, ID: server.RunID}
	switch c := run.Compare(current); {
	case server.RunNumber == 0 && !connect, c > 0 && !connect:
		// A run the database doesn't know yet: restored from a backup.
		agentapi.WriteError(w, http.StatusConflict, agentapi.CodeReconnectRequired, "", 0)
		return db.Server{}, agentapi.Run{}, false
	case c < 0:
		agentapi.WriteError(w, http.StatusConflict, agentapi.CodeRunSuperseded, fmt.Sprintf("run %s connected since", current), 0)
		return db.Server{}, agentapi.Run{}, false
	}
	return server, run, true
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
	ctx := r.Context()
	current := agentapi.Run{Number: server.RunNumber, ID: server.RunID}
	if run.Compare(current) > 0 {
		// A new run: the agent killed every microVM when it started, so the
		// runners placed there are gone. Then it lists its assignments.
		var superseded bool
		err := s.store.Tx(ctx, func(q *db.Queries) error {
			rev, err := q.NextRevision(ctx)
			if err != nil {
				return err
			}
			n, err := q.ConnectServer(ctx, db.ConnectServerParams{RunNumber: run.Number, RunID: run.ID, Now: s.now().UnixMilli(), ID: server.ID})
			if err != nil || n == 0 {
				superseded = err == nil
				return err
			}
			runners, err := q.ListServerRunners(ctx, &server.ID)
			if err != nil {
				return err
			}
			for _, rn := range runners {
				if _, err := q.StopRunner(ctx, db.StopRunnerParams{EndReason: "agent-restarted", Now: s.now().UnixMilli(), Revision: rev, Name: rn.Name}); err != nil {
					return err
				}
			}
			return nil
		})
		switch {
		case superseded:
			agentapi.WriteError(w, http.StatusConflict, agentapi.CodeRunSuperseded, "another run connected first", 0)
			return
		case err != nil:
			s.unavailable(w, "connect", err)
			return
		}
		s.mu.Lock()
		s.leases[server.ID] = &lease{run: run, renewed: s.now()}
		s.mu.Unlock()
		s.notify.changed(server.ID)
		s.logger.Info("a server connected", "server", server.Name, "run", run.String(), "agentVersion", req.AgentVersion)
	}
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

	// One long poll per server: a new one ends the last at once.
	mine := make(chan struct{})
	s.mu.Lock()
	l := s.leases[server.ID]
	if l == nil || l.run != run {
		l = &lease{run: run, renewed: s.now()}
		s.leases[server.ID] = l
	}
	if l.poll != nil {
		close(l.poll)
	}
	l.poll = mine
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if l.poll == mine {
			l.poll = nil
		}
		s.mu.Unlock()
	}()

	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		changed, everyone := s.notify.server(server.ID)
		answer, err := s.answer(ctx, server, since)
		if err != nil {
			s.unavailable(w, "assignments", err)
			return
		}
		if answer.Full || len(answer.Runners) > 0 {
			writeJSON(w, answer)
			return
		}
		select {
		case <-changed:
		case <-everyone:
			writeJSON(w, answer)
			return
		case <-deadline.C:
			writeJSON(w, answer)
			return
		case <-mine:
			writeJSON(w, answer)
			return
		case <-ctx.Done():
			return
		}
		// The server may have been deleted, or its run replaced, while the
		// poll waited.
		if server, _, ok = s.authenticate(w, r, false); !ok {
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
	now := s.now()
	out := agentapi.Assignments{
		Revision: rev, Full: since == 0, Runners: make([]agentapi.Assignment, 0, len(rows)),
		Firecracker: agentapi.FirecrackerSpec{Version: s.firecracker()}, Images: s.images(server),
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
		}
		out.Runners = append(out.Runners, a)
	}
	return out, nil
}

func (s *agentServer) status(w http.ResponseWriter, r *http.Request) {
	server, run, ok := s.authenticate(w, r, false)
	if !ok {
		return
	}
	var st agentapi.Status
	if !decode(w, r, agentapi.MaxStatusBytes, &st) {
		return
	}
	if len(st.Host) > agentapi.MaxHostBytes || len(st.Images) > agentapi.MaxImagesBytes {
		agentapi.WriteError(w, http.StatusRequestEntityTooLarge, agentapi.CodeTooLarge, "host or images too large", 0)
		return
	}
	var host agentapi.Host
	var images []agentapi.ImageStatus
	if json.Unmarshal(st.Host, &host) != nil || json.Unmarshal(st.Images, &images) != nil {
		agentapi.WriteError(w, http.StatusBadRequest, agentapi.CodeBadRequest, "host or images isn't JSON of the right shape", 0)
		return
	}
	// Ordered: only a report newer than the last accepted from this run
	// counts, and it renews the lease before anything is written.
	now := s.now()
	s.mu.Lock()
	l := s.leases[server.ID]
	if l == nil || l.run != run {
		l = &lease{run: run}
		s.leases[server.ID] = l
	}
	if st.Seq <= l.seq {
		s.mu.Unlock()
		writeJSON(w, agentapi.StatusResponse{Done: []string{}})
		return
	}
	l.seq, l.renewed = st.Seq, now
	facts := string(st.Host) + "\x00" + string(st.Images)
	touch := now.Sub(l.touched) >= touchEvery
	changed := facts != l.lastFacts
	s.mu.Unlock()

	ctx := r.Context()
	if touch || changed {
		if err := s.store.Tx(ctx, func(q *db.Queries) error {
			if err := q.TouchServer(ctx, db.TouchServerParams{LastSeenAt: now.UnixMilli(), ID: server.ID}); err != nil {
				return err
			}
			if !changed {
				return nil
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
		l.touched, l.lastFacts = now, facts
		s.mu.Unlock()
	}
	resp, err := s.handleReport(ctx, server, st)
	if err != nil {
		s.unavailable(w, "status", err)
		return
	}
	writeJSON(w, resp)
}

// handleReport turns a report's microVMs into runner changes. Without a
// fleet, it only says which ended microVMs the controller is done with,
// and asks for a resync when one it doesn't expect is running.
func (s *agentServer) handleReport(ctx context.Context, server db.Server, st agentapi.Status) (agentapi.StatusResponse, error) {
	if s.reports != nil {
		return s.reports(ctx, server, st)
	}
	resp := agentapi.StatusResponse{Done: []string{}}
	for _, m := range st.MicroVMs {
		rn, err := s.store.Read.GetRunner(ctx, m.Name)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return resp, err
		}
		expected := err == nil && rn.ServerID != nil && *rn.ServerID == server.ID && rn.Phase != agentapi.PhaseTerminated
		switch {
		case agentapi.Over(m.State) && !expected:
			resp.Done = append(resp.Done, m.Name)
		case !agentapi.Over(m.State) && !expected:
			resp.Resync = true
		}
	}
	return resp, nil
}

// leaseRenewed is when a server's lease was last renewed, if it has one.
func (s *agentServer) leaseRenewed(serverID string) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.leases[serverID]
	if !ok {
		return time.Time{}, false
	}
	return l.renewed, true
}

// shutdown ends every waiting poll at once, so a restart doesn't wait for
// them.
func (s *agentServer) shutdown() {
	s.notify.changedAll()
}
