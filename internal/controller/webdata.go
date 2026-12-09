package controller

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/go-chi/chi/v5"
	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
	"github.com/pipelineorbit/fc-scaleset/internal/controller/webtypes"
	"github.com/pipelineorbit/fc-scaleset/internal/store"
	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
)

type webDataDeps struct {
	store           *store.Store
	logger          *slog.Logger
	health          func(string) string
	breakers        func() []openBreaker
	expiries        func() map[string]time.Time
	serverViews     func(context.Context) ([]*serverView, error)
	pendingReason   func(string) string
	latest          func(string) (latestReport, bool)
	serverTelemetry func(string) webServerTelemetry
	sampleRetention func() time.Duration
	metricEvents    *webMetricEvents
	now             func() time.Time
}

type webServerTelemetry struct {
	agentVersion  string
	clockSkew     *float64
	identityClash bool
}

type WebServer = webtypes.WebServer
type WebScaleSet = webtypes.WebScaleSet
type WebEvent = webtypes.WebEvent

type webFleet struct {
	servers   []WebServer
	details   map[string]webtypes.WebServerDetail
	serverIDs map[string]string
	scaleSets []WebScaleSet
	reload    *WebEvent
}

func (d webDataDeps) time() time.Time {
	if d.now != nil {
		return d.now()
	}
	return time.Now()
}

func mountWebData(r chi.Router, d webDataDeps) {
	cache := newWebStatsCache()
	r.Get("/overview", webGet(d, d.overview))
	r.Get("/servers", webGet(d, d.serversPage))
	r.Get("/servers/{name}", webGet(d, d.serverDetail))
	r.Get("/servers/{name}/samples", webGet(d, d.serverSamples))
	r.Get("/scalesets", webGet(d, d.scaleSetsPage))
	r.Get("/scalesets/{name}", webGet(d, d.scaleSetDetail))
	r.Get("/scalesets/{name}/samples", webGet(d, d.scaleSetSamples))
	r.Get("/runners", webGet(d, d.runnersPage))
	r.Get("/runners/{name}", webGet(d, d.runnerDetail))
	r.Get("/jobs", webGet(d, d.jobsPage))
	r.Get("/events", webGet(d, d.eventsPage))
	r.Get("/stats", webGet(d, func(req *http.Request) (any, error) { return cache.stats(d, req) }))
}

var (
	errWebQuery = errors.New("invalid query parameters")
	errWebBusy  = errors.New("statistics are temporarily unavailable")
)

func webGet(d webDataDeps, read func(*http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if len(r.URL.RawQuery) > 4096 || len(chi.URLParam(r, "name")) > 256 {
			webDataError(w, http.StatusBadRequest, errWebQuery.Error())
			return
		}
		if _, err := url.ParseQuery(r.URL.RawQuery); err != nil {
			webDataError(w, http.StatusBadRequest, errWebQuery.Error())
			return
		}
		v, err := read(r)
		switch {
		case err == nil:
			writeJSON(w, v)
		case errors.Is(err, sql.ErrNoRows):
			webDataError(w, http.StatusNotFound, "not found")
		case errors.Is(err, errWebQuery):
			webDataError(w, http.StatusBadRequest, errWebQuery.Error())
		case errors.Is(err, errWebBusy):
			webDataError(w, http.StatusServiceUnavailable, errWebBusy.Error())
		default:
			if d.logger != nil && r.Context().Err() == nil {
				d.logger.Warn("web data read failed", "route", chi.RouteContext(r.Context()).RoutePattern())
			}
			webDataError(w, http.StatusServiceUnavailable, "data temporarily unavailable")
		}
	}
}

func webDataError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	writeJSON(w, map[string]string{"error": message})
}

// Diagnostics are already bounded on ingestion. Strip recognizable credentials
// before applying the final display length, so truncation can't reveal a token.
var webCredential = regexp.MustCompile(`(?i)` +
	`-----BEGIN [^\r\n]*PRIVATE KEY-----[\s\S]*?(?:-----END [^\r\n]*PRIVATE KEY-----|\z)` +
	`|\b(?:gh[pousr]_[a-z0-9_]+|github_pat_[a-z0-9_]+)` +
	`|\beyJ[a-z0-9_-]+\.[a-z0-9_-]+\.[a-z0-9_-]+` +
	`|\b(?:bearer|basic)\s+[a-z0-9+/_.=-]+` +
	`|\b(?:authorization|password|token|(?:encoded)?jitconfig)\s*["']?\s*[:=]\s*` +
	`(?:(?:bearer|basic)\s+)?(?:"[^"\r\n]*"|'[^'\r\n]*'|[^&\s,;]+)` +
	`|https?://[^/\s@]+@`)

