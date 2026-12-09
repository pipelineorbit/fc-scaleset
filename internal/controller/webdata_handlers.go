package controller

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
	"github.com/pipelineorbit/fc-scaleset/internal/controller/webtypes"
	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
)

const (
	webDefaultLimit = 50
	webMaxLimit     = 200
	webMaxProblems  = 200
)

type webCursor struct {
	Kind string `json:"k"`
	Name string `json:"n"`
	At   int64  `json:"a,omitempty"`
	ID   int64  `json:"i,omitempty"`
	Job  string `json:"j,omitempty"`
}

func webPagination(r *http.Request, kind string) (int, webCursor, error) {
	values := r.URL.Query()
	n := webDefaultLimit
	if size := values.Get("limit"); size != "" {
		var err error
		if n, err = strconv.Atoi(size); err != nil || n < 1 || n > webMaxLimit {
			return 0, webCursor{}, errWebQuery
		}
	}
	c := webCursor{Kind: kind, At: math.MaxInt64}
	if before := values.Get("before"); before != "" {
		if len(before) > 1024 {
			return 0, c, errWebQuery
		}
		data, err := base64.RawURLEncoding.DecodeString(before)
		c = webCursor{}
		if err != nil || json.Unmarshal(data, &c) != nil || c.Kind != kind || c.Name == "" || !webValidFilter(c.Name) || !webValidFilter(c.Job) {
			return 0, c, errWebQuery
		}
	}
	return n, c, nil
}

func webPage[T any](items []T, n int, next func(T) webCursor) webtypes.WebPage[T] {
	page := webtypes.WebPage[T]{Items: items}
	if len(items) > n {
		data, _ := json.Marshal(next(items[n-1]))
		page.Before = base64.RawURLEncoding.EncodeToString(data)
		page.Items = page.Items[:n]
	}
	return page
}

func (d webDataDeps) serversPage(r *http.Request) (any, error) {
	n, c, err := webPagination(r, "servers")
	if err != nil {
		return nil, err
	}
	f, err := readWebFleet(r.Context(), d)
	if err != nil {
		return nil, err
	}
	start := sortPageStart(f.servers, c.Name, func(s WebServer) string { return s.Name })
	items := f.servers[start:min(len(f.servers), start+n+1)]
	return webPage(items, n, func(s WebServer) webCursor { return webCursor{Kind: c.Kind, Name: s.Name} }), nil
}

func (d webDataDeps) scaleSetsPage(r *http.Request) (any, error) {
	n, c, err := webPagination(r, "scalesets")
	if err != nil {
		return nil, err
	}
	f, err := readWebFleet(r.Context(), d)
	if err != nil {
		return nil, err
	}
	start := sortPageStart(f.scaleSets, c.Name, func(s WebScaleSet) string { return s.Name })
	items := f.scaleSets[start:min(len(f.scaleSets), start+n+1)]
	return webPage(items, n, func(s WebScaleSet) webCursor { return webCursor{Kind: c.Kind, Name: s.Name} }), nil
}

func sortPageStart[T any](items []T, name string, key func(T) string) int {
	i, found := slices.BinarySearchFunc(items, name, func(item T, keyAt string) int {
		return strings.Compare(key(item), keyAt)
	})
	if found {
		i++
	}
	return i
}

func (d webDataDeps) serverDetail(r *http.Request) (any, error) {
	name := chi.URLParam(r, "name")
	n, c, err := webPagination(r, "server-runners:"+name)
	if err != nil {
		return nil, err
	}
	f, err := readWebFleet(r.Context(), d)
	if err != nil {
		return nil, err
	}
	p, ok := f.details[name]
	if !ok {
		return nil, sql.ErrNoRows
	}
	p.Runners, err = d.listRunners(r, n, c, name, true)
	return p, err
}

