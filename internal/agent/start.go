package agent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"time"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
)

// maxJoinTokenFileBytes bounds the join token file: a token with its CA is a
// few hundred bytes.
const maxJoinTokenFileBytes = 64 << 10

// Defaults for a controller that leaves the connect answer's settings out.
const (
	defaultReportInterval = 10 * time.Second
	defaultLeaseDuration  = 40 * time.Second
)

// Agent is one server's agent.
type Agent struct {
	cfg      *Config
	logger   *slog.Logger
	version  string
	releases Releases

	// Tests replace these.
	sleep      func(context.Context, time.Duration) error
	jitter     func() float64
	releaseURL func(version string) string
	httpClient *http.Client
}

// New returns the agent for cfg. version is sent when it connects, and
// releases are the Firecracker releases it may install.
func New(cfg *Config, logger *slog.Logger, version string, releases Releases) *Agent {
	return &Agent{
		cfg: cfg, logger: logger, version: version, releases: releases,
		sleep: sleep, jitter: rand.Float64, releaseURL: releaseURL, httpClient: http.DefaultClient,
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Lock takes the state directory's lock, held until the returned file is
// closed.
func (a *Agent) Lock() (io.Closer, error) {
	return lockStateDir(a.cfg.StateDir)
}

// Session is one run's connection to the controller.
type Session struct {
	Identity *Identity
	Run      agentapi.Run
	// Client authenticates as the server, in this run.
	Client *agentapi.Client
	// Controller is the controller's instance ID when the run connected.
	Controller     string
	ReportInterval time.Duration
	LeaseDuration  time.Duration
}

// Join returns the server's identity, joining the controller first if the
// server hasn't yet. Errors a retry can't fix, such as a refused join token,
// are returned at once; anything else is retried until ctx ends.
func (a *Agent) Join(ctx context.Context) (*Identity, error) {
	dir, err := agentDir(a.cfg.StateDir)
	if err != nil {
		return nil, err
	}
	id, err := loadIdentity(dir)
	if err != nil {
		return nil, err
	}
	if id != nil && id.Joined() {
		a.removeJoinToken()
		return id, nil
	}
	tok, err := a.readJoinToken()
	if err != nil {
		return nil, err
	}
	// The server token is saved before it's sent, so a join whose answer is
	// lost can be retried with the same token, even after a crash. A new
	// join token gets a new server token: the controller only recognizes a
	// retry by the pair.
	if id == nil || id.JoinTokenID != tok.ID {
		id = &Identity{ServerToken: agentapi.NewServerToken(), JoinTokenID: tok.ID, CA: tok.CA}
		if err := saveIdentity(dir, id); err != nil {
			return nil, err
		}
	}
	client, err := a.client(id.CA)
	if err != nil {
		return nil, err
	}
	req := agentapi.JoinRequest{Token: tok.String(), Name: a.cfg.Name, TokenHash: agentapi.HashServerToken(id.ServerToken)}
	var resp agentapi.JoinResponse
	err = a.retry(ctx, "join", func() error {
		resp, err = client.Join(ctx, req)
		if err == nil && resp.ServerID == "" {
			// Not the controller's answer: a proxy's, say.
			return errors.New("the answer to join had no server ID")
		}
		return err
	}, unfixable)
	switch {
	case agentapi.HasCode(err, agentapi.CodeJoinRefused):
		return nil, fmt.Errorf("the controller refused the join token, which may have expired, been used up or been deleted; make a new one with \"fc-scaleset ctl join-token create\": %w", err)
	case agentapi.HasCode(err, agentapi.CodeNameTaken):
		return nil, fmt.Errorf("a server named %q is already on the controller; delete it there with \"fc-scaleset ctl server delete\", or set another name in the agent's configuration: %w", a.cfg.Name, err)
	case err != nil:
		return nil, fmt.Errorf("failed to join the controller: %w", err)
	}
	id.ServerID, id.Labels = resp.ServerID, resp.Labels
	if err := saveIdentity(dir, id); err != nil {
		return nil, err
	}
	a.logger.Info("joined the controller", "server", a.cfg.Name, "serverID", id.ServerID, "labels", id.Labels)
	a.removeJoinToken()
	return id, nil
}

// Connect starts a new run and connects it. The controller then treats the
// runners it had placed on this server as gone, so call it only after
// leftover microVMs are cleaned up.
func (a *Agent) Connect(ctx context.Context, id *Identity) (*Session, error) {
	if !id.Joined() {
		return nil, errors.New("the server hasn't joined the controller")
	}
	dir, err := agentDir(a.cfg.StateDir)
	if err != nil {
		return nil, err
	}
	run, err := nextRun(dir)
	if err != nil {
		return nil, err
	}
	client, err := a.client(id.CA)
	if err != nil {
		return nil, err
	}
	client = client.WithIdentity(id.ServerToken, run)
	var resp agentapi.ConnectResponse
	var controller string
	// A retry reuses the run, so it's the same connect to the controller.
	err = a.retry(ctx, "connect", func() error {
		resp, controller, err = client.Connect(ctx, agentapi.ConnectRequest{AgentVersion: a.version})
		if err == nil && (resp.Server == "" || controller == "") {
			// Not the controller's answer: a proxy's, say.
			return errors.New("the answer to connect had no server name or controller instance")
		}
		return err
	}, unfixable)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to the controller: %w", err)
	}
	s := &Session{
		Identity:       id,
		Run:            run,
		Client:         client,
		Controller:     controller,
		ReportInterval: clamp(time.Duration(resp.ReportInterval), defaultReportInterval, time.Second, 5*time.Minute),
		LeaseDuration:  clamp(time.Duration(resp.LeaseDuration), defaultLeaseDuration, 5*time.Second, time.Hour),
	}
	a.logger.Info("connected to the controller", "server", resp.Server, "run", run.String(), "controller", controller)
	return s, nil
}

// unfixable reports whether a retry can't fix an error from joining or
// connecting: one the controller says is final, or a certificate that
// doesn't chain to the CA the agent trusts, which means the wrong
// controller or the wrong token. Nothing runs yet, so the agent stops and
// says so.
func unfixable(err error) bool {
	var verify *tls.CertificateVerificationError
	return !agentapi.Retryable(err) || errors.As(err, &verify)
}

func clamp(d, def, lo, hi time.Duration) time.Duration {
	if d == 0 {
		return def
	}
	return min(max(d, lo), hi)
}

// client returns a client that trusts caDER, from the join token, if
// there's one, or else caFile, or else the system's roots.
func (a *Agent) client(caDER []byte) (*agentapi.Client, error) {
	var roots *x509.CertPool
	var err error
	switch {
	case caDER != nil:
		roots, err = agentapi.CAPool(caDER)
	case a.cfg.CAFile != "":
		var pemCerts []byte
		pemCerts, err = os.ReadFile(a.cfg.CAFile)
		if err == nil {
			roots, err = agentapi.PEMPool(pemCerts)
		}
		if err != nil {
			err = fmt.Errorf("failed to read caFile %s: %w", a.cfg.CAFile, err)
		}
	}
	if err != nil {
		return nil, err
	}
	return agentapi.NewClient(a.cfg.Controller, roots)
}

func (a *Agent) readJoinToken() (agentapi.JoinToken, error) {
	path := a.cfg.JoinTokenFile
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return agentapi.JoinToken{}, fmt.Errorf("the server hasn't joined the controller, and there's no join token in %s: make one with \"fc-scaleset ctl join-token create\" on the controller", path)
	}
	if err != nil {
		return agentapi.JoinToken{}, fmt.Errorf("failed to read the join token: %w", err)
	}
	defer f.Close()
	if info, err := f.Stat(); err == nil && info.Mode().Perm()&0o077 != 0 {
		a.logger.Warn("others can read the join token file; it should be mode 0600", "file", path, "mode", info.Mode().Perm().String())
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxJoinTokenFileBytes))
	if err != nil {
		return agentapi.JoinToken{}, fmt.Errorf("failed to read the join token: %w", err)
	}
	tok, err := agentapi.ParseJoinToken(string(raw))
	if err != nil {
		return agentapi.JoinToken{}, fmt.Errorf("%s: %w", path, err)
	}
	return tok, nil
}

// removeJoinToken deletes the join token file once it's no longer needed.
func (a *Agent) removeJoinToken() {
	err := os.Remove(a.cfg.JoinTokenFile)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		a.logger.Warn("failed to delete the join token file, which is no longer needed", "file", a.cfg.JoinTokenFile, "error", err)
	}
}

// retry calls fn until it succeeds, fatal says its error can't be fixed by
// retrying, or ctx ends. It waits with backoff between tries, longer when
// the controller says so or doesn't support this agent's version yet.
func (a *Agent) retry(ctx context.Context, what string, fn func() error, fatal func(error) bool) error {
	for attempt := 0; ; attempt++ {
		err := fn()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if fatal(err) {
			return err
		}
		d := agentapi.Backoff(attempt, a.jitter())
		var apiErr *agentapi.Error
		if errors.As(err, &apiErr) {
			if apiErr.Code == agentapi.CodeVersionUnsupported {
				d = time.Minute
			}
			d = max(d, apiErr.RetryAfter)
		}
		a.logger.Warn("failed to reach the controller; retrying", "request", what, "error", err, "in", d)
		if err := a.sleep(ctx, d); err != nil {
			return err
		}
	}
}