func webText(s string, limit int) string {
	s = agentapi.Sanitize(s, len(s))
	s = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Bidi_Control, r) {
			return -1
		}
		return r
	}, s)
	return agentapi.Sanitize(webCredential.ReplaceAllString(s, "[redacted]"), limit)
}

func webClean(s string) string { return webText(s, agentapi.MaxErrorBytes) }

func webStrings(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		out = append(out, webClean(s))
	}
	return out
}

func webLabels(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[webClean(k)] = webClean(v)
	}
	return out
}

func webLink(raw string) string {
	if len(raw) > 4096 {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") ||
		u.User != nil || u.Opaque != "" {
		return ""
	}
	u.RawQuery, u.Fragment, u.RawFragment, u.ForceQuery = "", "", "", false
	if webCredential.MatchString(u.String()) {
		return ""
	}
	return u.String()
}

func webEvent(e db.Event) WebEvent {
	return WebEvent{ID: e.ID, At: e.At, Severity: e.Severity, Kind: webClean(e.Kind), Object: webClean(e.Object),
		Reason: webClean(e.Reason), Message: webClean(e.Message)}
}

func webFloat(f float64) float64 {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0
	}
	return f
}

func readWebFleet(ctx context.Context, d webDataDeps) (webFleet, error) {
	q := d.store.Read
	out := webFleet{servers: []WebServer{}, details: map[string]webtypes.WebServerDetail{},
		serverIDs: map[string]string{}, scaleSets: []WebScaleSet{}}
	reload, err := q.WebLastReload(ctx)
	if err == nil {
		e := webEvent(reload)
		out.reload = &e
	} else if !errors.Is(err, sql.ErrNoRows) {
		return out, err
	}
	servers, err := webServerViews(ctx, d)
	if err != nil {
		return out, err
	}
	names := make(map[string]string, len(servers))
	for _, s := range servers {
		names[s.ID] = s.Name
	}
	serverBreakers := map[string][]webtypes.WebBreaker{}
	setBreakers := map[string][]webtypes.WebBreaker{}
	open := map[string]map[string]bool{}
	if d.breakers != nil {
		for _, b := range d.breakers() {
			name, ok := names[b.ServerID]
			if !ok {
				continue
			}
			bp := webtypes.WebBreaker{Server: name, ScaleSet: b.ScaleSet, Since: b.Since.UnixMilli(),
				WaitSeconds: int64(b.Wait.Seconds()), LastFailure: webClean(b.LastFailure), Trial: b.Trial}
			if b.ScaleSet == "" {
				serverBreakers[b.ServerID] = append(serverBreakers[b.ServerID], bp)
			} else {
				setBreakers[b.ScaleSet] = append(setBreakers[b.ScaleSet], bp)
				if open[b.ScaleSet] == nil {
					open[b.ScaleSet] = map[string]bool{}
				}
				open[b.ScaleSet][b.ServerID] = true
			}
		}
	}
	for _, s := range servers {
		p := d.projectServer(s, append([]webtypes.WebBreaker{}, serverBreakers[s.ID]...))
		out.serverIDs[p.Name] = s.ID
		out.servers = append(out.servers, p.WebServer)
		out.details[p.Name] = p
	}
	sets, err := q.ListScaleSets(ctx)
	if err != nil {
		return out, err
	}
	counts, err := q.CountRunnersByPhase(ctx)
	if err != nil {
		return out, err
	}
	phases := map[string]map[string]int64{}
	for _, p := range counts {
		if phases[p.ScaleSet] == nil {
			phases[p.ScaleSet] = map[string]int64{}
		}
		phases[p.ScaleSet][p.Phase] = p.Runners
	}
	for _, s := range sets {
		p := projectWebScaleSet(s, phases[s.Name], servers, open[s.Name], append([]webtypes.WebBreaker{}, setBreakers[s.Name]...))
		out.scaleSets = append(out.scaleSets, p)
	}
	return out, nil
}

