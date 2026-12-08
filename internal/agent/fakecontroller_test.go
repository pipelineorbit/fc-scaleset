package agent

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
	"github.com/pipelineorbit/fc-scaleset/internal/pki"
)

// fakeController follows the protocol's rules for joining and connecting,
// in memory.
type fakeController struct {
	t   *testing.T
	srv *httptest.Server
	ca  *pki.CA

	mu         sync.Mutex
	instance   string
	joinTokens map[string]*fakeJoinToken
	servers    map[string]*fakeServer // by ID
	joins      int
	connects   int
	// loseAnswers is how many more join or connect answers to lose after
	// the change is made, as if the network dropped them.
	loseAnswers int
	// emptyAnswers is how many more joins get an empty 200, as from a
	// proxy, before the controller sees them.
	emptyAnswers int

	// The runners assigned to servers, the revision counter, and a channel
	// closed at every change, for long polls.
	runners  map[string]*fakeRunner
	revision int64
	changed  chan struct{}
	// reports are every status report accepted, by server ID.
	reports map[string][]agentapi.Status
	// failNext answers the next requests to a path with this error.
	failNext map[string][]fakeError
	seen     map[string][]time.Time
	// proxyAnswers is how many more requests to a path get a proxy's 200,
	// null without a controller instance, before the controller sees them.
	proxyAnswers map[string]int
	// firecracker and images go in every assignments answer.
	firecracker agentapi.FirecrackerSpec
	images      []agentapi.ImageSpec
}

type fakeRunner struct {
	serverID string
	a        agentapi.Assignment
}

type fakeError struct {
	status     int
	code       string
	retryAfter time.Duration
}

type fakeJoinToken struct {
	secretHash []byte
	uses       int
	labels     map[string]string
}

type fakeServer struct {
	id, name    string
	joinTokenID string
	tokenHash   string
	run         *agentapi.Run
	revoked     bool
}

func newFakeController(t *testing.T) *fakeController {
	t.Helper()
	now := time.Now()
	ca, err := pki.NewCA("fake controller", now, time.Hour)
	require.NoError(t, err)
	cert, err := ca.Issue([]string{"127.0.0.1"}, now, time.Hour)
	require.NoError(t, err)
	f := &fakeController{
		t: t, ca: ca, instance: "c1",
		joinTokens: map[string]*fakeJoinToken{}, servers: map[string]*fakeServer{},
		runners: map[string]*fakeRunner{}, changed: make(chan struct{}),
		reports: map[string][]agentapi.Status{}, failNext: map[string][]fakeError{}, seen: map[string][]time.Time{}, proxyAnswers: map[string]int{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+agentapi.PathJoin, f.join)
	mux.HandleFunc("POST "+agentapi.PathConnect, f.connect)
	mux.HandleFunc("GET "+agentapi.PathAssignments, f.assignments)
	mux.HandleFunc("PUT "+agentapi.PathStatus, f.status)
	f.srv = httptest.NewUnstartedServer(mux)
	// Tests that refuse the certificate would log the handshake error.
	f.srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	f.srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}
	f.srv.StartTLS()
	t.Cleanup(f.srv.Close)
	return f
}

// newJoinToken makes a join token good for uses joins.
func (f *fakeController) newJoinToken(uses int, labels map[string]string) agentapi.JoinToken {
	return f.newJoinTokenWithCA(f.ca.Cert.Raw, uses, labels)
}

// newJoinTokenWithCA makes a join token that carries caDER, or no CA, as
// a controller with its own certificate makes.
func (f *fakeController) newJoinTokenWithCA(caDER []byte, uses int, labels map[string]string) agentapi.JoinToken {
	tok := agentapi.NewJoinToken(caDER)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.joinTokens[tok.ID] = &fakeJoinToken{secretHash: tok.SecretHash(), uses: uses, labels: labels}
	return tok
}

func (f *fakeController) server(name string) *fakeServer {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.servers {
		if s.name == name {
			cp := *s
			return &cp
		}
	}
	return nil
}

