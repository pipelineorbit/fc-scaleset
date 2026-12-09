package controller

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
)

// runtimeConfig is immutable after publication. Agent handshakes and join
// tokens use the same TLS generation; other readers take a config snapshot.
type runtimeConfig struct {
	config *Config
	tls    *tls.Config
	caDER  []byte
	web    *webRuntime
}

type configReloader struct {
	current      atomic.Pointer[runtimeConfig]
	fingerprints map[string][sha256.Size]byte
	workers      *workerSupervisor
	agents       *agentServer
	scheduler    *scheduler
	resolver     *imageResolver
	ops          *scaleSetOps
	deps         workerDeps
	newGitHub    func(GitHubConfig, string) (gitHubAPI, string, error)
	logger       *slog.Logger
	again        chan struct{}
	// Session creation and password rotation serialize through publication.
	webSessions sync.Mutex
	webAddr     string
}

// credentialFingerprints detects file-content rotation without keeping or
// logging another copy of a secret. Config comparison also detects path and
// App identity changes. All file errors name the field, not its value.
func credentialFingerprints(entries []GitHubConfig) (map[string][sha256.Size]byte, error) {
	out := map[string][sha256.Size]byte{}
	for _, g := range entries {
		h := sha256.New()
		path, field := g.TokenFile, "tokenFile"
		if g.App != nil {
			path, field = g.App.PrivateKeyFile, "app.privateKeyFile"
		}
		for _, file := range []struct{ path, field string }{{path, field}, {g.CAFile, "caFile"}} {
			if file.path == "" {
				continue
			}
			f, err := os.Open(file.path)
			if err != nil {
				return nil, fileError("github "+g.Name+" "+file.field, err)
			}
			_, err = io.Copy(h, f)
			closeErr := f.Close()
			if err := errors.Join(err, closeErr); err != nil {
				return nil, fileError("github "+g.Name+" "+file.field, err)
			}
			_, _ = h.Write([]byte{0})
		}
		out[g.Name] = [sha256.Size]byte(h.Sum(nil))
	}
	return out, nil
}

func restartOnly(old, next *Config) error {
	var changed []string
	for _, f := range []struct {
		name string
		same bool
	}{
		{"agents.listen", old.Agents.Listen == next.Agents.Listen},
		{"agents.url", old.Agents.URL == next.Agents.URL},
		{"stateDir", old.StateDir == next.StateDir},
		{"adding or removing web", (old.Web == nil) == (next.Web == nil)},
		{"web.listen", old.Web == nil || next.Web == nil || old.Web.Listen == next.Web.Listen},
	} {
		if !f.same {
			changed = append(changed, f.name)
		}
	}
	if len(changed) != 0 {
		return fmt.Errorf("%v need a restart; the old configuration is still running", changed)
	}
	return nil
}