func webServerViews(ctx context.Context, d webDataDeps) ([]*serverView, error) {
	if d.serverViews != nil {
		return d.serverViews(ctx)
	}
	q := d.store.Read
	rows, err := q.ListServers(ctx)
	if err != nil {
		return nil, err
	}
	alloc, err := q.ServerAllocations(ctx)
	if err != nil {
		return nil, err
	}
	byServer := map[string]db.ServerAllocationsRow{}
	for _, a := range alloc {
		if a.ServerID != nil {
			byServer[*a.ServerID] = a
		}
	}
	out := make([]*serverView, 0, len(rows))
	for _, s := range rows {
		a := byServer[s.ID]
		v := &serverView{Server: s, labels: labelsOf(s.Labels), ready: map[string]bool{},
			vcpus: int(a.VCPUs), memoryMiB: int(a.MemoryMiB) + int(a.MicroVMs)*vmOverheadMiB,
			diskGiB: int(a.DiskGiB), microVMs: int(a.MicroVMs), launching: int(a.Launching)}
		var checks []agentapi.Check
		var images []agentapi.ImageStatus
		var facts serverFacts
		_ = json.Unmarshal([]byte(s.Facts), &facts)
		_ = json.Unmarshal([]byte(s.Checks), &checks)
		_ = json.Unmarshal([]byte(s.Images), &images)
		_ = json.Unmarshal([]byte(s.Capacity), &v.capacity)
		_ = json.Unmarshal([]byte(s.Dedicated), &v.dedicated)
		v.setImages(images)
		if (d.health != nil && d.health(s.ID) != healthReady) || s.LastSeenAt == 0 ||
			d.time().Sub(time.UnixMilli(s.LastSeenAt)) > readyWithin ||
			slices.ContainsFunc(checks, func(c agentapi.Check) bool { return !c.OK }) {
			v.notReady = healthNotReady
		}
		if s.Cordoned != 0 || s.Draining != 0 || (s.LastSeenAt != 0 && facts.Usage.DiskFreeGiB < lowDiskGiB) {
			v.excluded = "not accepting runners"
		}
		out = append(out, v)
	}
	return out, nil
}

func (d webDataDeps) projectServer(s *serverView, breakers []webtypes.WebBreaker) webtypes.WebServerDetail {
	var facts serverFacts
	var capacity agentapi.Allocatable
	var checks []agentapi.Check
	var images []agentapi.ImageStatus
	_ = json.Unmarshal([]byte(s.Facts), &facts)
	_ = json.Unmarshal([]byte(s.Capacity), &capacity)
	_ = json.Unmarshal([]byte(s.Checks), &checks)
	_ = json.Unmarshal([]byte(s.Images), &images)
	last := s.LastSeenAt
	if d.latest != nil {
		if report, ok := d.latest(s.ID); ok {
			h := report.host
			facts = serverFacts{OS: h.OS, Kernel: h.Kernel, CPUs: h.CPUs, MemoryMiB: h.MemoryMiB,
				Network: h.Network, Firecracker: h.Firecracker, Usage: h.Usage}
			capacity, checks, images, last = h.Allocatable, h.Checks, report.images, report.at.UnixMilli()
		}
	}
	status := healthReady
	if d.health != nil {
		status = d.health(s.ID)
	}
	if s.notReady != "" && status != healthLost {
		status = healthNotReady
	}
	ready := status == healthReady
	switch {
	case s.Draining != 0:
		status = "draining"
	case s.Cordoned != 0:
		status = "cordoned"
	}
	var t webServerTelemetry
	if d.serverTelemetry != nil {
		t = d.serverTelemetry(s.ID)
	}
	p := webtypes.WebServerDetail{WebServer: WebServer{Name: s.Name, Status: status, Ready: ready, LastReport: last,
		Labels: webLabels(s.labels), Dedicated: webStrings(s.dedicated), Breakers: breakers,
		AgentVersion: webClean(t.agentVersion), Firecracker: webClean(facts.Firecracker.Version),
		ClockSkew: t.clockSkew, IdentityClash: t.identityClash,
		Capacity: webtypes.WebCapacity(capacity),
		Allocated: webtypes.WebCapacity{VCPUs: s.vcpus, MemoryMiB: s.memoryMiB, DiskGiB: s.diskGiB,
			MicroVMs: s.microVMs, ParallelLaunches: s.launching},
		Usage: webtypes.WebServerSample{At: last, CPUPercent: webFloat(facts.Usage.CPUPercent),
			MemoryUsedMiB: int64(facts.Usage.MemoryUsedMiB), DiskFreeGiB: int64(facts.Usage.DiskFreeGiB),
			Load1: webFloat(facts.Usage.Load1), MicroVMs: int64(s.microVMs)},
	}, OS: webClean(facts.OS), Kernel: webClean(facts.Kernel), CPUs: facts.CPUs, MemoryMiB: facts.MemoryMiB,
		DNS: webStrings(facts.Network.DNS), Allow: webStrings(facts.Network.Allow),
		Checks: []webtypes.WebCheck{}, Images: []webtypes.WebImage{}}
	for _, c := range checks {
		p.Checks = append(p.Checks, webtypes.WebCheck{Name: webClean(c.Name), OK: c.OK, Message: webClean(c.Message)})
	}
	for _, i := range images {
		p.Images = append(p.Images, webtypes.WebImage{Digest: webClean(i.Digest), DiskGiB: i.DiskGiB,
			State: webClean(i.State), Error: webClean(i.Error)})
	}
	return p
}

