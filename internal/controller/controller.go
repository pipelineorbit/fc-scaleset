package controller

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/actions/scaleset"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
	"github.com/pipelineorbit/fc-scaleset/internal/store"
	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
)

// DefaultAdminSocket is where ctl reaches the running controller.
const DefaultAdminSocket = "/run/fc-scaleset-controller/controller.sock"

// requestTimeout bounds handling any agent request but a long poll's wait
// (docs/design/04-agent-protocol.md#limits).
const requestTimeout = 15 * time.Second

// Options are what the controller needs beyond its configuration file.
type Options struct {
	Logger  *slog.Logger
	Version string
	// AdminSocket is DefaultAdminSocket if empty.
	AdminSocket string
	// Reload asks Run to load and apply a fresh, validated configuration.
	// A failed load or apply leaves the previous configuration running.
	Reload     <-chan os.Signal
	LoadConfig func() (*Config, error)

	// Tests replace these: how a scale set's GitHub client is made, how
	// image manifests are fetched, and a hook told the agent API's
	// address once it's listening.
	newGitHub        func(g GitHubConfig, url string) (gitHubAPI, string, error)
	fetch            fetchManifest
	listening        func(agentAPI string)
	webListening     func(address string)
	beforeAdminServe func(*workerSupervisor)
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
	web, err := prepareWeb(cfg.Web)
	if err != nil {
		return err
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
	if err := syncScaleSets(ctx, st, cfg.ScaleSets, cfg.GitHub); err != nil {
		return err
	}

	srv := newAgentServer(st, logger.With("component", "agents"))
	srv.version = opts.Version
	var webEvents *webMetricEvents
	if web != nil {
		webEvents = newWebMetricEvents()
		srv.fleet.metricEvents = webEvents
	}
	sched := newScheduler(srv, cfg.Scheduling.Strategy)
	sched.logger = logger.With("component", "scheduler")
	brk := newBreakers(logger.With("component", "breakers"), time.Now)
	sched.breakers, srv.fleet.breakers = brk, brk
	resolver := &imageResolver{store: st, fetch: opts.fetch, notify: srv.notify, logger: logger.With("component", "images"), now: time.Now}
	runCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
	defer stop()
	workers := newWorkerSupervisor(runCtx)
	defer workers.close()
	owner, _ := os.Hostname()
	reloads := &configReloader{workers: workers, agents: srv, scheduler: sched, resolver: resolver,
		newGitHub: opts.newGitHub, logger: logger, again: make(chan struct{}, 1)}
	reloads.current.Store(&runtimeConfig{config: cfg, tls: tlsConf, caDER: caDER, web: web})
	reloads.fingerprints, err = credentialFingerprints(cfg.GitHub)
	if err != nil {
		return err
	}
	lostAfter := func() time.Duration { return time.Duration(reloads.current.Load().config.ServerLostAfter) }
	serverLost := func(id string) bool { return srv.lost(id, lostAfter()) }
	reloads.deps = workerDeps{
		store: st, jit: srv.jit, notify: srv.notify, logger: logger.With("component", "worker"),
		wakeScheduler: sched.wake, serverLost: serverLost,
		lockServer: func(id string) func() { return srv.lockServers([]string{id}) }, breakers: brk, version: opts.Version, owner: "fc-scaleset@" + owner,
		metricEvents: webEvents,
	}
	githubs := map[string]GitHubConfig{}
	for _, g := range cfg.GitHub {
		githubs[g.Name] = g
	}
	var initial []*worker
	rows, err := st.Read.ListScaleSets(ctx)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.RemovedAt != nil {
			runners, err := st.Read.ListRunners(ctx, row.Name)
			if err != nil {
				return err
			}
			if len(runners) == 0 {
				continue
			}
		}
		var ss ScaleSetConfig
		if err := json.Unmarshal([]byte(row.Config), &ss); err != nil {
			return fmt.Errorf("failed to read scale set %s's stored configuration: %w", row.Name, err)
		}
		gh, caCerts, err := opts.newGitHub(githubs[ss.GitHub], ss.URL)
		if err != nil {
			if row.RemovedAt == nil {
				return fmt.Errorf("scale set %s: %w", ss.Name, err)
			}
			// A broken credential file mustn't close the only way to
			// forget a removed scale set. No cleanup runs until a restart.
			logger.Error("a removed scale set's cleanup is blocked", "scaleSet", ss.Name, "error", err)
			clientErr := err
			if err := st.Tx(ctx, func(q *db.Queries) error {
				runners, err := q.ListRunners(ctx, ss.Name)
				if err != nil {
					return err
				}
				status := workerStatus{LastError: clientErr.Error(), Phases: map[string]int64{}}
				for _, rn := range runners {
					status.Phases[rn.Phase]++
				}
				raw, _ := json.Marshal(status)
				if err := q.SetScaleSetStatus(ctx, db.SetScaleSetStatusParams{Name: ss.Name, Status: string(raw)}); err != nil {
					return err
				}
				return recordEvent(ctx, q, time.Now(), event{severity: "error", kind: "scale-set-cleanup-blocked", object: "scaleset/" + ss.Name, message: clientErr.Error()})
			}); err != nil {
				return err
			}
			continue
		}
		w := newWorker(ss, gh, caCerts, reloads.deps)
		w.removed = row.RemovedAt != nil
		initial = append(initial, w)
	}

	// Who wakes whom.
	wakeWorker := workers.wake
	sched.listening = workers.listening
	sched.placed = wakeWorker
	srv.fleet.wake = func(name string) {
		wakeWorker(name)
		sched.wake()
	}
	srv.reported = sched.wake
	srv.images = sched.imagesFor
	srv.firecracker = func() string { return reloads.current.Load().config.Firecracker.Version }
	sched.strategyNow = func() string { return reloads.current.Load().config.Scheduling.Strategy }
	resolver.rolledOut = func(string) { sched.wake() }

	agentLn, err := net.Listen("tcp", cfg.Agents.Listen)
	if err != nil {
		return fmt.Errorf("failed to listen for agents: %w", err)
	}
	defer agentLn.Close()
	agentHTTP := &http.Server{
		Handler:           srv.handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       requestTimeout,
		// Long enough for a long poll's whole wait.
		WriteTimeout: agentapi.MaxWait + 20*time.Second,
		IdleTimeout:  2 * time.Minute,
		ErrorLog:     log.New(slogWriter{logger.With("component", "agent-api")}, "", 0),
	}
	adminLn, err := listenAdmin(opts.AdminSocket)
	if err != nil {
		return err
	}
	defer adminLn.Close()
	var webLn net.Listener
	var webHTTP *http.Server
	var webData webDataDeps
	if web != nil {
		webLn, err = net.Listen("tcp", cfg.Web.Listen)
		if err != nil {
			return fmt.Errorf("failed to listen for the web UI: %w", err)
		}
		defer webLn.Close()
		reloads.webAddr = webLn.Addr().String()
		if web.tls == nil && !webLoopback(reloads.webAddr) {
			return errors.New("web TLS is required on the listener's bound address")
		}
		if err := st.Tx(ctx, func(q *db.Queries) error { return q.DeleteOtherPasswordSessions(ctx, web.passwordID) }); err != nil {
			return fmt.Errorf("failed to revoke web sessions made with a previous password: %w", err)
		}
		webData = webDataDeps{
			store: st, logger: logger, health: func(id string) string { return srv.health(id, lostAfter()) },
			breakers: brk.list, expiries: func() map[string]time.Time { return webExpiries(reloads.current.Load()) },
			metricEvents: webEvents, latest: srv.latest, serverViews: sched.serverViews, serverTelemetry: srv.webTelemetry,
			pendingReason: sched.reason, sampleRetention: func() time.Duration {
				return time.Duration(reloads.current.Load().config.Retention.Samples)
			},
		}
		webHTTP = newWebServer(reloads, webData)
	}
	ops := &scaleSetOps{workers: workers, agents: srv, githubs: githubs, newGitHub: opts.newGitHub}
	reloads.ops = ops
	adminHTTP := &http.Server{Handler: adminHandler(adminDeps{
		store: st, caDER: caDER, caNow: func() []byte { return reloads.current.Load().caDER }, logger: logger,
		health:    func(id string) string { return srv.health(id, lostAfter()) },
		breakers:  brk.list,
		agents:    srv,
		scaleSets: ops,
		paused: func(ctx context.Context, name string) {
			if w := workers.get(name); w != nil {
				if err := w.syncPaused(ctx); err != nil {
					logger.Error("failed to apply a scale set's pause", "scaleSet", name, "error", err)
				}
			}
		},
		changed: func() {
			sched.wake()
			workers.wakeAll()
		},
	}), ReadHeaderTimeout: 10 * time.Second}

	// No admin request may remove a set between its initial worker being
	// prepared and published.
	workers.startInitial(initial)
	var wg sync.WaitGroup
	errs := make(chan error, 3)
	if webHTTP != nil {
		wg.Go(func() {
			if err := webHTTP.Serve(webListener{Listener: webLn, reloads: reloads}); !errors.Is(err, http.ErrServerClosed) {
				errs <- fmt.Errorf("the web listener stopped: %w", err)
			}
		})
		wg.Go(func() {
			pruneWebSessions(runCtx, st, func(err error) { logger.Error("failed to prune expired web sessions", "error", err) })
		})
		wg.Go(func() { runWebSamples(runCtx, webData) })
		logger.Info("the web listener is running", "address", reloads.webAddr)
		if opts.webListening != nil {
			opts.webListening(reloads.webAddr)
		}
	}
	wg.Go(func() {
		dynamicTLS := &tls.Config{MinVersion: tls.VersionTLS13, GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			return reloads.current.Load().tls, nil
		}}
		if err := agentHTTP.Serve(tls.NewListener(agentLn, dynamicTLS)); !errors.Is(err, http.ErrServerClosed) {
			errs <- fmt.Errorf("the agent API stopped: %w", err)
		}
	})
	wg.Go(func() {
		if opts.beforeAdminServe != nil {
			opts.beforeAdminServe(workers)
		}
		if err := adminHTTP.Serve(adminLn); !errors.Is(err, http.ErrServerClosed) {
			errs <- fmt.Errorf("the admin socket stopped: %w", err)
		}
	})
	wg.Go(func() { sched.run(runCtx) })
	leases := &leaseWatch{store: st, srv: srv, afterNow: lostAfter, logger: logger.With("component", "agents"), wake: workers.wakeAll}
	wg.Go(func() { leases.run(runCtx, 5*time.Second) })
	wg.Go(func() {
		resolver.run(runCtx, func() []ScaleSetConfig { return reloads.current.Load().config.ScaleSets }, reloads.again)
	})
	wg.Go(func() {
		for {
			select {
			case <-runCtx.Done():
				return
			case _, ok := <-opts.Reload:
				if !ok {
					return
				}
				if opts.LoadConfig == nil {
					reloads.failed(runCtx, errors.New("no configuration loader is configured"))
					continue
				}
				next, err := opts.LoadConfig()
				if err == nil {
					err = reloads.apply(runCtx, next)
				}
				if err != nil {
					reloads.failed(runCtx, err)
				}
			}
		}
	})
	logger.Info("the controller is running", "agentAPI", agentLn.Addr().String(), "scaleSets", len(workers.snapshot()), "adminSocket", opts.AdminSocket)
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
	// Connections still open at the deadline are closed, so no handler
	// outlives the store.
	if err := agentHTTP.Shutdown(shutdownCtx); err != nil {
		_ = agentHTTP.Close()
	}
	if err := adminHTTP.Shutdown(shutdownCtx); err != nil {
		_ = adminHTTP.Close()
	}
	if webHTTP != nil {
		if err := webHTTP.Shutdown(shutdownCtx); err != nil {
			_ = webHTTP.Close()
		}
	}
	stop()
	// The admin listener removed its socket when it closed: removing the
	// path again could take a newer controller's.
	wg.Wait()
	return runErr
}

