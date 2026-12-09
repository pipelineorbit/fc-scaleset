package controller

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"
)

// gitHubAPI is the part of *scaleset.Client a worker uses.
type gitHubAPI interface {
	GetRunnerGroupByName(ctx context.Context, name string) (*scaleset.RunnerGroup, error)
	GetRunnerScaleSet(ctx context.Context, runnerGroupID int, name string) (*scaleset.RunnerScaleSet, error)
	CreateRunnerScaleSet(ctx context.Context, rs *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error)
	UpdateRunnerScaleSet(ctx context.Context, id int, rs *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error)
	DeleteRunnerScaleSet(ctx context.Context, id int) error
	GenerateJitRunnerConfig(ctx context.Context, setting *scaleset.RunnerScaleSetJitRunnerSetting, scaleSetID int) (*scaleset.RunnerScaleSetJitRunnerConfig, error)
	GetRunnerByName(ctx context.Context, name string) (*scaleset.RunnerReference, error)
	RemoveRunner(ctx context.Context, runnerID int64) error
	SetSystemInfo(info scaleset.SystemInfo)
	// openSession opens a message session for the scale set.
	openSession(ctx context.Context, scaleSetID int, owner string) (session, error)
}

// session is a message session: what the listener polls, and Close.
type session interface {
	listener.Client
	Close(ctx context.Context) error
}

// boundedSession bounds a session's calls other than the long poll, which
// keeps the client's own timeouts: actions/scaleset's listener
// acknowledges each message without a deadline.
type boundedSession struct {
	session
	timeout time.Duration
}

func (b boundedSession) DeleteMessage(ctx context.Context, id int) error {
	ctx, cancel := context.WithTimeout(ctx, b.timeout)
	defer cancel()
	return b.session.DeleteMessage(ctx, id)
}

func (b boundedSession) AcquireJobs(ctx context.Context, ids []int64) ([]int64, error) {
	ctx, cancel := context.WithTimeout(ctx, b.timeout)
	defer cancel()
	return b.session.AcquireJobs(ctx, ids)
}

func (b boundedSession) Close(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, b.timeout)
	defer cancel()
	return b.session.Close(ctx)
}

// scalesetClient adapts actions/scaleset to gitHubAPI with two clients
// made from the same credentials: one for the message session, one for
// everything else. Each refreshes its admin token under a lock that
// doesn't honor contexts (Client.updateTokenIfNeeded in v0.5.0), so a
// refresh stalled under the long poll can't hold up the worker's
// bookkeeping calls.
type scalesetClient struct {
	*scaleset.Client
	sessions *scaleset.Client
}

func (c scalesetClient) SetSystemInfo(info scaleset.SystemInfo) {
	c.Client.SetSystemInfo(info)
	c.sessions.SetSystemInfo(info)
}

func (c scalesetClient) openSession(ctx context.Context, scaleSetID int, owner string) (session, error) {
	return c.sessions.MessageSessionClient(ctx, scaleSetID, owner)
}

// systemInfo is what the controller tells GitHub about itself.
func systemInfo(version string, scaleSetID int) scaleset.SystemInfo {
	return scaleset.SystemInfo{System: "fc-scaleset", Subsystem: "controller", Version: version, ScaleSetID: scaleSetID}
}

// newGitHubClient makes the client for a scale set on url with a github
// entry's credentials. The key or token is read from its file each time a
// client is made, and goes nowhere but the client.
func newGitHubClient(g GitHubConfig, url, version string, logger *slog.Logger) (gitHubAPI, string, error) {
	var roots *x509.CertPool
	var caCerts string
	if g.CAFile != "" {
		raw, err := os.ReadFile(g.CAFile)
		if err != nil {
			return nil, "", fileError("github "+g.Name+" caFile", err)
		}
		if roots, err = x509.SystemCertPool(); err != nil {
			roots = x509.NewCertPool()
		}
		if !roots.AppendCertsFromPEM(raw) {
			return nil, "", fmt.Errorf("github %s caFile holds no certificates", g.Name)
		}
		caCerts = string(raw)
	}
	// The worker's calls are bounded to gitHubCallTimeout; the session's
	// long poll needs the SDK's longer default per attempt.
	calls, err := newScalesetClient(g, url, version, logger, scaleset.HTTPClientConfig{RootCAs: roots, Timeout: gitHubCallTimeout})
	if err != nil {
		return nil, "", err
	}
	sessions, err := newScalesetClient(g, url, version, logger, scaleset.HTTPClientConfig{RootCAs: roots})
	if err != nil {
		return nil, "", err
	}
	return scalesetClient{Client: calls, sessions: sessions}, caCerts, nil
}

func newScalesetClient(g GitHubConfig, url, version string, logger *slog.Logger, httpCfg scaleset.HTTPClientConfig) (*scaleset.Client, error) {
	opts := []scaleset.HTTPOption{scaleset.WithLogger(logger), scaleset.WithHTTPClient(observedHTTPClient{scaleset.NewHTTPClient(httpCfg)})}
	info := systemInfo(version, 0)
	if g.App != nil {
		key, err := os.ReadFile(g.App.PrivateKeyFile)
		if err != nil {
			return nil, fileError("github "+g.Name+" app.privateKeyFile", err)
		}
		client, err := scaleset.NewClientWithGitHubApp(scaleset.ClientWithGitHubAppConfig{
			GitHubConfigURL: url,
			GitHubAppAuth:   scaleset.GitHubAppAuth{ClientID: g.App.ClientID, InstallationID: g.App.InstallationID, PrivateKey: string(key)},
			SystemInfo:      info,
		}, opts...)
		if err != nil {
			// The error may describe the key; it never holds it.
			return nil, fmt.Errorf("github %s: failed to make an App client: %w", g.Name, err)
		}
		return client, nil
	}
	token, err := os.ReadFile(g.TokenFile)
	if err != nil {
		return nil, fileError("github "+g.Name+" tokenFile", err)
	}
	t := strings.TrimSpace(string(token))
	if t == "" {
		return nil, errors.New("github " + g.Name + " tokenFile is empty")
	}
	client, err := scaleset.NewClientWithPersonalAccessToken(scaleset.NewClientWithPersonalAccessTokenConfig{
		GitHubConfigURL: url, PersonalAccessToken: t, SystemInfo: info,
	}, opts...)
	if err != nil {
		return nil, fmt.Errorf("github %s: failed to make a client: %w", g.Name, err)
	}
	return client, nil
}

// gone reports whether GitHub says a runner doesn't exist.
func gone(err error) bool {
	return errors.Is(err, scaleset.NotFoundError) || errors.Is(err, scaleset.RunnerNotFoundError)
}

func runnerGroupID(ctx context.Context, gh gitHubAPI, name string) (int, error) {
	if name == "" || name == scaleset.DefaultRunnerGroup {
		return 1, nil
	}
	group, err := gh.GetRunnerGroupByName(ctx, name)
	if err != nil {
		return 0, fmt.Errorf("failed to find runner group %s: %w", name, err)
	}
	return group.ID, nil
}
