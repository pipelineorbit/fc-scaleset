package controller

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeGHES answers the requests actions/scaleset makes to refresh its
// admin token and look a runner up. The first token request stalls until
// release is closed.
func fakeGHES(t *testing.T, stalled chan<- struct{}, release <-chan struct{}) *httptest.Server {
	var once sync.Once
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v3/orgs/acme/actions/runners/registration-token":
			first := false
			once.Do(func() { first = true })
			if first {
				close(stalled)
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "registration", "expires_at": time.Now().Add(time.Hour)})
		case r.URL.Path == "/api/v3/actions/runner-registration":
			claims, _ := json.Marshal(map[string]any{"exp": time.Now().Add(time.Hour).Unix()})
			jwt := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + base64.RawURLEncoding.EncodeToString(claims) + "."
			_ = json.NewEncoder(w).Encode(map[string]any{"url": srv.URL + "/svc/", "token": jwt})
		case strings.HasSuffix(r.URL.Path, "/_apis/distributedtask/pools/0/agents"):
			_ = json.NewEncoder(w).Encode(map[string]any{"count": 0, "value": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestAStalledSessionRefreshDoesntHoldUpOtherCalls(t *testing.T) {
	stalled, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	free := func() { releaseOnce.Do(func() { close(release) }) }
	defer free()
	srv := fakeGHES(t, stalled, release)

	dir := t.TempDir()
	caFile := filepath.Join(dir, "ca.pem")
	token := filepath.Join(dir, "token")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(token, []byte("ghp_notarealtoken"), 0o600); err != nil {
		t.Fatal(err)
	}
	gh, _, err := newGitHubClient(GitHubConfig{Name: "ghes", TokenFile: token, CAFile: caFile}, srv.URL+"/acme", "test", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	c := gh.(scalesetClient)

	// The session's client starts a token refresh that stalls.
	sessionDone := make(chan error, 1)
	go func() {
		_, err := c.sessions.GetRunnerByName(context.Background(), "fc-session")
		sessionDone <- err
	}()
	<-stalled
	// Whatever happens, the stall ends eventually, so a regression fails
	// rather than hangs.
	time.AfterFunc(10*time.Second, free)

	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ref, err := c.GetRunnerByName(ctx, "fc-1")
	if err != nil || ref != nil {
		t.Fatalf("a worker call during the stalled refresh: %+v, %v", ref, err)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("a worker call waited %s behind the session's refresh", took)
	}
	free()
	if err := <-sessionDone; err != nil {
		t.Fatalf("the session's call: %v", err)
	}
}
