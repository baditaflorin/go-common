package promx

import (
	"testing"

	"github.com/baditaflorin/go-common/proxysupplier"
	"github.com/prometheus/client_golang/prometheus"
)

// bandwidthSeries gathers reg and returns, per bandwidth gauge, pool label -> value.
func bandwidthSeries(t *testing.T, reg *prometheus.Registry) map[string]map[string]float64 {
	t.Helper()
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]map[string]float64{}
	for _, mf := range mfs {
		switch mf.GetName() {
		case "proxysupplier_webshare_pool_bandwidth_used_bytes",
			"proxysupplier_webshare_pool_bandwidth_limit_bytes",
			"proxysupplier_webshare_pool_bandwidth_sample_age_seconds":
		default:
			continue
		}
		series := map[string]float64{}
		for _, m := range mf.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			// Same label set as the other proxysupplier_webshare_pool_* gauges.
			if len(labels) != 4 || labels["service"] == "" || labels["account"] == "" || labels["class"] == "" {
				t.Errorf("%s labels = %v, want service, pool, account and class", mf.GetName(), labels)
			}
			series[labels["pool"]] = m.GetGauge().GetValue()
		}
		out[mf.GetName()] = series
	}
	return out
}

func TestWebshareMultiCollectorsBandwidthSeriesAreAbsentNotZero(t *testing.T) {
	Init("go-test-service", "test")
	pool := func(id string, bw proxysupplier.WebshareBandwidth) proxysupplier.WebsharePoolState {
		return proxysupplier.WebsharePoolState{
			WebsharePoolInfo: proxysupplier.WebsharePoolInfo{PoolID: id, AccountID: "acct-" + id, Class: proxysupplier.PoolClassDC},
			Bandwidth:        bw,
		}
	}
	reg := prometheus.NewRegistry()
	NewWebshareMultiCollectors(webshareMultiHarnessSupplier{states: []proxysupplier.WebsharePoolState{
		// A trusted reading: all three gauges.
		pool("known", proxysupplier.WebshareBandwidth{Known: true, UsedBytes: 1.14e12, LimitBytes: 5e12, HasSample: true, SampleAgeSeconds: 42}),
		// A stale sample: used and limit are withheld, the age keeps being exported so the failure is visible.
		pool("stale", proxysupplier.WebshareBandwidth{HasSample: true, SampleAgeSeconds: 900}),
		// A cancelled plan, a limit of 0, no sample yet, or no quota polling: nothing at all, never a zero.
		pool("unknown", proxysupplier.WebshareBandwidth{}),
	}}, reg)

	got := bandwidthSeries(t, reg)
	const used, limit, age = "proxysupplier_webshare_pool_bandwidth_used_bytes", "proxysupplier_webshare_pool_bandwidth_limit_bytes", "proxysupplier_webshare_pool_bandwidth_sample_age_seconds"
	for name, want := range map[string]map[string]float64{
		used:  {"known": 1.14e12},
		limit: {"known": 5e12},
		age:   {"known": 42, "stale": 900},
	} {
		series := got[name]
		if len(series) != len(want) {
			t.Errorf("%s series = %v, want exactly %v", name, series, want)
			continue
		}
		for pool, v := range want {
			if series[pool] != v {
				t.Errorf("%s{pool=%q} = %v, want %v", name, pool, series[pool], v)
			}
		}
	}
	for _, name := range []string{used, limit, age} {
		if _, ok := got[name]["unknown"]; ok {
			t.Errorf("%s has a series for a pool with no reading; it must be absent, not zero", name)
		}
	}
}
