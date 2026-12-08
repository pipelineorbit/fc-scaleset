package agent

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
	"github.com/pipelineorbit/fc-scaleset/internal/pki"
)

type testAgent struct {
	*Agent
	sleeps []time.Duration
}

// newTestAgent returns an agent for the fake controller, with its own state
// directory and join token file. It sleeps without waiting.
func newTestAgent(t *testing.T, f *fakeController, name string) *testAgent {
	t.Helper()
	dir := t.TempDir()
	cfg := DefaultConfig()
	cfg.Controller = f.srv.URL
	cfg.Name = name
	cfg.StateDir = filepath.Join(dir, "state")
	cfg.JoinTokenFile = filepath.Join(dir, "join-token")
	require.NoError(t, cfg.Validate())
	ta := &testAgent{Agent: New(&cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), "0.1.0-test", nil)}
	ta.jitter = func() float64 { return 0 }
	ta.sleep = func(ctx context.Context, d time.Duration) error {
		ta.sleeps = append(ta.sleeps, d)
		return ctx.Err()
	}
	return ta
}

func (ta *testAgent) writeJoinToken(t *testing.T, tok agentapi.JoinToken) {
	t.Helper()
	require.NoError(t, os.WriteFile(ta.cfg.JoinTokenFile, []byte(tok.String()+"\n"), 0o600))
}

func (ta *testAgent) agentDir() string { return filepath.Join(ta.cfg.StateDir, agentDirName) }

func mode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	return info.Mode().Perm()
}

func TestJoinThenConnect(t *testing.T) {
	f := newFakeController(t)
	a := newTestAgent(t, f, "fsn1-04")
	a.writeJoinToken(t, f.newJoinToken(1, map[string]string{"pool": "large"}))
	ctx := context.Background()

	id, err := a.Join(ctx)
	require.NoError(t, err)
	assert.Equal(t, "srv-fsn1-04", id.ServerID)
	assert.Equal(t, map[string]string{"pool": "large"}, id.Labels)
	assert.Equal(t, f.ca.Cert.Raw, id.CA, "the agent keeps trusting the join token's CA")
	assert.Equal(t, agentapi.HashServerToken(id.ServerToken), f.server("fsn1-04").tokenHash, "the controller has only the token's hash")
	assert.NoFileExists(t, a.cfg.JoinTokenFile, "the join token is deleted once it's used")
	assert.Equal(t, os.FileMode(0o700), mode(t, a.agentDir()))
	assert.Equal(t, os.FileMode(0o600), mode(t, filepath.Join(a.agentDir(), identityFileName)))

	s, err := a.Connect(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, int64(1), s.Run.Number)
	assert.Equal(t, "c1", s.Controller)
	assert.Equal(t, 10*time.Second, s.ReportInterval)
	assert.Equal(t, 40*time.Second, s.LeaseDuration)
	assert.Equal(t, s.Run, *f.server("fsn1-04").run)

	// The next start joins no more, and is a newer run.
	again := newTestAgent(t, f, "fsn1-04")
	again.cfg.StateDir = a.cfg.StateDir
	id2, err := again.Join(ctx)
	require.NoError(t, err)
	assert.Equal(t, id, id2)
	s2, err := again.Connect(ctx, id2)
	require.NoError(t, err)
	assert.Equal(t, int64(2), s2.Run.Number)
	assert.NotEqual(t, s.Run.ID, s2.Run.ID)
	assert.Equal(t, 1, f.joins)

	// The older run can't take over again.
	_, _, err = s.Client.Connect(ctx, agentapi.ConnectRequest{})
	assert.True(t, agentapi.Fatal(err), "%v", err)
}

func TestJoinRetriesALostAnswer(t *testing.T) {
	f := newFakeController(t)
	a := newTestAgent(t, f, "a1")
	a.writeJoinToken(t, f.newJoinToken(1, nil))
	f.loseAnswers = 2

	id, err := a.Join(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "srv-a1", id.ServerID, "the same server back, though the join token's only use is taken")
	assert.Equal(t, 3, f.joins)
	assert.Equal(t, []time.Duration{time.Second, 2 * time.Second}, a.sleeps)
}