// syncScaleSets writes the configured scale sets to the database, and
// marks the ones that left the configuration removed. A scale set with
// runners keeps its identity and credentials so its worker can drain it.
func syncScaleSets(ctx context.Context, st *store.Store, scaleSets []ScaleSetConfig, githubs []GitHubConfig) error {
	return st.Tx(ctx, func(q *db.Queries) error {
		return syncScaleSetsTx(ctx, q, scaleSets, githubs, st.Now())
	})
}

func syncScaleSetsTx(ctx context.Context, q *db.Queries, scaleSets []ScaleSetConfig, githubs []GitHubConfig, now int64, canceled ...func(string, int64)) error {
	rows, err := q.ListScaleSets(ctx)
	if err != nil {
		return err
	}
	if err := checkRetainedHosts(rows, scaleSets); err != nil {
		return err
	}
	counts, err := q.CountRunnersByPhase(ctx)
	if err != nil {
		return err
	}
	active := map[string]int64{}
	for _, c := range counts {
		active[c.ScaleSet] += c.Runners
	}
	pending, err := q.PendingRunners(ctx)
	if err != nil {
		return err
	}
	stored := map[string]db.ScaleSet{}
	for _, row := range rows {
		stored[row.Name] = row
	}
	configured := map[string]bool{}
	var errs []error
	for _, ss := range scaleSets {
		configured[ss.Name] = true
		if row, ok := stored[ss.Name]; ok && active[ss.Name] > 0 {
			if row.RemovedAt != nil {
				errs = append(errs, fmt.Errorf("scale set %s was removed and still has runners: wait for it to drain before adding it back", ss.Name))
				continue
			}
			var old ScaleSetConfig
			if err := json.Unmarshal([]byte(row.Config), &old); err != nil {
				return fmt.Errorf("failed to read scale set %s's stored configuration: %w", ss.Name, err)
			}
			if lt := ss.MaxRunnerLifetime; lt != nil && *lt > 0 {
				runners, err := q.ListRunners(ctx, ss.Name)
				if err != nil {
					return err
				}
				for _, rn := range runners {
					if rn.StartingAt == nil || (rn.Phase != "starting" && rn.Phase != "idle" && rn.Phase != "busy") {
						continue
					}
					rev, err := q.NextRevision(ctx)
					if err != nil {
						return err
					}
					if _, err := q.SetStopAt(ctx, db.SetStopAtParams{
						Name: rn.Name, StopAt: *rn.StartingAt + time.Duration(*lt).Milliseconds(), Revision: rev,
					}); err != nil {
						return err
					}
				}
			}
			if changed := identityChanges(old, ss); len(changed) > 0 {
				errs = append(errs, fmt.Errorf("scale set %s: %s can't change while it has runners (%d): %s, then change it, or add the new one under another name",
					ss.Name, strings.Join(changed, ", "), active[ss.Name], drainAdvice))
				continue
			}
		}
		raw, err := json.Marshal(ss)
		if err != nil {
			return err
		}
		if err := q.UpsertScaleSet(ctx, db.UpsertScaleSetParams{Name: ss.Name, Config: string(raw), Now: now}); err != nil {
			return err
		}
		// A new shape is for new runners. Pending ones haven't started,
		// and one of a shape no server prepares its image for would
		// never be placed: they make way for runners of the new shape.
		var old ScaleSetConfig
		if row, ok := stored[ss.Name]; ok {
			if err := json.Unmarshal([]byte(row.Config), &old); err != nil {
				return err
			}
		}
		for _, rn := range pending {
			if rn.ScaleSet != ss.Name || (sameShape(rn, ss) && maps.Equal(old.ServerLabels, ss.ServerLabels)) {
				continue
			}
			rev, err := q.NextRevision(ctx)
			if err != nil {
				return err
			}
			n, err := q.CancelPendingRunner(ctx, db.CancelPendingRunnerParams{EndReason: endReconfigured, Now: now, Revision: rev, Name: rn.Name})
			if err != nil {
				return err
			}
			for _, record := range canceled {
				record(rn.ScaleSet, n)
			}
		}
	}
	for _, row := range rows {
		if configured[row.Name] {
			continue
		}
		if active[row.Name] > 0 {
			var old ScaleSetConfig
			if err := json.Unmarshal([]byte(row.Config), &old); err != nil {
				return fmt.Errorf("failed to read scale set %s's stored configuration: %w", row.Name, err)
			}
			found := false
			for _, g := range githubs {
				found = found || g.Name == old.GitHub
			}
			if !found {
				errs = append(errs, fmt.Errorf("scale set %s still has runners (%d): add github entry %s back so it can drain, or use ctl scaleset forget %s before removing the entry",
					row.Name, active[row.Name], old.GitHub, row.Name))
				continue
			}
		}
		if _, err := q.MarkScaleSetRemoved(ctx, db.MarkScaleSetRemovedParams{Now: now, Name: row.Name}); err != nil {
			return err
		}
		if active[row.Name] == 0 {
			// No worker is needed for an empty removed set. Don't leave
			// the last listener's counts on display indefinitely.
			if err := q.SetScaleSetStatus(ctx, db.SetScaleSetStatusParams{Name: row.Name, Status: "{}"}); err != nil {
				return err
			}
		}
	}
	return errors.Join(errs...)
}

