package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/pipelineorbit/fc-scaleset/internal/pki"
	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
)

func fakeWebPassword(t *testing.T, password string) []byte {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	require.NoError(t, err)
	return hash
}

func webRequest(t *testing.T, client *http.Client, method, url, body string, cookie *http.Cookie, bearer string, status int) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	require.NoError(t, err)
	if method == http.MethodPost || method == http.MethodDelete {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	res, err := client.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	require.Equal(t, status, res.StatusCode)
	return res
}

func TestWebLoginAndAtomicReload(t *testing.T) {
	dir := t.TempDir()
	pw := filepath.Join(dir, "password")
	token := filepath.Join(dir, "metrics")
	cert := filepath.Join(dir, "tls.crt")
	key := filepath.Join(dir, "tls.key")
	first := fakeWebPassword(t, "fake-first")
	second := fakeWebPassword(t, "fake-second")
	require.NoError(t, os.WriteFile(pw, first, 0o600))
	require.NoError(t, os.WriteFile(token, []byte("fake-metrics-first\n"), 0o600))
	var config *Config
	webAt := make(chan string, 1)
	workers := make(chan *workerSupervisor, 1)
	nextConfig := make(chan *Config, 1)
	hup := make(chan os.Signal, 1)
	c := startControllerWith(t, func(cfg *Config) {
		cfg.Web = &WebConfig{Listen: "127.0.0.1:0", PasswordFile: pw, MetricsTokenFile: token}
		config = cloneConfig(t, cfg)
	}, func(o *Options) {
		o.webListening = func(address string) { webAt <- address }
		o.beforeAdminServe = func(w *workerSupervisor) { workers <- w }
		o.Reload = hup
		o.LoadConfig = func() (*Config, error) { return <-nextConfig, nil }
	})
	address, supervisor := <-webAt, <-workers
	st := supervisor.get("linux").store
	ctx := context.Background()
	reload := func(cfg *Config, kind string) {
		t.Helper()
		count := func() int {
			rows, err := st.Read.ListEvents(ctx, db.ListEventsParams{Before: "~", PageSize: 100})
			require.NoError(t, err)
			n := 0
			for _, row := range rows {
				if row.Kind == kind {
					n++
				}
			}
			return n
		}
		before := count()
		nextConfig <- cfg
		hup <- syscall.SIGHUP
		require.Eventually(t, func() bool { return count() > before }, 5*time.Second, 5*time.Millisecond)
		supervisor.changeMu.Lock()
		supervisor.changeMu.Unlock()
	}

	httpURL := "http://" + address
	client := &http.Client{Transport: &http.Transport{}, Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()
	for _, p := range []string{"/readyz", "/healthz", "/scalesets/linux"} {
		res := webRequest(t, client, "GET", httpURL+p, "", nil, "", 200)
		require.Contains(t, res.Header.Get("Content-Security-Policy"), "frame-ancestors 'none'")
		require.Equal(t, "nosniff", res.Header.Get("X-Content-Type-Options"))
		require.Equal(t, "no-referrer", res.Header.Get("Referrer-Policy"))
	}
	webRequest(t, client, "GET", httpURL+"/api/v1/overview", "", nil, "fake-metrics-first", 401)
	webRequest(t, client, "GET", httpURL+"/metrics", "", nil, "", 401)
	webRequest(t, client, "GET", httpURL+"/metrics", "", nil, "fake-metrics-first", 200)
	res := webRequest(t, client, "POST", httpURL+"/api/v1/session", `{"password":"fake-first"}`, nil, "", 204)
	require.Len(t, res.Cookies(), 1)
	cookie := res.Cookies()[0]
	require.True(t, cookie.HttpOnly)
	require.False(t, cookie.Secure)
	require.Equal(t, http.SameSiteStrictMode, cookie.SameSite)
	raw, err := base64.RawURLEncoding.DecodeString(cookie.Value)
	require.NoError(t, err)
	require.Len(t, raw, 32)
	digest := sha256.Sum256(raw)
	prepared, err := prepareWeb(config.Web)
	require.NoError(t, err)
	arg := db.GetSessionParams{IDHash: digest[:], Now: time.Now().UnixMilli(), PasswordHashID: prepared.passwordID}
	_, err = st.Read.GetSession(ctx, arg)
	require.NoError(t, err)
	webRequest(t, client, "GET", httpURL+"/api/v1/overview", "", cookie, "", 200)
	webRequest(t, client, "GET", httpURL+"/metrics", "", cookie, "", 200)
	webRequest(t, client, "GET", httpURL+"/api/v1/missing", "", cookie, "", 404)
	for _, idle := range []bool{false, true} {
		key := sha256.Sum256([]byte{byte(len(first)), byte(0)})
		if idle {
			key[0] = 42
		}
		id := sha256.Sum256(key[:])
		now := time.Now()
		lastUsed, expires := now, now.Add(time.Hour)
		if idle {
			lastUsed = now.Add(-sessionIdle - time.Minute)
		} else {
			expires = now.Add(-time.Minute)
		}
		require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
			return q.InsertSession(ctx, db.InsertSessionParams{
				IDHash: id[:], PasswordHashID: prepared.passwordID, CreatedAt: now.Add(-24 * time.Hour).UnixMilli(),
				LastUsedAt: lastUsed.UnixMilli(), ExpiresAt: expires.UnixMilli(),
			})
		}))
		invalid := &http.Cookie{Name: sessionCookie, Value: base64.RawURLEncoding.EncodeToString(key[:])}
		webRequest(t, client, "GET", httpURL+"/api/v1/overview", "", invalid, "", 401)
	}

	next := cloneConfig(t, config)
	next.Web.CertFile, next.Web.KeyFile = cert, key
	require.NoError(t, os.WriteFile(pw, second, 0o600))
	require.NoError(t, os.WriteFile(token, []byte("fake-metrics-second"), 0o600))
	require.NoError(t, os.WriteFile(cert, []byte("fake-invalid-certificate"), 0o600))
	require.NoError(t, os.WriteFile(key, []byte("fake-invalid-key"), 0o600))
	reload(next, "configuration-reload-failed")
	webRequest(t, client, "GET", httpURL+"/api/v1/overview", "", cookie, "", 200)
	webRequest(t, client, "GET", httpURL+"/metrics", "", nil, "fake-metrics-first", 200)
	webRequest(t, client, "GET", httpURL+"/metrics", "", nil, "fake-metrics-second", 401)

	ca, err := pki.NewCA("fake web CA", time.Now(), time.Hour)
	require.NoError(t, err)
	writeTLS := func() []byte {
		t.Helper()
		pair, err := ca.Issue([]string{"127.0.0.1"}, time.Now(), time.Hour)
		require.NoError(t, err)
		certPEM, keyPEM := pemPair(t, pair)
		require.NoError(t, os.WriteFile(cert, certPEM, 0o600))
		require.NoError(t, os.WriteFile(key, keyPEM, 0o600))
		return pair.Certificate[0]
	}
	want := writeTLS()
	reload(next, "configuration-reloaded")
	_, err = st.Read.GetSession(ctx, arg)
	require.Error(t, err, "old password sessions must be removed permanently")

	roots := x509.NewCertPool()
	roots.AddCert(ca.Cert)
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13}}
	httpsClient := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	defer httpsClient.CloseIdleConnections()
	httpsURL := "https://" + address
	webRequest(t, httpsClient, "GET", httpsURL+"/api/v1/overview", "", cookie, "", 401)
	webRequest(t, httpsClient, "GET", httpsURL+"/metrics", "", nil, "fake-metrics-first", 401)
	res = webRequest(t, httpsClient, "GET", httpsURL+"/metrics", "", nil, "fake-metrics-second", 200)
	require.True(t, bytes.Equal(want, res.TLS.PeerCertificates[0].Raw))
	res = webRequest(t, httpsClient, "POST", httpsURL+"/api/v1/session", `{"password":"fake-second"}`, nil, "", 204)
	cookie = res.Cookies()[0]
	require.True(t, cookie.Secure)

	want = writeTLS()
	reload(next, "configuration-reloaded")
	httpsClient.CloseIdleConnections()
	res = webRequest(t, httpsClient, "GET", httpsURL+"/api/v1/overview", "", cookie, "", 200)
	require.True(t, bytes.Equal(want, res.TLS.PeerCertificates[0].Raw), "renewed certificate was not served")
	webRequest(t, httpsClient, "DELETE", httpsURL+"/api/v1/session", "", cookie, "", 204)
	webRequest(t, httpsClient, "GET", httpsURL+"/api/v1/overview", "", cookie, "", 401)

	agentRoots := x509.NewCertPool()
	caRow, err := st.Read.GetCA(ctx)
	require.NoError(t, err)
	require.True(t, agentRoots.AppendCertsFromPEM([]byte(caRow.Certificate)))
	agentClient := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: agentRoots}}, Timeout: 5 * time.Second}
	defer agentClient.CloseIdleConnections()
	webRequest(t, agentClient, "GET", "https://"+c.agentAt+"/readyz", "", nil, "", 200)
	webRequest(t, agentClient, "GET", "https://"+c.agentAt+"/healthz", "", nil, "", 200)
	webRequest(t, agentClient, "GET", "https://"+c.agentAt+"/metrics", "", nil, "", 404)
}