func TestJoinRetriesAnAnswerWithoutAServerID(t *testing.T) {
	f := newFakeController(t)
	a := newTestAgent(t, f, "a1")
	a.writeJoinToken(t, f.newJoinToken(1, nil))
	f.emptyAnswers = 1
	id, err := a.Join(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "srv-a1", id.ServerID)
	assert.Equal(t, []time.Duration{time.Second}, a.sleeps)
}

func TestConnectRetriesAnEmptyAnswer(t *testing.T) {
	f := newFakeController(t)
	a := newTestAgent(t, f, "a1")
	a.writeJoinToken(t, f.newJoinToken(1, nil))
	id, err := a.Join(context.Background())
	require.NoError(t, err)
	f.emptyAnswers = 1
	s, err := a.Connect(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, "c1", s.Controller)
	assert.Equal(t, int64(1), s.Run.Number, "the retry is the same run")
	assert.Equal(t, []time.Duration{time.Second}, a.sleeps)
}

func TestConnectStopsAtTheWrongCertificate(t *testing.T) {
	f := newFakeController(t)
	a := newTestAgent(t, f, "a1")
	a.writeJoinToken(t, f.newJoinToken(1, nil))
	id, err := a.Join(context.Background())
	require.NoError(t, err)
	// The controller was set up again with a new CA.
	other, err := pki.NewCA("another controller", time.Now(), time.Hour)
	require.NoError(t, err)
	id.CA = other.Cert.Raw
	_, err = a.Connect(context.Background(), id)
	assert.ErrorContains(t, err, "certificate")
	assert.Empty(t, a.sleeps, "not retried")
}