// drainAdvice is how to empty a scale set: maxRunners can't be 0.
const drainAdvice = "start it with the previous configuration, stop sending it jobs, set minRunners to 0 and idleTimeout above 0, and wait for its runners to finish"

// checkRetainedHosts extends the config's one-host-per-credential rule to
// retained identities, including drained sets that can still be deleted.
func checkRetainedHosts(rows []db.ScaleSet, configured []ScaleSetConfig) error {
	sets := map[string]ScaleSetConfig{}
	for _, row := range rows {
		var ss ScaleSetConfig
		if err := json.Unmarshal([]byte(row.Config), &ss); err != nil {
			return fmt.Errorf("failed to read scale set %s's stored configuration: %w", row.Name, err)
		}
		sets[row.Name] = ss
	}
	for _, ss := range configured {
		sets[ss.Name] = ss
	}
	hosts := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(sets)) {
		ss := sets[name]
		u, err := normalizeGitHubURL(ss.URL)
		if err != nil {
			return fmt.Errorf("scale set %s: url %w", ss.Name, err)
		}
		if other, ok := hosts[ss.GitHub]; ok && other != u.Host {
			return fmt.Errorf("github entry %s serves retained scale sets on %s and %s: use separate entries, or forget removed sets before reusing the entry on another host", ss.GitHub, other, u.Host)
		}
		hosts[ss.GitHub] = u.Host
	}
	return nil
}