func (f *fakeController) answer(w http.ResponseWriter, v any) {
	if f.loseAnswers > 0 {
		f.loseAnswers--
		agentapi.WriteError(w, http.StatusServiceUnavailable, agentapi.CodeUnavailable, "lost", 0)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set(agentapi.HeaderController, f.instance)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeController) join(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.joins++
	if f.emptyAnswers > 0 {
		f.emptyAnswers--
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{}"))
		return
	}
	var req agentapi.JoinRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, agentapi.MaxJoinBytes)).Decode(&req); err != nil {
		agentapi.WriteError(w, http.StatusBadRequest, agentapi.CodeBadRequest, err.Error(), 0)
		return
	}
	tok, err := agentapi.ParseJoinToken(req.Token)
	jt := f.joinTokens[tok.ID]
	if err != nil || jt == nil || !bytes.Equal(jt.secretHash, tok.SecretHash()) {
		agentapi.WriteError(w, http.StatusForbidden, agentapi.CodeJoinRefused, "unknown join token", 0)
		return
	}
	// A retry with the same join token and token hash gets the same server.
	for _, s := range f.servers {
		if s.joinTokenID == tok.ID && s.tokenHash == req.TokenHash {
			f.answer(w, agentapi.JoinResponse{ServerID: s.id, Labels: jt.labels})
			return
		}
	}
	if jt.uses == 0 {
		agentapi.WriteError(w, http.StatusForbidden, agentapi.CodeJoinRefused, "used up", 0)
		return
	}
	for _, s := range f.servers {
		if s.name == req.Name {
			agentapi.WriteError(w, http.StatusConflict, agentapi.CodeNameTaken, "", 0)
			return
		}
	}
	jt.uses--
	s := &fakeServer{id: "srv-" + req.Name, name: req.Name, joinTokenID: tok.ID, tokenHash: req.TokenHash}
	f.servers[s.id] = s
	f.answer(w, agentapi.JoinResponse{ServerID: s.id, Labels: jt.labels})
}

func (f *fakeController) connect(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.connects++
	if f.emptyAnswers > 0 {
		f.emptyAnswers--
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("null"))
		return
	}
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	var s *fakeServer
	for _, srv := range f.servers {
		if srv.tokenHash == agentapi.HashServerToken(token) && !srv.revoked {
			s = srv
		}
	}
	if s == nil {
		agentapi.WriteError(w, http.StatusUnauthorized, agentapi.CodeIdentityRevoked, "", 0)
		return
	}
	run, err := agentapi.ParseRun(r.Header.Get(agentapi.HeaderRun))
	if err != nil {
		agentapi.WriteError(w, http.StatusBadRequest, agentapi.CodeBadRequest, err.Error(), 0)
		return
	}
	if s.run != nil && run.Compare(*s.run) < 0 {
		agentapi.WriteError(w, http.StatusConflict, agentapi.CodeRunSuperseded, "", 0)
		return
	}
	s.run = &run
	f.answer(w, agentapi.ConnectResponse{Server: s.name, ReportInterval: agentapi.Duration(10 * time.Second), LeaseDuration: agentapi.Duration(40 * time.Second)})
}

// changeLocked takes the next revision and wakes long polls.
func (f *fakeController) changeLocked() int64 {
	f.revision++
	close(f.changed)
	f.changed = make(chan struct{})
	return f.revision
}

// assign places a runner on a server, starting, with a JIT config.
func (f *fakeController) assign(serverID string, a agentapi.Assignment) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a.Phase == "" {
		a.Phase = agentapi.PhaseStarting
	}
	if a.Desired == "" {
		a.Desired = agentapi.DesiredRunning
	}
	a.Revision = f.changeLocked()
	f.runners[a.Name] = &fakeRunner{serverID: serverID, a: a}
}

// update changes a runner's assignment.
func (f *fakeController) update(name string, fn func(*agentapi.Assignment)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.runners[name]
	fn(&r.a)
	r.a.Revision = f.changeLocked()
}

// restart is a new controller instance, as after a restart.
func (f *fakeController) restart(instance string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.instance = instance
	f.changeLocked()
}

func (f *fakeController) fail(path string, status int, code string) {
	f.failAfter(path, status, code, 0)
}

func (f *fakeController) failAfter(path string, status int, code string, retryAfter time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failNext[path] = append(f.failNext[path], fakeError{status, code, retryAfter})
}

// requests is when each request to a path arrived.
func (f *fakeController) requests(path string) []time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.seen[path])
}