func TestStateDirectoriesAreCreated(t *testing.T) {
	old := syscall.Umask(0o077)
	defer syscall.Umask(old)
	base := t.TempDir()
	dir := filepath.Join(base, "a", "b", "c")
	require.NoError(t, mkdirAllSynced(dir, 0o700))
	assert.Equal(t, os.FileMode(0o700), mode(t, dir))
	assert.Equal(t, os.FileMode(0o755), mode(t, filepath.Join(base, "a")))
	require.NoError(t, mkdirAllSynced(dir, 0o700), "again is fine")
	file := filepath.Join(base, "file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	assert.ErrorContains(t, mkdirAllSynced(filepath.Join(file, "x"), 0o700), "isn't a directory")
}

func TestJoinResumesAfterACrash(t *testing.T) {
	f := newFakeController(t)
	tok := f.newJoinToken(1, nil)
	a := newTestAgent(t, f, "a1")
	a.writeJoinToken(t, tok)

	// The answer is lost, and the agent stops before it can retry.
	f.loseAnswers = 1
	ctx, cancel := context.WithCancel(context.Background())
	a.sleep = func(context.Context, time.Duration) error { cancel(); return context.Canceled }
	_, err := a.Join(ctx)
	require.ErrorIs(t, err, context.Canceled)
	assert.FileExists(t, a.cfg.JoinTokenFile)

	restarted := newTestAgent(t, f, "a1")
	restarted.cfg.StateDir, restarted.cfg.JoinTokenFile = a.cfg.StateDir, a.cfg.JoinTokenFile
	id, err := restarted.Join(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "srv-a1", id.ServerID)
}

func TestANewJoinTokenGetsANewServerToken(t *testing.T) {
	f := newFakeController(t)
	a := newTestAgent(t, f, "a1")
	old := f.newJoinToken(0, nil)
	a.writeJoinToken(t, old)
	_, err := a.Join(context.Background())
	require.ErrorContains(t, err, "join-token create")
	pending, err := loadIdentity(a.agentDir())
	require.NoError(t, err)
	assert.FileExists(t, a.cfg.JoinTokenFile, "a refused token stays, so the error can be read and fixed")

	a.writeJoinToken(t, f.newJoinToken(1, nil))
	id, err := a.Join(context.Background())
	require.NoError(t, err)
	assert.NotEqual(t, pending.ServerToken, id.ServerToken)
}

func TestJoinErrorsARetryCantFix(t *testing.T) {
	f := newFakeController(t)
	taken := newTestAgent(t, f, "a1")
	taken.writeJoinToken(t, f.newJoinToken(1, nil))
	_, err := taken.Join(context.Background())
	require.NoError(t, err)

	a := newTestAgent(t, f, "a1")
	a.writeJoinToken(t, f.newJoinToken(1, nil))
	_, err = a.Join(context.Background())
	assert.ErrorContains(t, err, `a server named "a1" is already on the controller`)
	assert.True(t, agentapi.HasCode(err, agentapi.CodeNameTaken))

	// A join token with another controller's CA: nothing is sent.
	other, err := pki.NewCA("another controller", time.Now(), time.Hour)
	require.NoError(t, err)
	wrong := f.newJoinToken(1, nil)
	wrong.CA = other.Cert.Raw
	b := newTestAgent(t, f, "b1")
	b.writeJoinToken(t, wrong)
	joins := f.joins
	_, err = b.Join(context.Background())
	assert.ErrorContains(t, err, "certificate")
	assert.Equal(t, joins, f.joins)
	assert.Empty(t, b.sleeps, "not retried")

	c := newTestAgent(t, f, "c1")
	_, err = c.Join(context.Background())
	assert.ErrorContains(t, err, "there's no join token in "+c.cfg.JoinTokenFile)

	require.NoError(t, os.WriteFile(c.cfg.JoinTokenFile, []byte("fcs1.not-a-token\n"), 0o600))
	_, err = c.Join(context.Background())
	assert.ErrorContains(t, err, "not a join token")
	assert.NotContains(t, err.Error(), "not-a-token", "a token never appears in an error")
}

func TestConnectStopsWhenTheServerIsDeleted(t *testing.T) {
	f := newFakeController(t)
	a := newTestAgent(t, f, "a1")
	a.writeJoinToken(t, f.newJoinToken(1, nil))
	id, err := a.Join(context.Background())
	require.NoError(t, err)
	f.servers[id.ServerID].revoked = true

	_, err = a.Connect(context.Background(), id)
	assert.True(t, agentapi.Fatal(err))
	assert.Empty(t, a.sleeps)
}

func TestConnectRetriesWithTheSameRun(t *testing.T) {
	f := newFakeController(t)
	a := newTestAgent(t, f, "a1")
	a.writeJoinToken(t, f.newJoinToken(1, nil))
	id, err := a.Join(context.Background())
	require.NoError(t, err)

	f.loseAnswers = 1
	s, err := a.Connect(context.Background(), id)
	require.NoError(t, err, "the retry is the same run, not one that supersedes itself")
	assert.Equal(t, int64(1), s.Run.Number)
	assert.Equal(t, 2, f.connects)
}

func TestRetryWaits(t *testing.T) {
	a := newTestAgent(t, newFakeController(t), "a1")
	errs := []error{
		&agentapi.Error{Status: 503},
		&agentapi.Error{Status: 429, Code: agentapi.CodeTooManyRequests, RetryAfter: 7 * time.Second},
		&agentapi.Error{Status: 400, Code: agentapi.CodeVersionUnsupported},
		nil,
	}
	err := a.retry(context.Background(), "test", func() error {
		e := errs[0]
		errs = errs[1:]
		if e == nil {
			return nil
		}
		return e
	}, func(error) bool { return false })
	require.NoError(t, err)
	assert.Equal(t, []time.Duration{time.Second, 7 * time.Second, time.Minute}, a.sleeps)
}

func TestOneAgentPerStateDirectory(t *testing.T) {
	a := newTestAgent(t, newFakeController(t), "a1")
	lock, err := a.Lock()
	require.NoError(t, err)
	_, err = a.Lock()
	assert.ErrorContains(t, err, "another agent")
	require.NoError(t, lock.Close())
	lock, err = a.Lock()
	require.NoError(t, err)
	lock.Close()
}

func TestRunNumbers(t *testing.T) {
	dir := t.TempDir()
	for want := int64(1); want <= 3; want++ {
		r, err := nextRun(dir)
		require.NoError(t, err)
		assert.Equal(t, want, r.Number)
		assert.Len(t, r.ID, 8)
	}
	assert.Equal(t, os.FileMode(0o600), mode(t, filepath.Join(dir, runFileName)))

	require.NoError(t, os.WriteFile(filepath.Join(dir, runFileName), []byte("x"), 0o600))
	_, err := nextRun(dir)
	assert.ErrorContains(t, err, "damaged")
}

func TestDamagedIdentity(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, identityFileName), []byte("{"), 0o600))
	_, err := loadIdentity(dir)
	assert.ErrorContains(t, err, "damaged")
}