func remoteScaleSetKey(ss ScaleSetConfig) (string, error) {
	u, err := normalizeGitHubURL(ss.URL)
	if err != nil {
		return "", err
	}
	group := ss.RunnerGroup
	if group == "" {
		group = scaleset.DefaultRunnerGroup
	}
	return strings.ToLower(u.String() + "|" + group + "|" + ss.GitHubName()), nil
}

// sameShape reports whether a pending runner is what the scale set would
// make now.
func sameShape(rn db.Runner, ss ScaleSetConfig) bool {
	return rn.Image == ss.Image && rn.VCPUs == int64(ss.VCPUs) && rn.MemoryMiB == int64(ss.MemoryMiB) &&
		rn.DiskGiB == int64(ss.DiskGiB) && rn.BootArgs == ss.BootArgs
}

// identityChanges lists what changed of a scale set's identity on GitHub,
// which its runners' registrations belong to.
func identityChanges(old, cur ScaleSetConfig) []string {
	var changed []string
	group := func(g string) string {
		if g == "" {
			return scaleset.DefaultRunnerGroup
		}
		return g
	}
	if old.URL != cur.URL {
		changed = append(changed, "url")
	}
	if old.GitHub != cur.GitHub {
		changed = append(changed, "github")
	}
	if group(old.RunnerGroup) != group(cur.RunnerGroup) {
		changed = append(changed, "runnerGroup")
	}
	if old.GitHubName() != cur.GitHubName() {
		changed = append(changed, "scaleSetName")
	}
	return changed
}