// lastReport is the last report accepted from a server.
func (f *fakeController) lastReport(serverID string) (agentapi.Status, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rs := f.reports[serverID]
	if len(rs) == 0 {
		return agentapi.Status{}, false
	}
	return rs[len(rs)-1], true
}

func (f *fakeController) allReports(serverID string) []agentapi.Status {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.reports[serverID])
}

// authLocked checks a request's server token and run, as every request
// after connect is checked, and answers the error itself.
func (f *fakeController) authLocked(w http.ResponseWriter, r *http.Request) *fakeServer {
	f.seen[r.URL.Path] = append(f.seen[r.URL.Path], time.Now())
	if f.proxyAnswers[r.URL.Path] > 0 {
		f.proxyAnswers[r.URL.Path]--
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("null"))
		return nil
	}
	if errs := f.failNext[r.URL.Path]; len(errs) > 0 {
		f.failNext[r.URL.Path] = errs[1:]
		agentapi.WriteError(w, errs[0].status, errs[0].code, "test", errs[0].retryAfter)
		return nil
	}
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	var s *fakeServer
	for _, srv := range f.servers {
		if srv.tokenHash == agentapi.HashServerToken(token) && !srv.revoked {
			s = srv
		}
	}
	if s == nil {
		agentapi.WriteError(w, http.StatusUnauthorized, agentapi.CodeIdentityRevoked, "", 0)
		return nil
	}
	run, err := agentapi.ParseRun(r.Header.Get(agentapi.HeaderRun))
	if err != nil || s.run == nil {
		agentapi.WriteError(w, http.StatusConflict, agentapi.CodeReconnectRequired, "", 0)
		return nil
	}
	switch run.Compare(*s.run) {
	case 1:
		agentapi.WriteError(w, http.StatusConflict, agentapi.CodeReconnectRequired, "", 0)
		return nil
	case -1:
		agentapi.WriteError(w, http.StatusConflict, agentapi.CodeRunSuperseded, "", 0)
		return nil
	}
	return s
}

func (f *fakeController) assignments(w http.ResponseWriter, r *http.Request) {
	since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	wait, _ := time.ParseDuration(r.URL.Query().Get("wait"))
	deadline := time.After(wait)
	for {
		f.mu.Lock()
		s := f.authLocked(w, r)
		if s == nil {
			f.mu.Unlock()
			return
		}
		out := agentapi.Assignments{Revision: f.revision, Full: since == 0, Runners: []agentapi.Assignment{}, Firecracker: f.firecracker, Images: f.images}
		for _, fr := range f.runners {
			if fr.serverID != s.id || (since == 0 && fr.a.Phase == agentapi.PhaseTerminated) || (since > 0 && fr.a.Revision <= since) {
				continue
			}
			a := fr.a
			if a.Phase != agentapi.PhaseStarting {
				a.JITConfig = ""
			}
			out.Runners = append(out.Runners, a)
		}
		changed := f.changed
		instance := f.instance
		f.mu.Unlock()
		if out.Full || len(out.Runners) > 0 {
			w.Header().Set(agentapi.HeaderController, instance)
			_ = json.NewEncoder(w).Encode(out)
			return
		}
		select {
		case <-changed:
		case <-deadline:
			w.Header().Set(agentapi.HeaderController, instance)
			_ = json.NewEncoder(w).Encode(out)
			return
		case <-r.Context().Done():
			return
		}
	}
}

func (f *fakeController) status(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.authLocked(w, r)
	if s == nil {
		return
	}
	var st agentapi.Status
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, agentapi.MaxStatusBytes)).Decode(&st); err != nil {
		agentapi.WriteError(w, http.StatusBadRequest, agentapi.CodeBadRequest, err.Error(), 0)
		return
	}
	f.reports[s.id] = append(f.reports[s.id], st)
	resp := agentapi.StatusResponse{Done: []string{}}
	for _, m := range st.MicroVMs {
		fr := f.runners[m.Name]
		known := fr != nil && fr.serverID == s.id && fr.a.Phase != agentapi.PhaseTerminated
		switch {
		case agentapi.Over(m.State) && !known:
			resp.Done = append(resp.Done, m.Name)
		case !agentapi.Over(m.State) && !known:
			resp.Resync = true
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set(agentapi.HeaderController, f.instance)
	_ = json.NewEncoder(w).Encode(resp)
}
