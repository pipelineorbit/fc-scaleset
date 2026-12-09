package controller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
)

func scrapeWebMetrics(t *testing.T, handler http.Handler) string {
	t.Helper()
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("scrape: %d %s", w.Code, w.Body)
	}
	return w.Body.String()
}

func expectWebMetricLines(t *testing.T, metrics string, want ...string) {
	t.Helper()
	for _, line := range want {
		if !strings.Contains("\n"+metrics, "\n"+line+"\n") {
			t.Errorf("missing metric: %s", line)
		}
	}
}

func TestWebMetricsJobEventsSurviveHistoryDeletion(t *testing.T) {
	ctx := context.Background()
	h := newWorkerHarness(t, nil)
	h.now = time.UnixMilli(4001)
	h.w.metricEvents = newWebMetricEvents()
	a := h.join("server-a")
	h.registering(a, "fc-job")
	h.live(1)
	h.reconcile()

	assign := h.now.Add(-15 * time.Second)
	completion := &scaleset.RunnerScaleSetMessage{
		JobCompletedMessages: []*scaleset.JobCompleted{{
			JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 101, RunnerAssignTime: assign, FinishTime: h.now},
			RunnerName:     "fc-job", Result: "Canceled",
		}},
	}
	queued := &scaleset.RunnerScaleSetMessage{
		JobAssignedMessages: []*scaleset.JobAssigned{{
			JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 101, QueueTime: assign.Add(-2 * time.Second)},
		}},
	}
	for _, msg := range []*scaleset.RunnerScaleSetMessage{completion, queued, completion, queued} {
		if err := h.w.Scale(ctx, msg); err != nil {
			t.Fatal(err)
		}
	}
	handler := newWebMetrics(webDataDeps{store: h.st, metricEvents: h.w.metricEvents})
	check := func() {
		t.Helper()
		expectWebMetricLines(t, scrapeWebMetrics(t, handler),
			`fcs_jobs_completed_total{result="canceled",scale_set="linux"} 1`,
			`fcs_job_wait_seconds_count{scale_set="linux"} 1`,
			`fcs_job_wait_seconds_sum{scale_set="linux"} 2`,
			`fcs_job_run_seconds_count{scale_set="linux"} 1`,
			`fcs_job_run_seconds_sum{scale_set="linux"} 15`,
			`fcs_runner_boot_seconds_count{scale_set="linux"} 1`,
			`fcs_runner_boot_seconds_sum{scale_set="linux"} 4`,
			`fcs_runner_ends_total{reason="completed",scale_set="linux"} 1`,
			`fcs_github_requests_total{call="generate_jit_config",outcome="success",scale_set="linux"} 1`,
		)
	}
	check()
	if err := h.st.Tx(ctx, func(q *db.Queries) error {
		_, err := q.DeleteJobs(ctx, db.DeleteJobsParams{Before: h.now.UnixMilli() + 1, Batch: 100})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestWebMetricsKeepsJobsWithoutRunnerRequestIDsSeparate(t *testing.T) {
	ctx := t.Context()
	h := newWorkerHarness(t, nil)
	h.now = time.UnixMilli(4001)
	h.w.metricEvents = newWebMetricEvents()
	for _, jobID := range []string{"first-job", "second-job", "first-job"} {
		msg := &scaleset.RunnerScaleSetMessage{JobCompletedMessages: []*scaleset.JobCompleted{{
			JobMessageBase: scaleset.JobMessageBase{JobID: jobID, RunnerAssignTime: h.now.Add(-time.Second), FinishTime: h.now},
			Result:         "succeeded",
		}}}
		if err := h.w.Scale(ctx, msg); err != nil {
			t.Fatal(err)
		}
		if _, err := h.st.Read.GetJob(ctx, db.GetJobParams{ScaleSet: "linux", FallbackID: jobID}); err != nil {
			t.Fatal(err)
		}
	}
	handler := newWebMetrics(webDataDeps{store: h.st, metricEvents: h.w.metricEvents})
	expectWebMetricLines(t, scrapeWebMetrics(t, handler),
		`fcs_jobs_completed_total{result="succeeded",scale_set="linux"} 2`,
		`fcs_job_run_seconds_count{scale_set="linux"} 2`,
	)
}

func TestWebMetricsCountsOnlySettledRunnerEnds(t *testing.T) {
	ctx := context.Background()
	h := newWorkerHarness(t, nil)
	h.w.metricEvents = newWebMetricEvents()
	h.srv.fleet.metricEvents = h.w.metricEvents
	a := h.join("server-a")
	r := h.reporter(a)
	for _, name := range []string{"fc-short", "fc-early"} {
		h.registering(a, name)
	}
	h.live(2)
	h.reconcile()
	r.send(vm("fc-short", agentapi.VMExited), vm("fc-early", agentapi.VMExited))
	handler := newWebMetrics(webDataDeps{store: h.st, metricEvents: h.w.metricEvents})
	if metrics := scrapeWebMetrics(t, handler); strings.Contains(metrics, `fcs_runner_ends_total`) {
		t.Fatal("provisional exits must not be counted")
	}
	if err := h.w.Scale(ctx, &scaleset.RunnerScaleSetMessage{
		JobCompletedMessages: []*scaleset.JobCompleted{{
			JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 3}, RunnerName: "fc-short", Result: "succeeded",
		}},
	}); err != nil {
		t.Fatal(err)
	}
	h.now = h.now.Add(settleWindow + time.Minute)
	h.reconcile()
	h.reconcile()
	expectWebMetricLines(t, scrapeWebMetrics(t, handler),
		`fcs_runner_ends_total{reason="completed",scale_set="linux"} 1`,
		`fcs_runner_ends_total{reason="early-exit",scale_set="linux"} 1`,
	)
}

func TestWebMetricsObservesBootOnceAcrossAgentAndJobReports(t *testing.T) {
	h := newWorkerHarness(t, nil)
	h.w.metricEvents = newWebMetricEvents()
	h.srv.fleet.metricEvents = h.w.metricEvents
	a := h.join("server-a")
	r := h.reporter(a)
	h.now = time.UnixMilli(4001)
	h.srv.now = func() time.Time { return h.now }
	h.registering(a, "fc-ready")
	h.live(1)
	h.reconcile()

	report := vm("fc-ready", agentapi.VMRunning)
	report.Listening = true
	r.send(report)
	r.send(report)
	if err := h.w.Scale(context.Background(), &scaleset.RunnerScaleSetMessage{
		JobStartedMessages: []*scaleset.JobStarted{{
			JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 101}, RunnerName: "fc-ready",
		}},
	}); err != nil {
		t.Fatal(err)
	}
	handler := newWebMetrics(webDataDeps{store: h.st, metricEvents: h.w.metricEvents})
	expectWebMetricLines(t, scrapeWebMetrics(t, handler),
		`fcs_runner_boot_seconds_count{scale_set="linux"} 1`,
		`fcs_runner_boot_seconds_sum{scale_set="linux"} 4`,
	)
}