// withRequestTimeout gives every agent request the protocol's 15 seconds
// of handling, not counting a long poll's wait, and answers 503
// unavailable after that. The answer is buffered and sent once the
// handler returns, so a handler that waits on a lock past its context, or
// a slow reader, can't hold a request longer.
func withRequestTimeout(h http.Handler, timeout time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		budget := timeout
		if r.URL.Path == agentapi.PathAssignments {
			if wait, err := time.ParseDuration(r.URL.Query().Get("wait")); err == nil && wait > 0 {
				budget += min(wait, agentapi.MaxWait)
			}
		}
		ctx, cancel := context.WithTimeout(r.Context(), budget)
		defer cancel()
		buf := &bufferedResponse{header: http.Header{}}
		done := make(chan any, 1)
		go func() {
			defer func() { done <- recover() }()
			h.ServeHTTP(buf, r.WithContext(ctx))
		}()
		select {
		case p := <-done:
			if p != nil {
				panic(p)
			}
			buf.writeTo(w)
		case <-ctx.Done():
			// The handler goes on alone; what it writes is dropped.
			agentapi.WriteError(w, http.StatusServiceUnavailable, agentapi.CodeUnavailable, "the request took too long", 5*time.Second)
		}
	})
}

// bufferedResponse holds an answer until it's sent whole.
type bufferedResponse struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (b *bufferedResponse) Header() http.Header { return b.header }

func (b *bufferedResponse) WriteHeader(status int) {
	if b.status == 0 {
		b.status = status
	}
}

func (b *bufferedResponse) Write(p []byte) (int, error) {
	b.WriteHeader(http.StatusOK)
	return b.body.Write(p)
}

func (b *bufferedResponse) writeTo(w http.ResponseWriter) {
	maps.Copy(w.Header(), b.header)
	b.WriteHeader(http.StatusOK)
	w.WriteHeader(b.status)
	_, _ = w.Write(b.body.Bytes())
}

// slogWriter sends the HTTP server's own messages, mostly TLS handshake
// failures, to the log at debug level.
type slogWriter struct{ logger *slog.Logger }

func (s slogWriter) Write(p []byte) (int, error) {
	s.logger.Debug(string(p))
	return len(p), nil
}
