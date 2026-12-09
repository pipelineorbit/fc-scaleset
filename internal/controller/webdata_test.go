package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/pipelineorbit/fc-scaleset/internal/controller/webtypes"
	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func webDataFixture(t *testing.T) (webDataDeps, http.Handler, *time.Time) {
	now := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	d := webDataDeps{store: openStore(t), now: func() time.Time { return now }}
	require.NoError(t, d.store.Tx(t.Context(), func(q *db.Queries) error {
		for _, name := range []string{"build", "test"} {
			require.NoError(t, q.UpsertScaleSet(t.Context(), db.UpsertScaleSetParams{
				Name: name, Now: now.UnixMilli(),
				Config: `{"name":"` + name + `","url":"https://github.example/owner?token=fake-url-secret","bootArgs":"fake-boot-secret","privateKey":"fake-app-secret","vcpus":2,"diskGiB":8}`,
			}))
		}
		require.NoError(t, q.InsertServer(t.Context(), db.InsertServerParams{
			ID: "host-id", Name: "host-a", TokenHash: []byte("fake-agent-secret"), JoinTokenID: "fake-join-secret",
			Labels: `{"region":"east"}`, Dedicated: `[]`, JoinedAt: now.UnixMilli(),
		}))
		require.NoError(t, q.TouchServer(t.Context(), db.TouchServerParams{ID: "host-id", LastSeenAt: now.UnixMilli()}))
		require.NoError(t, q.UpdateServerReport(t.Context(), db.UpdateServerReportParams{
			ID: "host-id", Capacity: `{"vcpus":8,"memoryMiB":12000}`, Images: `[]`, Checks: `[]`,
			Facts: `{"os":"linux","network":{"dns":["192.0.2.1"]},"usage":{"cpuPercent":12.5,"diskFreeGiB":80},"firecracker":{"version":"v1"}}`,
		}))
		return nil
	}))
	router := chi.NewRouter()
	mountWebData(router, d)
	return d, router, &now
}

func getWebData(t *testing.T, r http.Handler, path string, status int, target any) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	require.Equal(t, status, w.Code, w.Body.String())
	if target != nil {
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), target))
	}
	return w
}

func TestWebDataPaginationAndFilters(t *testing.T) {
	d, r, now := webDataFixture(t)
	require.NoError(t, d.store.Tx(t.Context(), func(q *db.Queries) error {
		for i, row := range []struct{ set, repo, result string }{
			{"build", "org/build", "failed"}, {"test", "org/build", "failed"},
			{"build", "org/build", "failed"}, {"build", "org/lint", "succeeded"},
		} {
			require.NoError(t, q.UpsertJob(t.Context(), db.UpsertJobParams{ScaleSet: row.set, RunnerRequestID: int64(i + 1),
				JobID: row.set + string(rune('a'+i)), Repository: row.repo, Result: row.result, Now: now.UnixMilli()}))
		}
		for _, n := range []string{"run-a", "run-b", "run-c"} {
			require.NoError(t, q.InsertRunner(t.Context(), db.InsertRunnerParams{Name: n, ScaleSet: "build", CreatedAt: now.UnixMilli()}))
		}
		for _, e := range []db.Event{
			{ID: "A", Object: "server/host-a", Kind: "check", Severity: "warning"},
			{ID: "B", Object: "server/host-a", Kind: "check", Severity: "info"},
			{ID: "C", Object: "server/host-b", Kind: "check", Severity: "warning"},
			{ID: "D", Object: "server/host-a", Kind: "disk", Severity: "warning"},
		} {
			require.NoError(t, q.InsertEvent(t.Context(), db.InsertEventParams{ID: e.ID, Object: e.Object, Kind: e.Kind, Severity: e.Severity}))
		}
		return nil
	}))
	var jobs webtypes.WebPage[webtypes.WebJob]
	path := "/jobs?scaleSet=build&repository=org%2Fbuild&result=failed&limit=1"
	getWebData(t, r, path, 200, &jobs)
	require.Len(t, jobs.Items, 1)
	require.NotEmpty(t, jobs.Before)
	assert.Equal(t, "buildc", jobs.Items[0].JobID)
	cursor := jobs.Before
	jobs = webtypes.WebPage[webtypes.WebJob]{}
	getWebData(t, r, path+"&before="+url.QueryEscape(cursor), 200, &jobs)
	require.Len(t, jobs.Items, 1)
	assert.Equal(t, "builda", jobs.Items[0].JobID)
	assert.Empty(t, jobs.Before)

	var runners webtypes.WebPage[webtypes.WebRunner]
	getWebData(t, r, "/runners?phase=pending&scaleSet=build&limit=2", 200, &runners)
	require.Len(t, runners.Items, 2)
	assert.Equal(t, "run-c", runners.Items[0].Name)
	require.NotEmpty(t, runners.Before)
	getWebData(t, r, "/runners?phase=pending&scaleSet=build&limit=2&before="+url.QueryEscape(runners.Before), 200, &runners)
	require.Len(t, runners.Items, 1)
	assert.Equal(t, "run-a", runners.Items[0].Name)

	var events webtypes.WebPage[webtypes.WebEvent]
	getWebData(t, r, "/events?severity=warning&kind=check&object=server%2Fhost-a", 200, &events)
	require.Len(t, events.Items, 1)
	assert.Equal(t, "A", events.Items[0].ID)
	getWebData(t, r, "/events?before="+url.QueryEscape(cursor), 400, nil)
	getWebData(t, r, "/jobs?before=invalid", 400, nil)
	getWebData(t, r, "/jobs?result=%zz", 400, nil)
	getWebData(t, r, "/events?limit=100000", 400, nil)
	getWebData(t, r, "/servers/host-a/samples?range=365d", 400, nil)
	getWebData(t, r, "/runners/no-such-runner", 404, nil)
}

