package controller

import (
	"context"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

func newWebMetrics(d webDataDeps) http.Handler {
	registry := prometheus.NewRegistry()
	registry.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	if d.metricEvents != nil {
		d.metricEvents.register(registry)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		gauges, err := d.webGauges(ctx)
		if err != nil {
			if d.logger != nil {
				d.logger.Error("failed to collect web metrics", "error", err)
			}
			http.Error(w, "metrics are temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		snapshot := prometheus.NewRegistry()
		snapshot.MustRegister(gauges)
		promhttp.HandlerFor(prometheus.Gatherers{registry, snapshot}, promhttp.HandlerOpts{}).ServeHTTP(w, r)
	})
}

type webGauges []prometheus.Metric

func (g webGauges) Describe(_ chan<- *prometheus.Desc) {}

func (g webGauges) Collect(ch chan<- prometheus.Metric) {
	for _, m := range g {
		ch <- m
	}
}

func (g *webGauges) add(name, help string, value float64, labels ...string) {
	var keys, values []string
	for i := 0; i < len(labels); i += 2 {
		keys = append(keys, labels[i])
		values = append(values, labels[i+1])
	}
	desc := prometheus.NewDesc("fcs_"+name, help, keys, nil)
	*g = append(*g, prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, value, values...))
}

func webMetricBool(value bool) float64 {
	if value {
		return 1
	}
	return 0
}

func (d webDataDeps) webGauges(ctx context.Context) (webGauges, error) {
	fleet, err := readWebFleet(ctx, d)
	if err != nil {
		return nil, err
	}
	unknown, err := d.store.Read.CountUnknownRegistrationsByScaleSet(ctx)
	if err != nil {
		return nil, err
	}
	unknownBySet := make(map[string]int64, len(unknown))
	for _, row := range unknown {
		unknownBySet[row.ScaleSet] = row.Registrations
	}
	var g webGauges
	for _, ss := range fleet.scaleSets {
		set := func(name, help string, v float64) { g.add(name, help, v, "scale_set", ss.Name) }
		set("scale_set_desired_runners", "Runners currently desired.", float64(ss.Desired))
		set("scale_set_assigned_jobs", "Assigned jobs reported by GitHub.", float64(ss.AssignedJobs))
		set("scale_set_listener_up", "Whether the scale set listener is up.", webMetricBool(ss.Listening))
		set("scale_set_held", "Whether the scale set is held by its breakers.", webMetricBool(ss.Held))
		set("scale_set_image_rejected", "Whether the latest image digest was rejected.", webMetricBool(ss.RejectedDigest != ""))
		set("unknown_registrations", "Runner registrations whose GitHub state is unknown.", float64(unknownBySet[ss.Name]))
		for _, phase := range []string{"pending", "registering", "starting", "idle", "busy", "stopping"} {
			g.add("runners", "Current runners by phase.", float64(ss.Phases[phase]), "scale_set", ss.Name, "phase", phase)
		}
	}
	now := d.time()
	for _, s := range fleet.servers {
		server := func(name, help string, v float64) { g.add(name, help, v, "server", s.Name) }
		server("server_ready", "Whether the server is ready.", webMetricBool(s.Ready))
		server("server_breaker_open", "Whether the server-wide breaker is open.", webMetricBool(len(s.Breakers) > 0))
		if s.LastReport > 0 {
			server("server_report_age_seconds", "Age of the last server report in seconds.", max(0, now.Sub(time.UnixMilli(s.LastReport)).Seconds()))
		}
		for _, capacity := range []struct {
			kind string
			cpu  int
			mib  int
		}{{"allocatable", s.Capacity.VCPUs, s.Capacity.MemoryMiB}, {"allocated", s.Allocated.VCPUs, s.Allocated.MemoryMiB}} {
			g.add("server_vcpus", "Server vCPUs by allocation kind.", float64(capacity.cpu), "server", s.Name, "kind", capacity.kind)
			g.add("server_memory_bytes", "Server memory by allocation kind in bytes.", float64(capacity.mib)*(1<<20), "server", s.Name, "kind", capacity.kind)
		}
		server("server_cpu_usage_ratio", "Reported server CPU utilization as a ratio.", s.Usage.CPUPercent/100)
		server("server_memory_used_bytes", "Reported server memory use in bytes.", float64(s.Usage.MemoryUsedMiB)*(1<<20))
		server("server_disk_free_bytes", "Reported server free disk space in bytes.", float64(s.Usage.DiskFreeGiB)*(1<<30))
		server("server_microvms", "MicroVM slots allocated on the server.", float64(s.Usage.MicroVMs))
		server("server_launches_waiting", "Server runners waiting to launch.", float64(s.Allocated.ParallelLaunches))
		if s.ClockSkew != nil {
			server("server_clock_skew_seconds", "Clock difference between the controller and server in seconds.", *s.ClockSkew)
		}
	}
	if d.expiries != nil {
		expiries := d.expiries()
		for _, kind := range []string{"ca", "agents", "web"} {
			if expiry := expiries[kind]; !expiry.IsZero() {
				g.add("certificate_expiry_timestamp_seconds", "Certificate expiration time as Unix seconds.", float64(expiry.Unix()), "certificate", kind)
			}
		}
	}
	if reload := fleet.reload; reload != nil {
		g.add("config_reload_success", "Whether the last config reload succeeded.", webMetricBool(reload.Kind == "configuration-reloaded"))
		g.add("config_reload_timestamp_seconds", "Time of the last config reload as Unix seconds.", float64(reload.At)/1000)
	}
	return g, nil
}
