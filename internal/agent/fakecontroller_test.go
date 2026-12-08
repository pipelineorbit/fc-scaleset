package agent

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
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
	f := &fakeController{t: t, ca: ca, instance: "c1", joinTokens: map[string]*fakeJoinToken{}, servers: map[string]*fakeServer{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+agentapi.PathJoin, f.join)
	mux.HandleFunc("POST "+agentapi.PathConnect, f.connect)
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
