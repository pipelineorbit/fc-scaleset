package agentapi

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pipelineorbit/fc-scaleset/internal/pki"
)

var now = time.Now()

// tlsServer serves handler over TLS with a certificate for 127.0.0.1 from a
// new CA, and returns the server and the CA.
func tlsServer(t *testing.T, handler http.Handler, configure func(*tls.Config)) (*httptest.Server, *pki.CA) {
	t.Helper()
	ca, err := pki.NewCA("test controller CA", now, time.Hour)
	require.NoError(t, err)
	cert, err := ca.Issue([]string{"127.0.0.1", "localhost"}, now, time.Hour)
	require.NoError(t, err)
	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	if configure != nil {
		configure(srv.TLS)
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, ca
}

func newClient(t *testing.T, url string, caDER []byte) *Client {
	t.Helper()
	var roots *x509.CertPool
	if caDER != nil {
		var err error
		roots, err = CAPool(caDER)
		require.NoError(t, err)
	}
	c, err := NewClient(url, roots)
	require.NoError(t, err)
	return c
}

func TestClientTrustsOnlyTheJoinTokensCA(t *testing.T) {
	var calls atomic.Int32
	srv, ca := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set(HeaderController, "c1")
		_ = json.NewEncoder(w).Encode(JoinResponse{ServerID: "s1", Labels: map[string]string{"pool": "a"}})
	}), nil)
	ctx := context.Background()

	c := newClient(t, srv.URL, ca.Cert.Raw)
	resp, err := c.Join(ctx, JoinRequest{Token: "t", Name: "n", TokenHash: "h"})
	require.NoError(t, err)
	assert.Equal(t, "s1", resp.ServerID)
	assert.Equal(t, int32(1), calls.Load())

	other, err := pki.NewCA("someone else", now, time.Hour)
	require.NoError(t, err)
	for name, caDER := range map[string][]byte{"another CA": other.Cert.Raw, "the system's roots": nil} {
		c := newClient(t, srv.URL, caDER)
		_, err = c.Join(ctx, JoinRequest{Token: "secret"})
		var verify *tls.CertificateVerificationError
		require.ErrorAs(t, err, &verify, name)
	}
	assert.Equal(t, int32(1), calls.Load(), "nothing was sent to a controller the agent doesn't trust")
}

func TestClientRequiresTLS13(t *testing.T) {
	srv, ca := tlsServer(t, http.NotFoundHandler(), func(c *tls.Config) { c.MaxVersion = tls.VersionTLS12 })
	c := newClient(t, srv.URL, ca.Cert.Raw)
	_, err := c.Join(context.Background(), JoinRequest{})
	require.ErrorContains(t, err, "protocol version")
}

func TestClientNeverFollowsRedirects(t *testing.T) {
	var followed atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/elsewhere", func(http.ResponseWriter, *http.Request) { followed.Store(true) })
	mux.HandleFunc(PathConnect, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
	})
	srv, ca := tlsServer(t, mux, nil)
	c := newClient(t, srv.URL, ca.Cert.Raw)

	_, _, err := c.WithIdentity("token", Run{Number: 1, ID: "a"}).Connect(context.Background(), ConnectRequest{})
	var apiErr *Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusTemporaryRedirect, apiErr.Status)
	assert.False(t, followed.Load(), "the server token never goes anywhere else")
}

