package promx

import (
	"github.com/baditaflorin/go-common/proxysupplier"
	"github.com/prometheus/client_golang/prometheus"
)

// WebshareMultiCollectors exposes health for each named account-plan pool.
// Labels are validated, bounded configuration IDs/classes; credentials,
// plan IDs, key paths, and exit addresses are never metric labels.
//
// Metrics exposed:
//
//	proxysupplier_webshare_pool_default{service,pool,account,class}
//	proxysupplier_webshare_pool_size{service,pool,account,class}
//	proxysupplier_webshare_pool_eligible{service,pool,account,class}
//	proxysupplier_webshare_pool_in_cooldown{service,pool,account,class}
//	proxysupplier_webshare_pool_refresh_total{service,pool,account,class,result}
//	proxysupplier_webshare_pool_refresh_consecutive_failures{service,pool,account,class}
//	proxysupplier_webshare_pool_last_refresh_age_seconds{service,pool,account,class}
//	proxysupplier_webshare_pool_bandwidth_used_bytes{service,pool,account,class}
//	proxysupplier_webshare_pool_bandwidth_limit_bytes{service,pool,account,class}
//	proxysupplier_webshare_pool_bandwidth_sample_age_seconds{service,pool,account,class}
//	proxysupplier_webshare_pool_spent{service,pool,account,class}
//	proxysupplier_webshare_pool_below_reserve{service,pool,account,class}
//
// The three bandwidth gauges are the quota of the pool's plan, read from the Webshare account
// API (see proxysupplier.WebshareBandwidth). A series is ABSENT, never zero, while the reading
// cannot be trusted: used and limit while the plan is not active, its limit is 0 or the sample is
// stale; the sample age while there is no sample or the plan is not active or has no limit. Across
// replicas use max by (pool): every replica reads the same account figure, and the freshest
// replica's is the highest used.
type WebshareMultiCollectors struct {
	service                                             string
	supplier                                            proxysupplier.Supplier
	poolDefault, poolSize, poolEligible, poolInCooldown *prometheus.Desc
	refreshTotal, refreshConsecutive, refreshAge        *prometheus.Desc
	bandwidthUsed, bandwidthLimit, bandwidthAge         *prometheus.Desc
	spent, belowReserve                                 *prometheus.Desc
	network                                             webshareNetworkDescs
}

// NewWebshareMultiCollectors registers per-pool catalog/cooldown health on
// reg. A nil registerer uses the shared promx registry.
func NewWebshareMultiCollectors(supplier proxysupplier.Supplier, reg prometheus.Registerer) *WebshareMultiCollectors {
	if reg == nil {
		reg = Registry()
	}
	labels := []string{"service", "pool", "account", "class"}
	c := &WebshareMultiCollectors{
		service: ServiceID(), supplier: supplier,
		poolDefault:        prometheus.NewDesc("proxysupplier_webshare_pool_default", "1 when a named DC pool is pinned as the process default route.", labels, nil),
		poolSize:           prometheus.NewDesc("proxysupplier_webshare_pool_size", "Total proxy IPs loaded by a named Webshare pool.", labels, nil),
		poolEligible:       prometheus.NewDesc("proxysupplier_webshare_pool_eligible", "Proxy IPs currently eligible for selection by a named Webshare pool.", labels, nil),
		poolInCooldown:     prometheus.NewDesc("proxysupplier_webshare_pool_in_cooldown", "Proxy IPs currently cooling down in a named Webshare pool.", labels, nil),
		refreshTotal:       prometheus.NewDesc("proxysupplier_webshare_pool_refresh_total", "Catalog refreshes by result for a named Webshare pool.", []string{"service", "pool", "account", "class", "result"}, nil),
		refreshConsecutive: prometheus.NewDesc("proxysupplier_webshare_pool_refresh_consecutive_failures", "Catalog refresh failures in a row for a named Webshare pool.", labels, nil),
		refreshAge:         prometheus.NewDesc("proxysupplier_webshare_pool_last_refresh_age_seconds", "Seconds since a named Webshare pool last refreshed successfully; -1 means never.", labels, nil),
		bandwidthUsed: prometheus.NewDesc("proxysupplier_webshare_pool_bandwidth_used_bytes",
			"Bytes of bandwidth used in the current renewal term by the plan of a named Webshare pool (Webshare /stats/aggregate/ bandwidth_total). It counts the whole account's traffic on that plan, not only this service's. Absent while the plan is not active, its limit is 0 or the sample is stale; never 0 for unknown.", labels, nil),
		bandwidthLimit: prometheus.NewDesc("proxysupplier_webshare_pool_bandwidth_limit_bytes",
			"Bandwidth the plan of a named Webshare pool allows per renewal term, in bytes: Webshare's bandwidth_limit, whose GB is 2^30 bytes. Absent while the plan is not active, its limit is 0 or the sample is stale.", labels, nil),
		bandwidthAge: prometheus.NewDesc("proxysupplier_webshare_pool_bandwidth_sample_age_seconds",
			"Seconds since the used-bandwidth sample of a named Webshare pool was read. It keeps growing while polls fail, after used and limit have disappeared (about 6 minutes). Absent until the first sample and while the plan is not active or has no limit.", labels, nil),
		spent:        prometheus.NewDesc("proxysupplier_webshare_pool_spent", "1 while the proxy of a named Webshare pool has recently answered 402 (plan spent or unusable), so the pool is only a last resort.", labels, nil),
		belowReserve: prometheus.NewDesc("proxysupplier_webshare_pool_below_reserve", "1 while a pool priority or reserve is configured and the plan's quota reading leaves no more than the named pool's reserve, so other pools are used first. 0 without a trusted reading.", labels, nil),
		network:      newWebshareNetworkDescs(),
	}
	reg.MustRegister(c)
	return c
}