func projectWebScaleSet(s db.ScaleSet, phases map[string]int64, servers []*serverView,
	open map[string]bool, breakers []webtypes.WebBreaker) WebScaleSet {
	var cfg ScaleSetConfig
	var status workerStatus
	var rejected rejection
	var metadata imageMetadata
	_ = json.Unmarshal([]byte(s.Config), &cfg)
	_ = json.Unmarshal([]byte(s.Status), &status)
	_ = json.Unmarshal([]byte(s.RejectedDigest), &rejected)
	_ = json.Unmarshal([]byte(s.ImageMetadata), &metadata)
	shape := webtypes.WebScaleSetConfig{GitHub: webClean(cfg.GitHub), ScaleSetName: webClean(cfg.GitHubName()),
		URL: webLink(cfg.URL), RunnerGroup: webClean(cfg.RunnerGroup), Labels: webStrings(cfg.Labels),
		MinRunners: cfg.MinRunners, MaxRunners: cfg.MaxRunners, ServerLabels: webLabels(cfg.ServerLabels),
		Image: webClean(cfg.Image), VCPUs: cfg.VCPUs, MemoryMiB: cfg.MemoryMiB, DiskGiB: cfg.DiskGiB}
	if cfg.IdleTimeout != nil {
		shape.IdleTimeout = time.Duration(*cfg.IdleTimeout).String()
	}
	if cfg.MaxRunnerLifetime != nil {
		shape.Lifetime = time.Duration(*cfg.MaxRunnerLifetime).String()
	}
	for _, k := range []string{"pending", "registering", "starting", "idle", "busy", "stopping"} {
		if phases == nil {
			phases = map[string]int64{}
		}
		phases[k] = phases[k]
	}
	held := heldBy(scaleSetView{name: s.Name, config: cfg}, servers, open)
	listening := status.Listening && s.Paused == 0 && s.RemovedAt == nil
	state := "backing off"
	switch {
	case s.RemovedAt != nil:
		state = "draining"
	case s.Paused != 0:
		state = "paused"
	case held:
		state = "held"
	case listening:
		state = "listening"
	}
	out := WebScaleSet{Name: s.Name, Config: shape, State: state, Listening: listening, ListenerError: webClean(status.Listener),
		LastError: webClean(status.LastError), GitHubID: s.GitHubID, LabelsOnGitHub: webStrings(status.LabelsOnGitHub),
		Desired: status.Desired, AssignedJobs: status.Assigned, Phases: phases, ImageDigest: webClean(s.ImageDigest),
		ImageSource: webLink(metadata.Source), ImageVersion: webClean(metadata.Version),
		ImageReference: webClean(currentRef(s, repositoryOf(cfg.Image))), RejectedDigest: webClean(rejected.Digest),
		RejectedReason: webClean(rejected.Reason), Breakers: breakers, Held: held}
	if s := status.GitHubStatistics; s != nil {
		out.GitHubStatistics = &webtypes.WebGitHubStatistics{
			TotalAvailableJobs: s.TotalAvailableJobs, TotalAcquiredJobs: s.TotalAcquiredJobs,
			TotalAssignedJobs: s.TotalAssignedJobs, TotalRunningJobs: s.TotalRunningJobs,
			TotalRegisteredRunners: s.TotalRegisteredRunners, TotalBusyRunners: s.TotalBusyRunners,
			TotalIdleRunners: s.TotalIdleRunners,
		}
	}
	for _, server := range servers {
		if server.fits(cfg) && server.Draining == 0 {
			out.RolloutTotal++
			if s.ImageDigest != "" && server.notReady == "" && server.ready[imageKey(s.ImageDigest, cfg.DiskGiB)] {
				out.RolloutReady++
			}
		}
	}
	return out
}

func webRange(r *http.Request, fallback string) (time.Duration, error) {
	s := r.URL.Query().Get("range")
	if s == "" {
		s = fallback
	}
	switch s {
	case "1h":
		return time.Hour, nil
	case "6h":
		return 6 * time.Hour, nil
	case "24h":
		return 24 * time.Hour, nil
	case "7d":
		return 7 * 24 * time.Hour, nil
	case "30d":
		return 30 * 24 * time.Hour, nil
	default:
		return 0, errWebQuery
	}
}

func webState(value string, allowed ...string) bool {
	return value == "" || slices.Contains(allowed, value)
}

func webValidFilter(value string) bool {
	return len(value) <= 256 && !strings.ContainsAny(value, "\r\n\x00")
}
