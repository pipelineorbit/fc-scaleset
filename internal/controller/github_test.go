package controller

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"database/sql"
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
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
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

func TestScaleSetDeletionThroughSDK(t *testing.T) {
	dir := t.TempDir()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	keyFile := filepath.Join(dir, "fake-app.pem")
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{
		Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key),
	}), 0o600))

	for _, tc := range []struct {
		name, failPath, groupBody string
		retained, deleted         bool
		defaultGroup              bool
	}{
		{name: "installation-token-404", failPath: "/api/v3/app/installations/1/access_tokens", retained: true},
		{name: "registration-token-404", failPath: "/api/v3/orgs/acme/actions/runners/registration-token", retained: true},
		{name: "tenant-token-404", failPath: "/api/v3/actions/runner-registration", retained: true},
		{name: "default-group-auth-404", failPath: "/api/v3/app/installations/1/access_tokens", retained: true, defaultGroup: true},
		{name: "group-404", failPath: "/svc/_apis/runtime/runnergroups/"},
		{name: "group-empty", groupBody: `{"count":0,"value":[]}`},
		{name: "group-count-only", groupBody: `{"count":0}`},
		{name: "group-malformed", groupBody: `{}`, retained: true},
		{name: "group-invalid-json", groupBody: `{"count":0`, retained: true},
		{name: "group-oversized", groupBody: `{"count":0,"value":[]}` + strings.Repeat(" ", 64<<10), retained: true},
		{name: "lookup-404", failPath: "/svc/_apis/runtime/runnerscalesets"},
		{name: "delete-404", failPath: "/svc/_apis/runtime/runnerscalesets/77"},
		{name: "existing", deleted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var deletes atomic.Int32
			var srv *httptest.Server
			srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == tc.failPath {
					http.NotFound(w, r)
					return
				}
				switch r.URL.Path {
				case "/api/v3/app/installations/1/access_tokens":
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(map[string]any{"token": "ghs_notarealtoken", "expires_at": time.Now().Add(time.Hour)})
				case "/api/v3/orgs/acme/actions/runners/registration-token":
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(map[string]any{"token": "registration", "expires_at": time.Now().Add(time.Hour)})
				case "/api/v3/actions/runner-registration":
					claims, _ := json.Marshal(map[string]any{"exp": time.Now().Add(time.Hour).Unix()})
					jwt := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + base64.RawURLEncoding.EncodeToString(claims) + "."
					_ = json.NewEncoder(w).Encode(map[string]any{"url": srv.URL + "/svc/", "token": jwt})
				case "/svc/_apis/runtime/runnergroups/":
					if tc.groupBody != "" {
						_, _ = w.Write([]byte(tc.groupBody))
					} else {
						_, _ = w.Write([]byte(`{"count":1,"value":[{"id":2,"name":"custom"}]}`))
					}
				case "/svc/_apis/runtime/runnerscalesets":
					_, _ = w.Write([]byte(`{"count":1,"value":[{"id":77,"name":"linux"}]}`))
				case "/svc/_apis/runtime/runnerscalesets/77":
					if r.Method != http.MethodDelete {
						t.Errorf("unexpected method %s", r.Method)
						http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
						return
					}
					deletes.Add(1)
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected SDK request: %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(srv.Close)
			caFile := filepath.Join(t.TempDir(), "ca.pem")
			require.NoError(t, os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o644))
			g := GitHubConfig{CAFile: caFile, App: &AppConfig{ClientID: "fake-client", InstallationID: 1, PrivateKeyFile: keyFile}}
			h := newWorkerHarness(t, func(cfg *ScaleSetConfig) {
				cfg.URL = srv.URL + "/acme"
				if !tc.defaultGroup {
					cfg.RunnerGroup = "custom"
				}
			})
			ops, admin := scaleSetOperations(t, h)
			ops.githubs[""] = g
			ops.newGitHub = func(g GitHubConfig, url string) (gitHubAPI, string, error) {
				return newGitHubClient(g, url, "test", slog.New(slog.DiscardHandler))
			}
			markRemoved(t, h)
			ctx := context.Background()
			err := admin.DeleteScaleSet(ctx, "linux")
			if tc.retained {
				require.ErrorContains(t, err, "503")
				_, err = h.st.Read.GetScaleSet(ctx, "linux")
				require.NoError(t, err, "unconfirmed absence must keep the row")
			} else {
				require.NoError(t, err)
				_, err = h.st.Read.GetScaleSet(ctx, "linux")
				require.ErrorIs(t, err, sql.ErrNoRows)
			}
			require.Equal(t, tc.deleted, deletes.Load() != 0, "don't delete without resolving the remote identity")
		})
	}
}