func TestWebDataHealthAndAllowlist(t *testing.T) {
	d, _, now := webDataFixture(t)
	skew := 6.0
	d.serverTelemetry = func(string) webServerTelemetry {
		return webServerTelemetry{agentVersion: "v2", clockSkew: &skew, identityClash: true}
	}
	d.breakers = func() []openBreaker {
		return []openBreaker{{ServerID: "host-id", Since: *now, LastFailure: "token=fake-breaker-secret"},
			{ScaleSet: "build", ServerID: "host-id", Since: *now}}
	}
	d.pendingReason = func(string) string { return "Needs more memory" }
	d.expiries = func() map[string]time.Time { return map[string]time.Time{"web": now.Add(29 * 24 * time.Hour)} }
	require.NoError(t, d.store.Tx(t.Context(), func(q *db.Queries) error {
		require.NoError(t, q.UpdateServerReport(t.Context(), db.UpdateServerReportParams{
			ID: "host-id", Facts: `{"usage":{"diskFreeGiB":3}}`, Capacity: `{"vcpus":8}`,
			Checks: `[{"name":"kvm","ok":false,"message":"\u001b[31mcheck failed"}]`,
			Images: `[{"state":"failed","digest":"sha256:example","error":"password=fake-image-secret"}]`,
		}))
		require.NoError(t, q.SetScaleSetStatus(t.Context(), db.SetScaleSetStatusParams{
			Name: "test", Status: `{"listening":true,"assignedJobs":9,"githubStatistics":{"totalRunningJobs":5}}`,
		}))
		require.NoError(t, q.SetScaleSetImage(t.Context(), db.SetScaleSetImageParams{
			Name: "build", ImageDigest: "sha256:current", RecentDigests: `["registry.example/runner@sha256:current"]`,
			ImageMetadata: `{"version":"v1","source":"https://github.example/owner/images"}`,
		}))
		require.NoError(t, q.SetScaleSetRejectedDigest(t.Context(), db.SetScaleSetRejectedDigestParams{
			Name: "build", RejectedDigest: `{"digest":"sha256:example","reason":"invalid image"}`,
		}))
		require.NoError(t, q.InsertRunner(t.Context(), db.InsertRunnerParams{Name: "late", ScaleSet: "build", CreatedAt: now.Add(-6 * time.Minute).UnixMilli()}))
		id := "host-id"
		created, placed := now.Add(-4*time.Minute).UnixMilli(), now.Add(-3*time.Minute).UnixMilli()
		require.NoError(t, q.InsertRunner(t.Context(), db.InsertRunnerParams{Name: "failed", ScaleSet: "build", CreatedAt: created}))
		_, err := q.MarkRegistering(t.Context(), db.MarkRegisteringParams{Name: "failed", ServerID: &id, ServerName: "host-a", Now: placed})
		require.NoError(t, err)
		_, err = q.StopRegisteringRunner(t.Context(), db.StopRegisteringRunnerParams{Name: "failed", EndReason: endBootFailed, Now: now.UnixMilli()})
		require.NoError(t, err)
		_, err = q.SetRunnerDiagnostics(t.Context(), db.SetRunnerDiagnosticsParams{Name: "failed", ServerID: &id,
			Error: "JITConfig=fake-jit-secret", ConsoleTail: "\x1b[31mBoot failed\u202e\nAuthorization: Bearer fake-bearer-secret\n-----BEGIN RSA PRIVATE KEY-----\nfake-pem-secret\n-----END RSA PRIVATE KEY-----"})
		require.NoError(t, err)
		_, err = q.TerminateRunner(t.Context(), db.TerminateRunnerParams{Name: "failed", Now: now.UnixMilli()})
		require.NoError(t, err)
		return recordEvent(t.Context(), q, *now, event{severity: "error", kind: "configuration-reload-failed", object: "controller", message: "password=fake-reload-secret"})
	}))
	router := chi.NewRouter()
	mountWebData(router, d)
	var overview webtypes.WebOverview
	o := getWebData(t, router, "/overview", 200, &overview)
	assert.False(t, overview.Healthy)
	assert.EqualValues(t, 5, overview.JobsRunning)
	assert.EqualValues(t, 4, overview.JobsWaiting)
	kinds := map[string]string{}
	for _, problem := range overview.Problems {
		kinds[problem.Kind] = problem.Message
	}
	for _, kind := range []string{"configuration-reload-failed", "certificate-expiring", "server-not-ready",
		"server-check-failed", "server-low-disk", "server-breaker-open", "server-image-failed", "server-clock-skew",
		"server-identity-clash", "listener-down", "scale-set-breaker-open", "scale-set-image-rejected", "runner-pending"} {
		assert.Contains(t, kinds, kind)
	}
	assert.Equal(t, "kvm: check failed", kinds["server-check-failed"])
	assert.Equal(t, "Needs more memory", kinds["runner-pending"])
	var server webtypes.WebServerDetail
	s := getWebData(t, router, "/servers/host-a", 200, &server)
	assert.Equal(t, "host-a", server.Name)
	assert.Equal(t, "v2", server.AgentVersion)
	var set webtypes.WebScaleSet
	ss := getWebData(t, router, "/scalesets/build", 200, &set)
	assert.Equal(t, "https://github.example/owner", set.Config.URL)
	assert.Equal(t, "v1", set.ImageVersion)
	assert.Equal(t, "https://github.example/owner/images", set.ImageSource)
	assert.Equal(t, "registry.example/runner@sha256:current", set.ImageReference)
	var runner webtypes.WebRunnerDetail
	r := getWebData(t, router, "/runners/failed", 200, &runner)
	assert.Equal(t, "failed", runner.Name)
	assert.Equal(t, "Boot failed\n[redacted]\n[redacted]", runner.ConsoleTail)
	var timeline []string
	for _, phase := range runner.Timeline {
		timeline = append(timeline, phase.Phase)
	}
	assert.Equal(t, []string{"pending", "registering", "stopping", "terminated"}, timeline)
	for _, resp := range []*httptest.ResponseRecorder{o, s, ss, r} {
		assert.NotContains(t, resp.Body.String(), "-secret")
		assert.NotContains(t, resp.Body.String(), "tokenHash")
		assert.NotContains(t, resp.Body.String(), "bootArgs")
	}
}