func TestWebMetricsUsesLiveServerReportsAndStableLabels(t *testing.T) {
	h := newWorkerHarness(t, nil)
	a := h.join("server-a")
	r := h.reporter(a)
	h.registering(a, "fc-unknown")
	ctx := context.Background()
	h.tx(func(q *db.Queries, _ int64) error {
		_, err := q.MarkRegistrationRequested(ctx, db.MarkRegistrationRequestedParams{Name: "fc-unknown", NextLookupAt: h.now.UnixMilli()})
		return err
	})
	r.send()
	latest, _ := h.srv.latest(a.id)
	latest.host.Usage.CPUPercent = 25
	latest.host.Usage.MemoryUsedMiB = 12
	latest.host.Usage.DiskFreeGiB = 8
	skew := -2.5
	handler := newWebMetrics(webDataDeps{
		store: h.st, now: func() time.Time { return time.UnixMilli(latest.at.UnixMilli()).Add(5 * time.Second) },
		latest: func(string) (latestReport, bool) { return latest, true },
		serverTelemetry: func(string) webServerTelemetry {
			return webServerTelemetry{clockSkew: &skew}
		},
		expiries: func() map[string]time.Time {
			return map[string]time.Time{"ca": time.Unix(12345, 0), "not-a-certificate-label": time.Unix(12345, 0)}
		},
	})
	metrics := scrapeWebMetrics(t, handler)
	expectWebMetricLines(t, metrics,
		`fcs_server_report_age_seconds{server="server-a"} 5`,
		`fcs_server_cpu_usage_ratio{server="server-a"} 0.25`,
		`fcs_server_memory_used_bytes{server="server-a"} 1.2582912e+07`,
		`fcs_server_disk_free_bytes{server="server-a"} 8.589934592e+09`,
		`fcs_server_clock_skew_seconds{server="server-a"} -2.5`,
		`fcs_server_launches_waiting{server="server-a"} 1`,
		`fcs_unknown_registrations{scale_set="linux"} 1`,
		`fcs_certificate_expiry_timestamp_seconds{certificate="ca"} 12345`,
	)
	if strings.Contains(metrics, "not-a-certificate-label") || !strings.Contains(metrics, "\ngo_goroutines ") {
		t.Fatal("scrape includes unexpected labels or omits Go runtime metrics")
	}
}
