package controller

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
	"github.com/pipelineorbit/fc-scaleset/internal/store"
	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
)

// DefaultAdminSocket is where ctl reaches the running controller.
const DefaultAdminSocket = "/run/fc-scaleset/controller.sock"

// requestTimeout bounds handling any agent request but a long poll's wait
// (docs/design/04-agent-protocol.md#limits).
const requestTimeout = 15 * time.Second

// Options are what the controller needs beyond its configuration file.
type Options struct {
	Logger  *slog.Logger
	Version string
	// AdminSocket is DefaultAdminSocket if empty.
	AdminSocket string

	// Tests replace these: how a scale set's GitHub client is made, how
	// image manifests are fetched, and a hook told the agent API's
	// address once it's listening.
	newGitHub func(g GitHubConfig, url string) (gitHubAPI, string, error)
	fetch     fetchManifest
	listening func(agentAPI string)
}

// Run runs the controller until ctx ends: the agent API, the fleet and
// scheduler, a worker per scale set, the image resolver, and the admin
// socket.
func Run(ctx context.Context, cfg *Config, opts Options) error {
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if opts.AdminSocket == "" {
		opts.AdminSocket = DefaultAdminSocket
	}
	if opts.newGitHub == nil {
		opts.newGitHub = func(g GitHubConfig, url string) (gitHubAPI, string, error) {
			return newGitHubClient(g, url, opts.Version, logger.With("github", g.Name))
		}
	}
	if opts.fetch == nil {
		opts.fetch = remoteManifest
	}

	st, err := store.Open(ctx, cfg.StateDir, store.Options{Logger: logger})
	if err != nil {
		return err
	}
	defer st.Close()
	if err := ensureRevision(ctx, st); err != nil {
		return err
	}
	tlsConf, caDER, err := agentTLS(ctx, st, cfg.Agents, time.Now)
	if err != nil {
		return err
	}
	if err := syncScaleSets(ctx, st, cfg.ScaleSets); err != nil {
		return err
	}

	srv := newAgentServer(st, logger.With("component", "agents"))
	sched := newScheduler(srv, cfg.Scheduling.Strategy)
	sched.logger = logger.With("component", "scheduler")
	resolver := &imageResolver{store: st, fetch: opts.fetch, notify: srv.notify, logger: logger.With("component", "images"), now: time.Now}
	workers := map[string]*worker{}
	owner, _ := os.Hostname()
	githubs := map[string]GitHubConfig{}
	for _, g := range cfg.GitHub {
		githubs[g.Name] = g
	}
	for _, ss := range cfg.ScaleSets {
		gh, caCerts, err := opts.newGitHub(githubs[ss.GitHub], ss.URL)
		if err != nil {
			return fmt.Errorf("scale set %s: %w", ss.Name, err)
		}
		workers[ss.Name] = newWorker(ss, gh, caCerts, workerDeps{
			store: st, jit: srv.jit, notify: srv.notify, logger: logger.With("component", "worker"),
			wakeScheduler: sched.wake, version: opts.Version, owner: "fc-scaleset@" + owner,
		})
	}

	// Who wakes whom.
	wakeWorker := func(name string) {
		if w := workers[name]; w != nil {
			w.wake()
		}
	}
	sched.listening = func(name string) bool { w := workers[name]; return w != nil && w.listening() }
	sched.placed = wakeWorker
	srv.fleet.wake = func(name string) {
		wakeWorker(name)
		sched.wake()
	}
	srv.reported = sched.wake
	srv.images = sched.imagesFor
	srv.firecracker = func() string { return cfg.Firecracker.Version }
	resolver.rolledOut = func(string) { sched.wake() }

	agentLn, err := net.Listen("tcp", cfg.Agents.Listen)
	if err != nil {
		return fmt.Errorf("failed to listen for agents: %w", err)
	}
	agentHTTP := &http.Server{
		Handler:           withRequestTimeout(srv.handler()),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       requestTimeout,
		// Long enough for a long poll's whole wait.
		WriteTimeout: agentapi.MaxWait + 20*time.Second,
		IdleTimeout:  2 * time.Minute,
		ErrorLog:     log.New(slogWriter{logger.With("component", "agent-api")}, "", 0),
	}
	adminLn, err := listenAdmin(opts.AdminSocket)
	if err != nil {
		agentLn.Close()
		return err
	}
	adminHTTP := &http.Server{Handler: adminHandler(st, caDER, logger), ReadHeaderTimeout: 10 * time.Second}

	runCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
	defer stop()
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	wg.Go(func() {
		if err := agentHTTP.Serve(tls.NewListener(agentLn, tlsConf)); !errors.Is(err, http.ErrServerClosed) {
			errs <- fmt.Errorf("the agent API stopped: %w", err)
		}
	})
	wg.Go(func() {
		if err := adminHTTP.Serve(adminLn); !errors.Is(err, http.ErrServerClosed) {
			errs <- fmt.Errorf("the admin socket stopped: %w", err)
		}
	})
	wg.Go(func() { sched.run(runCtx) })
	wg.Go(func() {
		resolver.run(runCtx, func() []ScaleSetConfig { return cfg.ScaleSets }, nil)
	})
	for _, w := range workers {
		wg.Go(func() { w.run(runCtx) })
	}
	logger.Info("the controller is running", "agentAPI", agentLn.Addr().String(), "scaleSets", len(workers), "adminSocket", opts.AdminSocket)
	if opts.listening != nil {
		opts.listening(agentLn.Addr().String())
	}

	var runErr error
	select {
	case <-ctx.Done():
	case runErr = <-errs:
	}
	logger.Info("the controller is stopping")
	// Waiting polls answer at once, then the servers stop taking requests,
	// then the loops end.
	srv.shutdown()
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	_ = agentHTTP.Shutdown(shutdownCtx)
	_ = adminHTTP.Shutdown(shutdownCtx)
	stop()
	wg.Wait()
	_ = os.Remove(opts.AdminSocket)
	return runErr
}

// syncScaleSets writes the configured scale sets to the database, and
// marks the ones that left the configuration removed.
func syncScaleSets(ctx context.Context, st *store.Store, scaleSets []ScaleSetConfig) error {
	rows, err := st.Read.ListScaleSets(ctx)
	if err != nil {
		return err
	}
	configured := map[string]bool{}
	return st.Tx(ctx, func(q *db.Queries) error {
		now := st.Now()
		for _, ss := range scaleSets {
			configured[ss.Name] = true
			raw, err := json.Marshal(ss)
			if err != nil {
				return err
			}
			if err := q.UpsertScaleSet(ctx, db.UpsertScaleSetParams{Name: ss.Name, Config: string(raw), Now: now}); err != nil {
				return err
			}
		}
		for _, row := range rows {
			if !configured[row.Name] {
				if _, err := q.MarkScaleSetRemoved(ctx, db.MarkScaleSetRemovedParams{Now: now, Name: row.Name}); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// withRequestTimeout gives every agent request but a long poll the
// protocol's 15 seconds of handling.
func withRequestTimeout(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != agentapi.PathAssignments {
			ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
			defer cancel()
			r = r.WithContext(ctx)
		}
		h.ServeHTTP(w, r)
	})
}

// slogWriter sends the HTTP server's own messages, mostly TLS handshake
// failures, to the log at debug level.
type slogWriter struct{ logger *slog.Logger }

func (s slogWriter) Write(p []byte) (int, error) {
	s.logger.Debug(string(p))
	return len(p), nil
}