func TestWebDataSamplesAndStatsCache(t *testing.T) {
	d, r, now := webDataFixture(t)
	seedJob := func(id int64, set string, wait, run time.Duration) {
		t.Helper()
		require.NoError(t, d.store.Tx(t.Context(), func(q *db.Queries) error {
			finish := now.UnixMilli()
			assigned, queued := now.Add(-run).UnixMilli(), now.Add(-run-wait).UnixMilli()
			return q.UpsertJob(t.Context(), db.UpsertJobParams{ScaleSet: set, RunnerRequestID: id, Result: "succeeded", Now: finish,
				QueuedAt: &queued, RunnerAssignedAt: &assigned, FinishedAt: &finish})
		}))
	}
	seedJob(1, "build", 10*time.Second, 20*time.Second)
	seedJob(1, "test", time.Minute, time.Minute)
	require.NoError(t, d.store.Tx(t.Context(), func(q *db.Queries) error {
		ctx, id := t.Context(), "host-id"
		at := now.Add(-time.Minute)
		require.NoError(t, q.InsertRunner(ctx, db.InsertRunnerParams{Name: "vm", ScaleSet: "build", VCPUs: 2, MemoryMiB: 1000, CreatedAt: at.UnixMilli()}))
		_, err := q.MarkRegistering(ctx, db.MarkRegisteringParams{Name: "vm", ServerID: &id, ServerName: "host-a", Now: at.UnixMilli()})
		require.NoError(t, err)
		_, err = q.MarkStarting(ctx, db.MarkStartingParams{Name: "vm", Now: at.Add(time.Second).UnixMilli()})
		require.NoError(t, err)
		_, err = q.MarkBusy(ctx, db.MarkBusyParams{Name: "vm", Now: at.Add(3 * time.Second).UnixMilli()})
		require.NoError(t, err)
		return nil
	}))
	require.NoError(t, sampleWebFleet(t.Context(), d))
	require.NoError(t, sampleWebFleet(t.Context(), d))
	var samples webtypes.WebPage[webtypes.WebServerSample]
	getWebData(t, r, "/servers/host-a/samples?range=1h", 200, &samples)
	require.Len(t, samples.Items, 1)
	assert.Equal(t, 12.5, samples.Items[0].CPUPercent)
	var overview webtypes.WebOverview
	getWebData(t, r, "/overview", 200, &overview)
	require.Len(t, overview.Samples, 1)
	assert.EqualValues(t, 1, overview.Samples[0].Busy)
	var stats webtypes.WebStats
	endpoint := "/stats?range=1h&scaleSet=build"
	getWebData(t, r, endpoint, 200, &stats)
	require.NotNil(t, stats.Waiting.P50)
	assert.Equal(t, 10.0, *stats.Waiting.P50)
	require.NotNil(t, stats.Run.P95)
	assert.Equal(t, 20.0, *stats.Run.P95)
	require.NotNil(t, stats.Boot.P50)
	assert.Equal(t, 3.0, *stats.Boot.P50)
	require.NotNil(t, stats.BusyShare)
	assert.Equal(t, 1.0, *stats.BusyShare)
	require.NotNil(t, stats.VCPUUse)
	assert.Equal(t, .25, *stats.VCPUUse)
	assert.EqualValues(t, 1, stats.Results["succeeded"])
	seedJob(2, "build", 50*time.Second, 100*time.Second)
	getWebData(t, r, endpoint, 200, &stats)
	assert.EqualValues(t, 1, stats.Results["succeeded"])
	getWebData(t, r, "/stats?range=6h&scaleSet=build", 200, &stats)
	assert.EqualValues(t, 2, stats.Results["succeeded"])
	*now = now.Add(time.Minute)
	getWebData(t, r, endpoint, 200, &stats)
	assert.EqualValues(t, 2, stats.Results["succeeded"])
	require.NotNil(t, stats.Waiting.P95)
	assert.Equal(t, 50.0, *stats.Waiting.P95)
	getWebData(t, r, "/stats?range=1h&scaleSet=no-such-set", 404, nil)

	require.NoError(t, d.store.Tx(t.Context(), func(q *db.Queries) error {
		for i, m := range []int{-20, -19} {
			require.NoError(t, q.InsertServerSample(t.Context(), db.InsertServerSampleParams{
				ServerID: "host-id", At: now.Add(time.Duration(m) * time.Minute).UnixMilli(), CpuPercent: float64(i + 1),
			}))
		}
		return nil
	}))
	getWebData(t, r, "/servers/host-a/samples?range=7d", 200, &samples)
	require.Len(t, samples.Items, 2)
	assert.Equal(t, 2.0, samples.Items[0].CPUPercent)
}
