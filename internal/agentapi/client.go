package agentapi

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Timeouts of the agent's requests.
const (
	RequestTimeout = 15 * time.Second
	// A long poll gets its wait and this much more.
	pollSlack = 15 * time.Second
	// The largest answer the agent reads: a full list for a busy server.
	maxResponseBytes = 32 << 20
	maxErrorBytes    = 64 << 10
)

// Client is the agent's side of the protocol. It speaks only TLS 1.3, never
// follows a redirect, and with a CA trusts only that CA.
type Client struct {
	base  *url.URL
	http  *http.Client
	token string
	run   Run
}

// NewClient returns a client for the controller at baseURL. With roots (the
// CA from a join token, the one saved when the agent joined, or the agent's
// caFile), the controller's certificate must chain to one of them and
// nothing else; with nil, to the system's roots.
func NewClient(baseURL string, roots *x509.CertPool) (*Client, error) {
	u, err := ParseControllerURL(baseURL)
	if err != nil {
		return nil, err
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = tlsConfig
	transport.ForceAttemptHTTP2 = true
	return &Client{
		base: u,
		http: &http.Client{
			Transport: transport,
			// A redirect could send the server token somewhere else.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// SafeURL is a URL to quote in an error: its scheme, host and path only,
// since its user and query may hold a secret.
func SafeURL(u *url.URL) string {
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}).String()
}

// ParseControllerURL checks a controller URL: https, a host, and nothing
// that doesn't belong in a base URL.
func ParseControllerURL(s string) (*url.URL, error) {
	u, err := url.Parse(s)
	if err != nil {
		// The parse error repeats the URL, which may hold a password.
		return nil, errors.New("the controller URL must be https://<host>[:<port>]")
	}
	if u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("controller URL %q must be https://<host>[:<port>], without a user, query or fragment", SafeURL(u))
	}
	u.Path = strings.TrimSuffix(u.Path, "/")
	return u, nil
}

// CAPool is a pool of just the CA certificate caDER, as a join token carries.
func CAPool(caDER []byte) (*x509.CertPool, error) {
	ca, err := x509.ParseCertificate(caDER)
	if err != nil {
		return nil, fmt.Errorf("failed to parse the controller's CA: %w", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	return pool, nil
}

// PEMPool is a pool of the certificates in a PEM file, such as an agent's
// caFile.
func PEMPool(pemCerts []byte) (*x509.CertPool, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemCerts) {
		return nil, errors.New("no certificates in PEM")
	}
	return pool, nil
}

// WithIdentity returns a client that authenticates as a server, in a run.
func (c *Client) WithIdentity(serverToken string, run Run) *Client {
	cp := *c
	cp.token = serverToken
	cp.run = run
	return &cp
}

// Join trades a join token for the server's identity.
func (c *Client) Join(ctx context.Context, req JoinRequest) (JoinResponse, error) {
	var out JoinResponse
	_, err := c.do(ctx, http.MethodPost, PathJoin, nil, req, &out, RequestTimeout)
	return out, err
}

// Connect starts the agent's run. It returns the controller's instance ID.
func (c *Client) Connect(ctx context.Context, req ConnectRequest) (ConnectResponse, string, error) {
	var out ConnectResponse
	id, err := c.do(ctx, http.MethodPost, PathConnect, nil, req, &out, RequestTimeout)
	return out, id, err
}

// Assignments asks for what changed after since, waiting up to wait for a
// change. It returns the controller's instance ID too.
func (c *Client) Assignments(ctx context.Context, since int64, wait time.Duration) (Assignments, string, error) {
	q := url.Values{}
	q.Set("since", strconv.FormatInt(since, 10))
	q.Set("wait", wait.String())
	var out Assignments
	id, err := c.do(ctx, http.MethodGet, PathAssignments, q, nil, &out, wait+pollSlack)
	return out, id, err
}

// Status sends the server's full state.
func (c *Client) Status(ctx context.Context, s Status) (StatusResponse, string, error) {
	var out StatusResponse
	id, err := c.do(ctx, http.MethodPut, PathStatus, nil, s, &out, RequestTimeout)
	return out, id, err
}

func (c *Client) do(ctx context.Context, method, path string, query url.Values, in, out any, timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	u := *c.base
	u.Path += path
	u.RawQuery = query.Encode()
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return "", err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return "", err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
		req.Header.Set(HeaderRun, c.run.String())
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	controller := resp.Header.Get(HeaderController)
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return controller, readError(resp)
	}
	// The whole body, so an answer cut short or followed by anything else
	// is an error to retry, not a success.
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return controller, fmt.Errorf("failed to read the controller's answer to %s: %w", path, err)
	}
	if len(raw) > maxResponseBytes {
		return controller, fmt.Errorf("the controller's answer to %s is larger than %d bytes", path, maxResponseBytes)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return controller, fmt.Errorf("failed to read the controller's answer to %s: %w", path, err)
	}
	return controller, nil
}

func readError(resp *http.Response) error {
	e := &Error{Status: resp.StatusCode}
	e.RetryAfter = retryAfter(resp.Header.Get("Retry-After"), time.Now())
	var body ErrorBody
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBytes+1))
	// Only a whole JSON body with a code is the controller's; anything else,
	// a proxy's error page or an answer cut short, leaves Code empty and is
	// retried, so it can never stop the agent's microVMs.
	if err == nil && len(raw) <= maxErrorBytes &&
		strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") && json.Unmarshal(raw, &body) == nil {
		e.Code = body.Error
		e.Message = body.Message
	}
	return e
}

// maxRetryAfter caps a Retry-After, which might come from a proxy, so the
// agent can't be told to wait for hours.
const maxRetryAfter = 5 * time.Minute

// retryAfter parses a Retry-After header: seconds, or an HTTP date.
func retryAfter(s string, now time.Time) time.Duration {
	var d time.Duration
	if secs, err := strconv.Atoi(s); err == nil {
		d = time.Duration(min(max(secs, 0), int(maxRetryAfter/time.Second))) * time.Second
	} else if t, err := http.ParseTime(s); err == nil {
		d = t.Sub(now)
	}
	return min(max(d, 0), maxRetryAfter)
}

// Backoff is the agent's retry delay: 1 second, doubling to 30, with up to
// 20% jitter. jitter is a random number in [0, 1).
func Backoff(attempt int, jitter float64) time.Duration {
	d := time.Second
	for i := 0; i < attempt && d < 30*time.Second; i++ {
		d *= 2
	}
	d = min(d, 30*time.Second)
	return d - time.Duration(float64(d)*0.2*jitter)
}

// Retryable reports whether the agent should try a request again later:
// anything but a fatal error or a refused join. A code the protocol doesn't
// list, which a proxy could send, is retried.
func Retryable(err error) bool {
	var e *Error
	if !errors.As(err, &e) {
		return true
	}
	switch e.Code {
	case CodeIdentityRevoked, CodeRunSuperseded, CodeJoinRefused, CodeNameTaken:
		return false
	}
	return true
}
