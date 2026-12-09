package controller

import (
	"context"
	"errors"
	"strings"

	"github.com/actions/scaleset"
	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
	"github.com/prometheus/client_golang/prometheus"
)

// These series belong to the controller process, not to a worker or to the
// retained database rows. Replacing a worker must keep the same collectors.
type webMetricEvents struct {
	jobs, ends, github *prometheus.CounterVec
	wait, run, boot    *prometheus.HistogramVec
}

func newWebMetricEvents() *webMetricEvents {
	counter := func(name, help string, labels ...string) *prometheus.CounterVec {
		return prometheus.NewCounterVec(prometheus.CounterOpts{Name: "fcs_" + name, Help: help}, append([]string{"scale_set"}, labels...))
	}
	histogram := func(name, help string, buckets []float64) *prometheus.HistogramVec {
		return prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "fcs_" + name, Help: help, Buckets: buckets}, []string{"scale_set"})
	}
	return &webMetricEvents{
		jobs:   counter("jobs_completed_total", "Completed jobs observed by this controller process.", "result"),
		ends:   counter("runner_ends_total", "Final runner end reasons recorded by this controller process.", "reason"),
		github: counter("github_requests_total", "GitHub API operations, including message sessions, by final outcome.", "call", "outcome"),
		wait:   histogram("job_wait_seconds", "Seconds from job queueing to runner assignment.", []float64{1, 2, 5, 10, 20, 30, 60, 120, 300, 600, 1800, 3600}),
		run:    histogram("job_run_seconds", "Seconds from runner assignment to job completion.", []float64{1, 5, 10, 30, 60, 120, 300, 600, 1800, 3600, 7200, 21600}),
		boot:   histogram("runner_boot_seconds", "Seconds from runner placement to the first evidence that it is listening.", []float64{1, 2, 5, 10, 20, 30, 60, 120, 180, 300}),
	}
}

func (m *webMetricEvents) register(reg *prometheus.Registry) {
	reg.MustRegister(m.jobs, m.ends, m.github, m.wait, m.run, m.boot)
}

func (m *webMetricEvents) runnerEnded(scaleSet, reason string) {
	m.runnerEnds(scaleSet, reason, 1)
}

func (m *webMetricEvents) runnerEnds(scaleSet, reason string, count int64) {
	if m != nil && count > 0 && reason != "" && reason != endExited {
		m.ends.WithLabelValues(scaleSet, reason).Add(float64(count))
	}
}

func (m *webMetricEvents) runnerListening(rn db.Runner, now int64) {
	if m != nil {
		if sec, valid := webMetricDuration(rn.RegisteringAt, &now); valid {
			m.boot.WithLabelValues(rn.ScaleSet).Observe(sec)
		}
	}
}

func webMetricDuration(start, end *int64) (float64, bool) {
	if start == nil || end == nil || *end < *start {
		return 0, false
	}
	return float64(*end-*start) / 1000, true
}

func (m *webMetricEvents) jobChange(before, after db.Job) {
	if before.Result == "" && after.Result != "" {
		result := strings.ToLower(after.Result)
		switch result {
		case "succeeded", "failed", "canceled":
		case "cancelled":
			result = "canceled"
		default:
			result = "other"
		}
		m.jobs.WithLabelValues(after.ScaleSet, result).Inc()
	}
	if before.QueuedAt == nil || before.RunnerAssignedAt == nil {
		if sec, valid := webMetricDuration(after.QueuedAt, after.RunnerAssignedAt); valid {
			m.wait.WithLabelValues(after.ScaleSet).Observe(sec)
		}
	}
	if before.RunnerAssignedAt == nil || before.FinishedAt == nil {
		if sec, valid := webMetricDuration(after.RunnerAssignedAt, after.FinishedAt); valid {
			m.run.WithLabelValues(after.ScaleSet).Observe(sec)
		}
	}
}

func (m *webMetricEvents) githubCall(scaleSet, call string, err error) {
	if m == nil {
		return
	}
	outcome := "success"
	if err != nil {
		var rate *scaleset.RateLimitError
		switch {
		case errors.As(err, &rate):
			outcome = "rate_limited"
		case errors.Is(err, context.Canceled):
			outcome = "canceled"
		case errors.Is(err, context.DeadlineExceeded):
			outcome = "timeout"
		case gone(err) || errors.Is(err, errRemoteAbsent):
			outcome = "not_found"
		default:
			outcome = "error"
		}
	}
	m.github.WithLabelValues(scaleSet, call, outcome).Inc()
}

type measuredWebSession struct {
	session
	metrics  *webMetricEvents
	scaleSet string
}

func (s measuredWebSession) GetMessage(ctx context.Context, lastMessageID, maxCapacity int) (*scaleset.RunnerScaleSetMessage, error) {
	msg, err := s.session.GetMessage(ctx, lastMessageID, maxCapacity)
	s.metrics.githubCall(s.scaleSet, "get_message", err)
	return msg, err
}

func (s measuredWebSession) DeleteMessage(ctx context.Context, id int) error {
	err := s.session.DeleteMessage(ctx, id)
	s.metrics.githubCall(s.scaleSet, "delete_message", err)
	return err
}

func (s measuredWebSession) AcquireJobs(ctx context.Context, ids []int64) ([]int64, error) {
	jobs, err := s.session.AcquireJobs(ctx, ids)
	s.metrics.githubCall(s.scaleSet, "acquire_jobs", err)
	return jobs, err
}

func (s measuredWebSession) Close(ctx context.Context) error {
	err := s.session.Close(ctx)
	s.metrics.githubCall(s.scaleSet, "close_session", err)
	return err
}