func TestWebForwardingTrust(t *testing.T) {
	for _, tt := range []struct {
		name, peer, host, chain, scheme, want string
		proxy, secure, allowed                bool
	}{
		{"direct spoof", "127.0.0.1", "127.0.0.1", "198.51.100.1", "https", "127.0.0.1", false, false, true},
		{"DNS rebinding", "127.0.0.1", "example.net", "", "", "127.0.0.1", false, false, false},
		{"trusted chain", "127.0.0.1", "example.net", "203.0.113.1, 198.51.100.1, 127.0.0.2", "https", "198.51.100.1", true, true, true},
		{"proxied plain HTTP", "127.0.0.1", "example.net", "198.51.100.1", "http", "198.51.100.1", true, false, false},
		{"ambiguous scheme", "127.0.0.1", "example.net", "198.51.100.1", "https, http", "198.51.100.1", true, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := &webRuntime{}
			if tt.proxy {
				c.proxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}
			}
			r := httptest.NewRequest("POST", "http://"+tt.host+"/api/v1/session", nil)
			r.RemoteAddr = net.JoinHostPort(tt.peer, "12345")
			r.Header.Set("X-Forwarded-For", tt.chain)
			if tt.scheme != "" {
				r.Header.Set("X-Forwarded-Proto", tt.scheme)
			}
			ctx := context.WithValue(r.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080})
			ip, secure, allowed := webClient(c, r.WithContext(ctx))
			require.Equal(t, tt.want, ip.String())
			require.Equal(t, tt.secure, secure)
			require.Equal(t, tt.allowed, allowed)
		})
	}
}

func TestWebLoginRateLimitsBeforeCheckingThePassword(t *testing.T) {
	c := &webRuntime{password: fakeWebPassword(t, "fake-valid")}
	reloads := &configReloader{}
	reloads.current.Store(&runtimeConfig{web: c})
	s := &webServer{reloads: reloads, checks: make(chan struct{}, 2), logins: map[netip.Addr]loginAttempts{}}
	check := func(password string, code int) {
		t.Helper()
		r := httptest.NewRequest("POST", "https://localhost/api/v1/session", strings.NewReader(`{"password":"`+password+`"}`))
		r.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.signIn(rec, r)
		require.Equal(t, code, rec.Code)
	}
	check(strings.Repeat("a", 73), 400)
	s.checks <- struct{}{}
	s.checks <- struct{}{}
	check("fake-invalid", 429)
	<-s.checks
	<-s.checks
	for range loginLimit {
		check("fake-invalid", 401)
	}
	check("fake-valid", 429)
	now := time.Now().Add(loginWindow)
	_, wait := s.allowLogin(netip.MustParseAddr("192.0.2.1"), now)
	require.Zero(t, wait)
}