func (d webDataDeps) scaleSetDetail(r *http.Request) (any, error) {
	name := chi.URLParam(r, "name")
	f, err := readWebFleet(r.Context(), d)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(f.scaleSets, func(s WebScaleSet) bool { return s.Name == name })
	if i < 0 {
		return nil, sql.ErrNoRows
	}
	p := f.scaleSets[i]
	if p.ImageVersion != "" || p.ImageDigest == "" {
		return p, nil
	}
	// Older controllers only recorded the version in the rollout event.
	e, err := d.store.Read.WebLastImageRollout(r.Context(), "scaleset/"+name)
	if err == nil {
		// Match the digest too: a rollout event need not refer to the current image.
		_, v, ok := strings.Cut(e.Message, " rolls out as "+p.ImageDigest+", version ")
		if ok {
			p.ImageVersion = webClean(v)
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return p, nil
}

func (d webDataDeps) serverSamples(r *http.Request) (any, error) {
	rangeOf, err := webRange(r, "24h")
	if err != nil {
		return nil, err
	}
	ctx, q := r.Context(), d.store.Read
	s, err := q.GetServerByName(ctx, chi.URLParam(r, "name"))
	if err != nil {
		return nil, err
	}
	now := d.time()
	rows, err := q.WebServerSampleSeries(ctx, db.WebServerSampleSeriesParams{ServerID: s.ID, FromAt: now.Add(-rangeOf).UnixMilli(),
		ToAt: now.UnixMilli() + 1, BucketMs: webSampleBucket(rangeOf).Milliseconds()})
	if err != nil {
		return nil, err
	}
	items := make([]webtypes.WebServerSample, 0, len(rows))
	for _, p := range rows {
		items = append(items, webtypes.WebServerSample{At: p.At, CPUPercent: webFloat(p.CpuPercent),
			MemoryUsedMiB: p.MemoryUsedMiB, DiskFreeGiB: p.DiskFreeGiB, Load1: webFloat(p.Load1), MicroVMs: p.MicroVMs})
	}
	return webtypes.WebPage[webtypes.WebServerSample]{Items: items}, nil
}

func (d webDataDeps) scaleSetSamples(r *http.Request) (any, error) {
	rangeOf, err := webRange(r, "24h")
	if err != nil {
		return nil, err
	}
	ctx, q := r.Context(), d.store.Read
	name := chi.URLParam(r, "name")
	if _, err = q.GetScaleSet(ctx, name); err != nil {
		return nil, err
	}
	now := d.time()
	rows, err := q.WebScaleSetSampleSeries(ctx, db.WebScaleSetSampleSeriesParams{ScaleSet: name, FromAt: now.Add(-rangeOf).UnixMilli(),
		ToAt: now.UnixMilli() + 1, BucketMs: webSampleBucket(rangeOf).Milliseconds()})
	if err != nil {
		return nil, err
	}
	items := make([]webtypes.WebScaleSetSample, 0, len(rows))
	for _, p := range rows {
		items = append(items, webtypes.WebScaleSetSample{At: p.At, Desired: p.Desired, Pending: p.Pending, Starting: p.Starting,
			Idle: p.Idle, Busy: p.Busy, AssignedJobs: p.AssignedJobs})
	}
	return webtypes.WebPage[webtypes.WebScaleSetSample]{Items: items}, nil
}

func webSampleBucket(rangeOf time.Duration) time.Duration {
	switch {
	case rangeOf > 7*24*time.Hour:
		return 30 * time.Minute
	case rangeOf > 24*time.Hour:
		return 10 * time.Minute
	default:
		return time.Minute
	}
}

func (d webDataDeps) runnersPage(r *http.Request) (any, error) {
	n, c, err := webPagination(r, "runners")
	if err != nil {
		return nil, err
	}
	return d.listRunners(r, n, c, r.URL.Query().Get("server"), false)
}

func (d webDataDeps) listRunners(r *http.Request, n int, c webCursor, server string, active bool) (webtypes.WebPage[webtypes.WebRunner], error) {
	query := r.URL.Query()
	scaleSet, phase := query.Get("scaleSet"), query.Get("phase")
	if !webValidFilter(scaleSet) || !webValidFilter(server) ||
		!webState(phase, "pending", "registering", "starting", "idle", "busy", "stopping", "terminated") {
		return webtypes.WebPage[webtypes.WebRunner]{}, errWebQuery
	}
	p := db.WebListRunnersParams{ScaleSet: scaleSet, ServerName: server, Phase: phase, BeforeAt: c.At, BeforeName: c.Name, PageSize: int64(n + 1)}
	if active {
		p.ActiveOnly = 1
	}
	rows, err := d.store.Read.WebListRunners(r.Context(), p)
	if err != nil {
		return webtypes.WebPage[webtypes.WebRunner]{}, err
	}
	items := make([]webtypes.WebRunner, 0, len(rows))
	for _, p := range rows {
		items = append(items, webtypes.WebRunner{Name: p.Name, ScaleSet: p.ScaleSet, Server: p.ServerName, Phase: p.Phase,
			Image: webClean(p.Image), CreatedAt: p.CreatedAt, EndReason: webClean(p.EndReason)})
	}
	return webPage(items, n, func(p webtypes.WebRunner) webCursor {
		return webCursor{Kind: c.Kind, Name: p.Name, At: p.CreatedAt}
	}), nil
}

func (d webDataDeps) runnerDetail(r *http.Request) (any, error) {
	ctx, q := r.Context(), d.store.Read
	rn, err := q.GetRunner(ctx, chi.URLParam(r, "name"))
	if err != nil {
		return nil, err
	}
	p := webtypes.WebRunnerDetail{WebRunner: webtypes.WebRunner{Name: rn.Name, ScaleSet: rn.ScaleSet,
		Server: rn.ServerName, Phase: rn.Phase, Image: webClean(rn.Image), CreatedAt: rn.CreatedAt, EndReason: webClean(rn.EndReason)},
		Timeline: []webtypes.WebPhase{{At: rn.CreatedAt, Phase: "pending"}}, Error: webClean(rn.Error)}
	if reason := rn.EndReason; reason != "" && reason != endCompleted {
		p.ConsoleTail = webText(rn.ConsoleTail, agentapi.MaxConsoleTailBytes)
	}
	if rn.Phase == "pending" && d.pendingReason != nil {
		p.PendingReason = webClean(d.pendingReason(rn.Name))
	}
	for _, timed := range []struct {
		phase string
		at    *int64
	}{{"registering", rn.RegisteringAt}, {"starting", rn.StartingAt}, {"idle", rn.IdleAt}, {"busy", rn.BusyAt},
		{"stopping", rn.StoppingAt}, {"terminated", rn.TerminatedAt}} {
		if timed.at != nil {
			p.Timeline = append(p.Timeline, webtypes.WebPhase{Phase: timed.phase, At: *timed.at})
		}
	}
	j, err := q.GetJobByRunner(ctx, rn.Name)
	if err == nil {
		job := projectWebJob(j, rn.ServerName)
		p.Job = &job
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return p, nil
}

func durationSeconds(start, end *int64) *float64 {
	if start == nil || end == nil || *end < *start {
		return nil
	}
	f := (float64(*end) - float64(*start)) / 1000
	return &f
}

func projectWebJob(j db.Job, server string) webtypes.WebJob {
	return webtypes.WebJob{ScaleSet: j.ScaleSet, JobID: webClean(j.JobID), Repository: webClean(j.Repository),
		WorkflowRef: webClean(j.WorkflowRef), JobDisplayName: webClean(j.JobDisplayName), EventName: webClean(j.EventName),
		RunURL: webLink(j.RunURL), Runner: webClean(j.RunnerName), Server: server, Result: webClean(j.Result),
		QueuedAt: j.QueuedAt, RunnerAssignedAt: j.RunnerAssignedAt, FinishedAt: j.FinishedAt,
		WaitSeconds: durationSeconds(j.QueuedAt, j.RunnerAssignedAt), RunSeconds: durationSeconds(j.RunnerAssignedAt, j.FinishedAt)}
}

func (d webDataDeps) jobsPage(r *http.Request) (any, error) {
	n, c, err := webPagination(r, "jobs")
	if err != nil {
		return nil, err
	}
	query := r.URL.Query()
	scaleSet, repository, result := query.Get("scaleSet"), query.Get("repository"), query.Get("result")
	if !webValidFilter(scaleSet) || !webValidFilter(repository) || !webValidFilter(result) {
		return nil, errWebQuery
	}
	rows, err := d.store.Read.WebListJobs(r.Context(), db.WebListJobsParams{ScaleSet: scaleSet, Repository: repository,
		Result: result, BeforeAt: c.At, BeforeSet: c.Name, BeforeID: c.ID, BeforeFallbackID: c.Job, PageSize: int64(n + 1)})
	if err != nil {
		return nil, err
	}
	items := make([]webtypes.WebJob, 0, len(rows))
	for _, p := range rows {
		j := db.Job{ScaleSet: p.ScaleSet, JobID: p.JobID, Repository: p.Repository, WorkflowRef: p.WorkflowRef,
			JobDisplayName: p.JobDisplayName, EventName: p.EventName, RunURL: p.RunURL, RunnerName: p.RunnerName,
			Result: p.Result, QueuedAt: p.QueuedAt, RunnerAssignedAt: p.RunnerAssignedAt, FinishedAt: p.FinishedAt}
		items = append(items, projectWebJob(j, p.ServerName))
	}
	return webPage(items, n, func(webtypes.WebJob) webCursor {
		p := rows[n-1]
		return webCursor{Kind: c.Kind, At: p.SeenAt, Name: p.ScaleSet, ID: p.RunnerRequestID, Job: p.FallbackID}
	}), nil
}

func (d webDataDeps) eventsPage(r *http.Request) (any, error) {
	n, c, err := webPagination(r, "events")
	if err != nil {
		return nil, err
	}
	query := r.URL.Query()
	severity, kind, object := query.Get("severity"), query.Get("kind"), query.Get("object")
	if !webState(severity, "info", "warning", "error") || !webValidFilter(kind) || !webValidFilter(object) {
		return nil, errWebQuery
	}
	if c.Name == "" {
		c.Name = "~"
	}
	rows, err := d.store.Read.WebListEvents(r.Context(), db.WebListEventsParams{Before: c.Name,
		Severity: severity, Kind: kind, Object: object, PageSize: int64(n + 1)})
	if err != nil {
		return nil, err
	}
	items := make([]WebEvent, 0, len(rows))
	for _, e := range rows {
		items = append(items, webEvent(e))
	}
	return webPage(items, n, func(e WebEvent) webCursor { return webCursor{Kind: c.Kind, Name: e.ID} }), nil
}

func (d webDataDeps) overview(r *http.Request) (any, error) {
	ctx, q := r.Context(), d.store.Read
	f, err := readWebFleet(ctx, d)
	if err != nil {
		return nil, err
	}
	p := webtypes.WebOverview{Problems: []webtypes.WebProblem{}, ServersTotal: len(f.servers),
		ScaleSetsTotal: len(f.scaleSets), Runners: map[string]int64{}, Events: []WebEvent{}, Samples: []webtypes.WebScaleSetSample{}}
	problems := 0
	add := func(kind, object, message, link string) {
		problems++
		if len(p.Problems) < webMaxProblems {
			p.Problems = append(p.Problems, webtypes.WebProblem{Kind: kind, Object: object, Message: webClean(message), Link: link})
		}
	}
	if f.reload != nil && f.reload.Kind == "configuration-reload-failed" {
		add("configuration-reload-failed", "controller", f.reload.Message, "/events")
	}
	now := d.time()
	if d.expiries != nil {
		expiries := d.expiries()
		for _, name := range []string{"ca", "agents", "web"} {
			if t := expiries[name]; !t.IsZero() && !t.After(now.Add(30*24*time.Hour)) {
				add("certificate-expiring", name, "Certificate expires "+t.UTC().Format(time.DateOnly), "")
			}
		}
	}
	for _, s := range f.servers {
		link, object := "/servers/"+url.PathEscape(s.Name), "server/"+s.Name
		detail := f.details[s.Name]
		if s.Ready && s.Status == healthReady {
			p.ServersReady++
			addCapacity(&p.Capacity, s.Capacity)
		}
		addCapacity(&p.Allocated, s.Allocated)
		if !s.Ready {
			message := "Server is not ready"
			if s.Status == healthLost {
				message = "Server is lost"
			}
			add("server-not-ready", object, message, link)
		}
		for _, c := range detail.Checks {
			if !c.OK {
				add("server-check-failed", object, c.Name+": "+c.Message, link)
			}
		}
		if s.LastReport > 0 && s.Usage.DiskFreeGiB < lowDiskGiB {
			add("server-low-disk", object, "Low disk space", link)
		}
		for _, b := range s.Breakers {
			add("server-breaker-open", object, "Server breaker open: "+b.LastFailure, link)
		}
		for _, img := range detail.Images {
			if img.State == agentapi.ImageFailed {
				add("server-image-failed", object, img.Digest+": "+img.Error, link)
			}
		}
		if s.ClockSkew != nil && math.Abs(*s.ClockSkew) > 5 {
			add("server-clock-skew", object, "Clock is more than 5 seconds off", link)
		}
		if s.IdentityClash {
			add("server-identity-clash", object, "Multiple machines are using the same server identity", link)
		}
	}
	for _, s := range f.scaleSets {
		link, object := "/scalesets/"+url.PathEscape(s.Name), "scaleset/"+s.Name
		for phase, count := range s.Phases {
			p.Runners[phase] += count
		}
		running := s.Phases["busy"]
		if s.GitHubStatistics != nil {
			running = int64(s.GitHubStatistics.TotalRunningJobs)
		}
		p.JobsRunning += running
		p.JobsWaiting += max(0, int64(s.AssignedJobs)-running)
		if s.Listening {
			p.ScaleSetsListening++
		} else if s.State != "paused" && s.State != "draining" {
			message := "Scale set listener is not running"
			if reason := s.ListenerError; reason != "" {
				message += ": " + reason
			} else if reason := s.LastError; reason != "" {
				message += ": " + reason
			}
			add("listener-down", object, message, link)
		}
		for _, b := range s.Breakers {
			add("scale-set-breaker-open", object, "Breaker on "+b.Server+": "+b.LastFailure, link)
		}
		if s.Held {
			add("scale-set-held", object, "Scale set breakers prevent placements", link)
		}
		if s.RejectedDigest != "" {
			add("scale-set-image-rejected", object, s.RejectedDigest+": "+s.RejectedReason, link)
		}
	}
	pending, err := q.WebOldPending(ctx, db.WebOldPendingParams{BeforeAt: now.Add(-5 * time.Minute).UnixMilli(), PageSize: webMaxProblems + 1})
	if err != nil {
		return nil, err
	}
	for _, name := range pending {
		reason := "Waiting for placement"
		if d.pendingReason != nil {
			if why := d.pendingReason(name); why != "" {
				reason = why
			}
		}
		add("runner-pending", "runner/"+name, reason, "/runners/"+url.PathEscape(name))
	}
	if problems > webMaxProblems {
		p.Problems = append(p.Problems, webtypes.WebProblem{Kind: "more-problems", Message: "More problems are not shown", Link: "/events"})
	}
	p.Healthy = problems == 0
	samples, err := q.WebFleetSamples(ctx, db.WebFleetSamplesParams{
		FromAt: now.Add(-24 * time.Hour).UnixMilli(), ToAt: now.UnixMilli() + 1,
	})
	if err != nil {
		return nil, err
	}
	for _, s := range samples {
		p.Samples = append(p.Samples, webtypes.WebScaleSetSample{At: s.At, Desired: s.Desired, Pending: s.Pending, Starting: s.Starting,
			Idle: s.Idle, Busy: s.Busy, AssignedJobs: s.AssignedJobs})
	}
	rows, err := q.WebListEvents(ctx, db.WebListEventsParams{Before: "~", PageSize: 20})
	if err != nil {
		return nil, err
	}
	for _, e := range rows {
		p.Events = append(p.Events, webEvent(e))
	}
	return p, nil
}

func addCapacity(dst *webtypes.WebCapacity, src webtypes.WebCapacity) {
	dst.VCPUs += src.VCPUs
	dst.MemoryMiB += src.MemoryMiB
	dst.DiskGiB += src.DiskGiB
	dst.MicroVMs += src.MicroVMs
	dst.ParallelLaunches += src.ParallelLaunches
}