// preview applies the exact database rules in a rolled-back transaction.
// The final transaction repeats them after old worker passes have ended.
func (r *configReloader) preview(ctx context.Context, next *Config) ([]db.ScaleSet, error) {
	rollback := errors.New("configuration preview")
	var rows []db.ScaleSet
	err := r.agents.store.Tx(ctx, func(q *db.Queries) error {
		if err := syncScaleSetsTx(ctx, q, next.ScaleSets, next.GitHub, r.agents.store.Now()); err != nil {
			return err
		}
		var err error
		rows, err = q.ListScaleSets(ctx)
		if err != nil {
			return err
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		return nil, err
	}
	return rows, nil
}

func (r *configReloader) apply(ctx context.Context, next *Config) error {
	r.workers.changeMu.Lock()
	defer r.workers.changeMu.Unlock()
	if next == nil {
		return errors.New("the configuration loader returned no configuration")
	}
	current := r.current.Load()
	old := current.config
	if err := restartOnly(old, next); err != nil {
		return err
	}
	web, err := prepareWeb(next.Web)
	if err != nil {
		return err
	}
	if web != nil && web.tls == nil && !webLoopback(r.webAddr) {
		return errors.New("web TLS is required on the listener's bound address")
	}
	rows, err := r.preview(ctx, next)
	if err != nil {
		return err
	}
	fingerprints, err := credentialFingerprints(next.GitHub)
	if err != nil {
		return err
	}
	tlsConf, caDER, err := agentTLS(ctx, r.agents.store, next.Agents, time.Now)
	if err != nil {
		return err
	}
	githubs, previous := map[string]GitHubConfig{}, map[string]GitHubConfig{}
	for _, g := range next.GitHub {
		githubs[g.Name] = g
	}
	for _, g := range old.GitHub {
		previous[g.Name] = g
	}
	replacements := map[string]*worker{}
	updates := map[string]ScaleSetConfig{}
	for _, row := range rows {
		w := r.workers.get(row.Name)
		if row.RemovedAt != nil && w == nil {
			runners, err := r.agents.store.Read.ListRunners(ctx, row.Name)
			if err != nil {
				return err
			}
			if len(runners) == 0 {
				continue
			}
		}
		var cfg ScaleSetConfig
		if err := json.Unmarshal([]byte(row.Config), &cfg); err != nil {
			return err
		}
		g, ok := githubs[cfg.GitHub]
		if !ok {
			// A drained removed worker can be retired without credentials.
			if row.RemovedAt != nil {
				replacements[row.Name] = nil
				continue
			}
			return fmt.Errorf("scale set %s has no github entry", row.Name)
		}
		gh, ca, err := r.newGitHub(g, cfg.URL)
		if err != nil {
			return fmt.Errorf("scale set %s: %w", row.Name, err)
		}
		if w != nil && w.removed == (row.RemovedAt != nil) && len(identityChanges(w.config(), cfg)) == 0 &&
			reflect.DeepEqual(previous[cfg.GitHub], g) && r.fingerprints[cfg.GitHub] == fingerprints[cfg.GitHub] {
			updates[row.Name] = cfg
			continue
		}
		replacement := newWorker(cfg, gh, ca, r.deps)
		replacement.removed = row.RemovedAt != nil
		replacements[row.Name] = replacement
	}
	// No preparation above stops a listener or publishes any config. Stop
	// replacements before taking pass locks: their goroutines need to exit.
	stopped := map[string]*worker{}
	for name := range replacements {
		if w := r.workers.stop(name); w != nil {
			stopped[name] = w
		}
	}
	committed := false
	defer func() {
		if !committed {
			for _, w := range stopped {
				r.workers.start(w)
			}
		}
	}()
	r.scheduler.passMu.Lock()
	defer r.scheduler.passMu.Unlock()
	r.resolver.passMu.Lock()
	defer r.resolver.passMu.Unlock()
	for name := range updates {
		w := r.workers.get(name)
		w.passMu.Lock()
		defer w.passMu.Unlock()
	}
	r.webSessions.Lock()
	defer r.webSessions.Unlock()
	ended := map[string]int64{}
	err = r.agents.store.Tx(ctx, func(q *db.Queries) error {
		clear(ended)
		if err := syncScaleSetsTx(ctx, q, next.ScaleSets, next.GitHub, r.agents.store.Now(), func(scaleSet string, n int64) { ended[scaleSet] += n }); err != nil {
			return err
		}
		if web != nil && current.web.passwordID != web.passwordID {
			if err := q.DeleteSessions(ctx); err != nil {
				return fmt.Errorf("failed to revoke web sessions: %w", err)
			}
		}
		return recordEvent(ctx, q, time.Now(), event{severity: "info", kind: "configuration-reloaded", object: "controller", message: "the whole configuration was reloaded"})
	})
	if err != nil {
		return err
	}
	for name, cfg := range updates {
		r.workers.get(name).updateConfig(cfg)
	}
	r.current.Store(&runtimeConfig{config: next, tls: tlsConf, caDER: caDER, web: web})
	for scaleSet, n := range ended {
		r.deps.metricEvents.runnerEnds(scaleSet, endReconfigured, n)
	}
	r.fingerprints, r.ops.githubs = fingerprints, githubs
	for _, w := range replacements {
		if w != nil {
			r.workers.start(w)
		}
	}
	committed = true
	r.agents.notify.changedAll()
	r.scheduler.wake()
	select {
	case r.again <- struct{}{}:
	default:
	}
	r.logger.Info("the whole controller configuration was reloaded")
	return nil
}

func (r *configReloader) failed(ctx context.Context, err error) {
	r.logger.Error("configuration reload rejected; keeping the old configuration", "error", err)
	if eventErr := r.agents.store.Tx(ctx, func(q *db.Queries) error {
		return recordEvent(ctx, q, time.Now(), event{severity: "error", kind: "configuration-reload-failed", object: "controller", message: err.Error()})
	}); eventErr != nil {
		r.logger.Error("failed to record the rejected reload", "error", eventErr)
	}
}