func TestClientSendsIdentityAndReadsTheController(t *testing.T) {
	var got *http.Request
	srv, ca := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		w.Header().Set(HeaderController, "instance-7")
		_ = json.NewEncoder(w).Encode(Assignments{Revision: 12, Full: true})
	}), nil)
	c := newClient(t, srv.URL+"/", ca.Cert.Raw)

	_, err := c.Join(context.Background(), JoinRequest{})
	require.NoError(t, err)
	assert.Empty(t, got.Header.Get("Authorization"), "joining has no server token yet")

	a, controller, err := c.WithIdentity("tok", Run{Number: 42, ID: "6f1c"}).Assignments(context.Background(), 1840, 50*time.Second)
	require.NoError(t, err)
	assert.Equal(t, int64(12), a.Revision)
	assert.Equal(t, "instance-7", controller)
	assert.Equal(t, PathAssignments, got.URL.Path)
	assert.Equal(t, "1840", got.URL.Query().Get("since"))
	assert.Equal(t, "50s", got.URL.Query().Get("wait"))
	assert.Equal(t, "Bearer tok", got.Header.Get("Authorization"))
	assert.Equal(t, "42.6f1c", got.Header.Get(HeaderRun))
}

func TestClientErrors(t *testing.T) {
	cases := map[string]struct {
		handler   http.HandlerFunc
		code      string
		fatal     bool
		retryable bool
		retry     time.Duration
	}{
		"a revoked identity": {
			handler: func(w http.ResponseWriter, _ *http.Request) {
				WriteError(w, http.StatusUnauthorized, CodeIdentityRevoked, "server deleted", 0)
			},
			code: CodeIdentityRevoked, fatal: true,
		},
		"a superseded run": {
			handler: func(w http.ResponseWriter, _ *http.Request) {
				WriteError(w, http.StatusConflict, CodeRunSuperseded, "", 0)
			},
			code: CodeRunSuperseded, fatal: true,
		},
		"a proxy's 401 without a code": {
			handler: func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "<html>Unauthorized</html>", http.StatusUnauthorized)
			},
			retryable: true,
		},
		"a proxy's JSON without our code": {
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"message":"conflict"}`))
			},
			retryable: true,
		},
		"too many reports": {
			handler: func(w http.ResponseWriter, _ *http.Request) {
				WriteError(w, http.StatusTooManyRequests, CodeTooManyRequests, "", 2500*time.Millisecond)
			},
			code: CodeTooManyRequests, retryable: true, retry: 3 * time.Second,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			srv, ca := tlsServer(t, tc.handler, nil)
			c := newClient(t, srv.URL, ca.Cert.Raw)
			_, _, err := c.WithIdentity("t", Run{Number: 1, ID: "a"}).Status(context.Background(), Status{})
			var apiErr *Error
			require.ErrorAs(t, err, &apiErr)
			assert.Equal(t, tc.code, apiErr.Code)
			assert.Equal(t, tc.fatal, Fatal(err))
			assert.Equal(t, tc.retryable, Retryable(err))
			assert.Equal(t, tc.retry, apiErr.RetryAfter)
		})
	}
	assert.True(t, Retryable(errors.New("connection refused")), "network errors are retried")
	assert.True(t, Retryable(&Error{Status: 400, Code: CodeBadRequest}), "a proxy could send any code")
	assert.False(t, Retryable(&Error{Status: 403, Code: CodeJoinRefused}))
}

func TestPEMPool(t *testing.T) {
	ca, err := pki.NewCA("ca", now, time.Hour)
	require.NoError(t, err)
	pool, err := PEMPool(ca.CertPEM())
	require.NoError(t, err)
	_, err = ca.Cert.Verify(x509.VerifyOptions{Roots: pool})
	assert.NoError(t, err)
	_, err = PEMPool([]byte("not PEM"))
	assert.Error(t, err)
}

func TestAnErrorCutShortIsNeverFatal(t *testing.T) {
	srv, ca := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, buf, err := w.(http.Hijacker).Hijack()
		require.NoError(t, err)
		defer conn.Close()
		// A whole error body, but the connection ends before Content-Length.
		_, _ = buf.WriteString("HTTP/1.1 401 Unauthorized\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n" + `{"error":"identity_revoked"}`)
		_ = buf.Flush()
	}), nil)
	c := newClient(t, srv.URL, ca.Cert.Raw)
	_, _, err := c.WithIdentity("t", Run{Number: 1, ID: "a"}).Status(context.Background(), Status{})
	require.Error(t, err)
	assert.False(t, Fatal(err), "%v", err)
	assert.True(t, Retryable(err))
}

func TestClientRefusesMalformedAnswers(t *testing.T) {
	for name, body := range map[string]string{
		"trailing data": `{"revision":1}{"revision":2}`,
		"cut short":     `{"revision":1,"runners":[`,
		"not JSON":      `<html>`,
	} {
		srv, ca := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(body))
		}), nil)
		c := newClient(t, srv.URL, ca.Cert.Raw)
		_, _, err := c.WithIdentity("t", Run{Number: 1, ID: "a"}).Assignments(context.Background(), 0, time.Second)
		require.Error(t, err, name)
		assert.True(t, Retryable(err), name)
	}
}

func TestNewClientRefusesPlainHTTP(t *testing.T) {
	for _, u := range []string{"http://ctl:8443", "ctl:8443", "https://user:hunter2@ctl:8443", "https://ctl:8443?x=1", "https://user:hunter2@[::1"} {
		_, err := NewClient(u, nil)
		assert.ErrorContains(t, err, "must be https://", u)
		assert.NotContains(t, err.Error(), "hunter2", "a password never appears in an error")
	}
}

func TestClientTrustsExactlyTheRootsItIsGiven(t *testing.T) {
	// A unit test can't add a CA to the system's roots, so check that the
	// TLS configuration uses the pool as given, not merged with them.
	ca, err := pki.NewCA("ca", now, time.Hour)
	require.NoError(t, err)
	pool, err := CAPool(ca.Cert.Raw)
	require.NoError(t, err)
	c, err := NewClient("https://ctl:8443", pool)
	require.NoError(t, err)
	tlsConfig := c.http.Transport.(*http.Transport).TLSClientConfig
	assert.Same(t, pool, tlsConfig.RootCAs)
	assert.False(t, tlsConfig.InsecureSkipVerify)
	assert.Nil(t, tlsConfig.VerifyPeerCertificate)
	assert.Equal(t, uint16(tls.VersionTLS13), tlsConfig.MinVersion)
}

func TestRetryAfter(t *testing.T) {
	at := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	for header, want := range map[string]time.Duration{
		"":                              0,
		"3":                             3 * time.Second,
		"-3":                            0,
		"999999999999":                  maxRetryAfter,
		"Tue, 08 Dec 2026 12:00:30 GMT": 30 * time.Second,
		"Tue, 08 Dec 2026 11:59:00 GMT": 0,
		"Wed, 09 Dec 2026 12:00:00 GMT": maxRetryAfter,
		"soon":                          0,
	} {
		assert.Equal(t, want, retryAfter(header, at), header)
	}
}

func TestValidateServerName(t *testing.T) {
	for _, ok := range []string{"a", "fsn1-04", "uropa", "node.fsn1", strings.Repeat("a", 63)} {
		assert.NoError(t, ValidateServerName(ok), ok)
	}
	for _, bad := range []string{"", "-a", "a-", ".a", "a.", "Uropa", "a_b", "a b", "a/b", strings.Repeat("a", 64)} {
		assert.Error(t, ValidateServerName(bad), bad)
	}
}

func TestJoinToken(t *testing.T) {
	ca, err := pki.NewCA("ca", now, time.Hour)
	require.NoError(t, err)
	tok := NewJoinToken(ca.Cert.Raw)
	s := tok.String()
	assert.True(t, strings.HasPrefix(s, "fcs1."+tok.ID+"."))

	parsed, err := ParseJoinToken(" " + s + "\n")
	require.NoError(t, err)
	assert.Equal(t, tok.ID, parsed.ID)
	assert.Equal(t, tok.Secret, parsed.Secret)
	assert.Equal(t, ca.Cert.Raw, parsed.CA)
	assert.Equal(t, tok.SecretHash(), parsed.SecretHash())
	assert.NotEqual(t, tok.SecretHash(), NewJoinToken(nil).SecretHash())

	noCA, err := ParseJoinToken(NewJoinToken(nil).String())
	require.NoError(t, err)
	assert.Nil(t, noCA.CA, "a controller with its own certificate sends no CA")

	server, err := ca.Issue([]string{"ctl"}, now, time.Hour)
	require.NoError(t, err)
	notCA := tok
	notCA.CA = server.Certificate[0]
	for bad, want := range map[string]string{
		"":                              "not a join token",
		"fcs2.a.b.c":                    "not a join token",
		"fcs1.id.short.":                "not a join token",
		strings.Replace(s, ".", "/", 1): "not a join token",
		strings.TrimSuffix(s, s[len(s)-4:]) + "!!!!": "base64url",
		notCA.String(): "isn't a CA",
	} {
		_, err := ParseJoinToken(bad)
		assert.ErrorContains(t, err, want, bad)
	}
}

func TestServerTokens(t *testing.T) {
	a, b := NewServerToken(), NewServerToken()
	assert.NotEqual(t, a, b)
	assert.Len(t, HashServerToken(a), 64)
	assert.Equal(t, HashServerToken(a), HashServerToken(a))
	assert.NotContains(t, HashServerToken(a), a)
}

func TestRuns(t *testing.T) {
	r, err := ParseRun("42.6f1c0e9a")
	require.NoError(t, err)
	assert.Equal(t, Run{Number: 42, ID: "6f1c0e9a"}, r)
	assert.Equal(t, "42.6f1c0e9a", r.String())
	for _, bad := range []string{"", "42", "0.a", "-1.a", "x.a", "42.", "42.a b"} {
		_, err := ParseRun(bad)
		assert.Error(t, err, bad)
	}

	assert.Equal(t, 1, Run{43, "b"}.Compare(r), "a higher number is newer")
	assert.Equal(t, 0, Run{42, "6f1c0e9a"}.Compare(r), "a retry of the same run")
	assert.Equal(t, -1, Run{42, "other"}.Compare(r), "the same number from another process never takes over")
	assert.Equal(t, -1, Run{41, "c"}.Compare(r))
}

func TestDurationJSON(t *testing.T) {
	raw, err := json.Marshal(ConnectResponse{ReportInterval: Duration(10 * time.Second), LeaseDuration: Duration(40 * time.Second)})
	require.NoError(t, err)
	assert.JSONEq(t, `{"server":"","reportInterval":"10s","leaseDuration":"40s"}`, string(raw))
	var back ConnectResponse
	require.NoError(t, json.Unmarshal(raw, &back))
	assert.Equal(t, Duration(40*time.Second), back.LeaseDuration)
	assert.Error(t, json.Unmarshal([]byte(`{"leaseDuration":"forever"}`), &back))
}

func TestBackoff(t *testing.T) {
	assert.Equal(t, time.Second, Backoff(0, 0))
	assert.Equal(t, 2*time.Second, Backoff(1, 0))
	assert.Equal(t, 16*time.Second, Backoff(4, 0))
	assert.Equal(t, 30*time.Second, Backoff(5, 0))
	assert.Equal(t, 30*time.Second, Backoff(100, 0))
	assert.Equal(t, 24*time.Second, Backoff(100, 1), "jitter takes up to a fifth off")
}

func TestControllerURLErrorsDontQuoteSecrets(t *testing.T) {
	for _, raw := range []string{
		"https://x:notarealtoken@ctl.example",
		"https://ctl.example/?token=notarealtoken",
		"https://ctl.example/#notarealtoken",
		"http://x:notarealtoken@ctl.example/%zz",
	} {
		_, err := ParseControllerURL(raw)
		if err == nil {
			t.Fatalf("%s was accepted", raw)
		}
		if strings.Contains(err.Error(), "notarealtoken") {
			t.Errorf("the error quotes the secret: %v", err)
		}
	}
	if _, err := ParseControllerURL("https://ctl.example:8443/"); err != nil {
		t.Fatal(err)
	}
}