func TestCAFileWhenTheTokenHasNoCA(t *testing.T) {
	f := newFakeController(t)
	other, err := pki.NewCA("someone else", time.Now(), time.Hour)
	require.NoError(t, err)
	writePEM := func(t *testing.T, data []byte) string {
		path := filepath.Join(t.TempDir(), "ca.pem")
		require.NoError(t, os.WriteFile(path, data, 0o644))
		return path
	}

	t.Run("a matching file", func(t *testing.T) {
		a := newTestAgent(t, f, "with-file")
		a.cfg.CAFile = writePEM(t, f.ca.CertPEM())
		a.writeJoinToken(t, f.newJoinTokenWithCA(nil, 1, nil))
		id, err := a.Join(context.Background())
		require.NoError(t, err)
		assert.Nil(t, id.CA, "nothing to keep: the file is read every time")
		_, err = a.Connect(context.Background(), id)
		require.NoError(t, err, "connecting trusts the file too")
	})
	t.Run("an unrelated file", func(t *testing.T) {
		a := newTestAgent(t, f, "unrelated")
		a.cfg.CAFile = writePEM(t, other.CertPEM())
		a.writeJoinToken(t, f.newJoinTokenWithCA(nil, 1, nil))
		joins := f.joins
		_, err := a.Join(context.Background())
		assert.ErrorContains(t, err, "certificate")
		assert.Equal(t, joins, f.joins, "nothing is sent")
		assert.Empty(t, a.sleeps)
	})
	t.Run("a file that isn't PEM", func(t *testing.T) {
		a := newTestAgent(t, f, "invalid")
		a.cfg.CAFile = writePEM(t, []byte("not a certificate"))
		a.writeJoinToken(t, f.newJoinTokenWithCA(nil, 1, nil))
		_, err := a.Join(context.Background())
		assert.ErrorContains(t, err, "failed to read caFile")
	})
	t.Run("no file: the system's roots", func(t *testing.T) {
		a := newTestAgent(t, f, "system")
		a.writeJoinToken(t, f.newJoinTokenWithCA(nil, 1, nil))
		_, err := a.Join(context.Background())
		assert.ErrorContains(t, err, "certificate")
	})
	t.Run("the token's CA comes first", func(t *testing.T) {
		a := newTestAgent(t, f, "token-first")
		a.cfg.CAFile = writePEM(t, other.CertPEM())
		a.writeJoinToken(t, f.newJoinToken(1, nil))
		id, err := a.Join(context.Background())
		require.NoError(t, err)
		_, err = a.Connect(context.Background(), id)
		require.NoError(t, err)
	})
}

func TestOneAgentPerServerAndNoSingleServiceBesideIt(t *testing.T) {
	old := runDir
	runDir = t.TempDir()
	defer func() { runDir = old }()

	lock, err := lockHost("fcs")
	require.NoError(t, err)
	_, err = lockHost("other")
	assert.ErrorContains(t, err, "another agent is running on this server")
	require.NoError(t, lock.Close())

	// A single service holds its tap lock, under another prefix.
	service, err := flockFile(filepath.Join(runDir, "tap-legacy.lock"))
	require.NoError(t, err)
	_, err = lockHost("fcs")
	assert.ErrorContains(t, err, `tap prefix "legacy" runs on this server`)
	assert.ErrorContains(t, otherTapUsers("fcs"), "legacy")
	require.NoError(t, service.Close())

	lock, err = lockHost("fcs")
	require.NoError(t, err)
	assert.NoError(t, otherTapUsers("fcs"), "its own lock isn't another's")
	require.NoError(t, lock.Close())
}