func (c *WebshareMultiCollectors) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.poolDefault
	ch <- c.poolSize
	ch <- c.poolEligible
	ch <- c.poolInCooldown
	ch <- c.refreshTotal
	ch <- c.refreshConsecutive
	ch <- c.refreshAge
	ch <- c.bandwidthUsed
	ch <- c.bandwidthLimit
	ch <- c.bandwidthAge
	ch <- c.spent
	ch <- c.belowReserve
	c.network.describe(ch)
}

func (c *WebshareMultiCollectors) Collect(ch chan<- prometheus.Metric) {
	for _, state := range proxysupplier.WebsharePoolsSnapshot(c.supplier) {
		labels := []string{c.service, state.PoolID, state.AccountID, string(state.Class)}
		if state.Default {
			ch <- prometheus.MustNewConstMetric(c.poolDefault, prometheus.GaugeValue, 1, labels...)
		}
		ch <- prometheus.MustNewConstMetric(c.poolSize, prometheus.GaugeValue, float64(state.Total), labels...)
		ch <- prometheus.MustNewConstMetric(c.poolEligible, prometheus.GaugeValue, float64(state.Eligible), labels...)
		ch <- prometheus.MustNewConstMetric(c.poolInCooldown, prometheus.GaugeValue, float64(state.InCooldown), labels...)
		ch <- prometheus.MustNewConstMetric(c.refreshTotal, prometheus.CounterValue, float64(state.RefreshSuccesses), append(labels, "ok")...)
		ch <- prometheus.MustNewConstMetric(c.refreshTotal, prometheus.CounterValue, float64(state.RefreshFailures), append(labels, "error")...)
		ch <- prometheus.MustNewConstMetric(c.refreshConsecutive, prometheus.GaugeValue, float64(state.ConsecutiveRefreshFailures), labels...)
		ch <- prometheus.MustNewConstMetric(c.refreshAge, prometheus.GaugeValue, state.LastRefreshAgeSeconds, labels...)
		ch <- prometheus.MustNewConstMetric(c.spent, prometheus.GaugeValue, boolGauge(state.Spent), labels...)
		ch <- prometheus.MustNewConstMetric(c.belowReserve, prometheus.GaugeValue, boolGauge(state.BelowReserve), labels...)
		if bw := state.Bandwidth; bw.Known {
			ch <- prometheus.MustNewConstMetric(c.bandwidthUsed, prometheus.GaugeValue, bw.UsedBytes, labels...)
			ch <- prometheus.MustNewConstMetric(c.bandwidthLimit, prometheus.GaugeValue, bw.LimitBytes, labels...)
		}
		if bw := state.Bandwidth; bw.HasSample {
			ch <- prometheus.MustNewConstMetric(c.bandwidthAge, prometheus.GaugeValue, bw.SampleAgeSeconds, labels...)
		}
	}
	c.network.collect(ch, c.service, proxysupplier.WebshareNetworkSnapshotFor(c.supplier))
}

// boolGauge is the value of a 0/1 gauge.
func boolGauge(v bool) float64 {
	if v {
		return 1
	}
	return 0
}
