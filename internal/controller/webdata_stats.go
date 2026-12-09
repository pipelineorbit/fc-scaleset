package controller

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/pipelineorbit/fc-scaleset/internal/controller/webtypes"
	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
)

const (
	webStatsTTL        = time.Minute
	webStatsCacheSize  = 256
	webStatsWorkers    = 2
	webStatsMaxRows    = 250_000
	webStatsReadBudget = 10 * time.Second
)

type webStatsKey struct {
	scaleSet string
	duration time.Duration
}

type webStatsEntry struct {
	ready chan struct{}
	until time.Time
	value webtypes.WebStats
	err   error
}

type webStatsCache struct {
	mu      sync.Mutex
	entries map[webStatsKey]*webStatsEntry
	active  int
}

func newWebStatsCache() *webStatsCache {
	return &webStatsCache{entries: make(map[webStatsKey]*webStatsEntry)}
}

func (c *webStatsCache) stats(d webDataDeps, r *http.Request) (any, error) {
	duration, err := webRange(r, "7d")
	if err != nil {
		return nil, err
	}
	set := r.URL.Query().Get("scaleSet")
	if !webValidFilter(set) {
		return nil, errWebQuery
	}
	key := webStatsKey{scaleSet: set, duration: duration}
	now := d.time()
	c.mu.Lock()
	if e := c.entries[key]; e != nil && (e.until.IsZero() || now.Before(e.until)) {
		c.mu.Unlock()
		select {
		case <-e.ready:
			return e.value, e.err
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	}
	for k, e := range c.entries {
		if !e.until.IsZero() && !now.Before(e.until) {
			delete(c.entries, k)
		}
	}
	if len(c.entries) >= webStatsCacheSize || c.active >= webStatsWorkers {
		c.mu.Unlock()
		return nil, errWebBusy
	}
	e := &webStatsEntry{ready: make(chan struct{})}
	c.entries[key] = e
	c.active++
	c.mu.Unlock()

	ctx, cancel := context.WithTimeout(r.Context(), webStatsReadBudget)
	defer cancel()
	value, err := d.readStats(ctx, key, now)
	c.mu.Lock()
	c.active--
	e.value, e.err = value, err
	e.until = d.time().Add(webStatsTTL)
	if r.Context().Err() != nil || errors.Is(err, sql.ErrNoRows) {
		// A missing scale set must not consume a cache slot.
		delete(c.entries, key)
	}
	close(e.ready)
	c.mu.Unlock()
	return value, err
}

func (d webDataDeps) readStats(ctx context.Context, key webStatsKey, now time.Time) (webtypes.WebStats, error) {
	q := d.store.Read
	set := key.scaleSet
	from, to := now.Add(-key.duration).UnixMilli(), now.UnixMilli()+1
	p := webtypes.WebStats{From: from, To: to - 1,
		Results: map[string]int64{"succeeded": 0, "failed": 0, "canceled": 0},
		Ends:    map[string]int64{endCompleted: 0, endEarlyExit: 0, endBootFailed: 0, endRefused: 0, endLifetime: 0, endLost: 0}}
	if set != "" {
		if _, err := q.GetScaleSet(ctx, set); err != nil {
			return p, err
		}
	}
	jobs, err := q.WebJobDurations(ctx, db.WebJobDurationsParams{ScaleSet: set, FromAt: from, ToAt: to, PageSize: webStatsMaxRows + 1})
	if err != nil {
		return p, err
	}
	if len(jobs) > webStatsMaxRows {
		return p, errWebBusy
	}
	var waits, runs, boots []float64
	inRange := func(at *int64) bool { return at != nil && *at >= from && *at < to }
	for _, job := range jobs {
		if v := durationSeconds(job.QueuedAt, job.RunnerAssignedAt); v != nil && inRange(job.RunnerAssignedAt) {
			waits = append(waits, *v)
		}
		if v := durationSeconds(job.RunnerAssignedAt, job.FinishedAt); v != nil && inRange(job.FinishedAt) {
			runs = append(runs, *v)
		}
	}
	p.Waiting, p.Run = webPercentiles(waits), webPercentiles(runs)
	runners, err := q.WebRunnerBoots(ctx, db.WebRunnerBootsParams{ScaleSet: set, FromAt: from, ToAt: to, PageSize: webStatsMaxRows + 1})
	if err != nil {
		return p, err
	}
	if len(runners) > webStatsMaxRows {
		return p, errWebBusy
	}
	for _, runner := range runners {
		if v := durationSeconds(runner.RegisteringAt, &runner.ListeningAt); v != nil {
			boots = append(boots, *v)
		}
	}
	p.Boot = webPercentiles(boots)
	results, err := q.WebJobResults(ctx, db.WebJobResultsParams{ScaleSet: set, FromAt: &from, ToAt: &to})
	if err != nil {
		return p, err
	}
	for _, result := range results {
		k := webClean(result.Result)
		p.Results[k] += result.Total
	}
	ends, err := q.WebRunnerEnds(ctx, db.WebRunnerEndsParams{ScaleSet: set, FromAt: &from, ToAt: &to})
	if err != nil {
		return p, err
	}
	for _, end := range ends {
		k := webClean(end.EndReason)
		p.Ends[k] += end.Total
	}
	busy, err := q.WebSampleBusyShare(ctx, db.WebSampleBusyShareParams{ScaleSet: set, FromAt: from, ToAt: to})
	if err != nil {
		return p, err
	}
	p.BusyShare = webRatio(busy.Busy, busy.Running)
	use, err := q.WebSampleFleetUse(ctx, db.WebSampleFleetUseParams{FromAt: from, ToAt: to})
	if err != nil {
		return p, err
	}
	if set != "" {
		bySet, err := q.WebSampleScaleSetUse(ctx, db.WebSampleScaleSetUseParams{ScaleSet: set, FromAt: from, ToAt: to})
		if err != nil {
			return p, err
		}
		use.UsedVcpus, use.UsedMemory = bySet.UsedVcpus, bySet.UsedMemory
	}
	p.VCPUUse, p.MemoryUse = webRatio(use.UsedVcpus, use.AvailableVcpus), webRatio(use.UsedMemory, use.AvailableMemory)
	return p, nil
}

func webPercentiles(xs []float64) webtypes.WebPercentiles {
	if len(xs) == 0 {
		return webtypes.WebPercentiles{}
	}
	slices.Sort(xs)
	rank := func(percent float64) *float64 {
		v := xs[int(math.Ceil(percent*float64(len(xs))))-1]
		return &v
	}
	return webtypes.WebPercentiles{P50: rank(.5), P95: rank(.95)}
}

func webRatio(used, total int64) *float64 {
	if total <= 0 {
		return nil
	}
	v := float64(used) / float64(total)
	return &v
}
