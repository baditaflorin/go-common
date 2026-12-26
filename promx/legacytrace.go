package promx

import (
	"github.com/baditaflorin/go-common/safehttp"
	"github.com/prometheus/client_golang/prometheus"
)

// LegacyTraceCollectors exports the resource and terminal outcomes of the
// optional safehttp legacy trace sender. No caller/target/path labels are used.
type LegacyTraceCollectors struct{}

func NewLegacyTraceCollectors(reg prometheus.Registerer) *LegacyTraceCollectors {
	c := &LegacyTraceCollectors{}
	if reg == nil {
		return c
	}
	for _, m := range []struct {
		name, help string
		read       func(safehttp.TraceEmissionStats) uint64
	}{
		{"fleet_safehttp_trace_admitted_total", "Legacy trace emissions admitted to the bounded sender.", func(s safehttp.TraceEmissionStats) uint64 { return s.Admitted }},
		{"fleet_safehttp_trace_dropped_total", "Legacy trace emissions dropped before admission due to capacity or shutdown.", func(s safehttp.TraceEmissionStats) uint64 { return s.Dropped }},
	} {
		_ = reg.Register(prometheus.NewCounterFunc(prometheus.CounterOpts{Name: m.name, Help: m.help}, func() float64 {
			return float64(m.read(safehttp.TraceEmissionSnapshot()))
		}))
	}
	for _, m := range []struct {
		outcome string
		read    func(safehttp.TraceEmissionStats) uint64
	}{
		{"accepted", func(s safehttp.TraceEmissionStats) uint64 { return s.Accepted }},
		{"rejected", func(s safehttp.TraceEmissionStats) uint64 { return s.Rejected }},
		{"failed", func(s safehttp.TraceEmissionStats) uint64 { return s.Failed }},
		{"invalid", func(s safehttp.TraceEmissionStats) uint64 { return s.Invalid }},
		{"unconfirmed", func(s safehttp.TraceEmissionStats) uint64 { return s.Unconfirmed }},
	} {
		_ = reg.Register(prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "fleet_safehttp_trace_terminal_total", Help: "Admitted legacy trace emissions by terminal outcome.",
			ConstLabels: prometheus.Labels{"outcome": m.outcome},
		}, func() float64 { return float64(m.read(safehttp.TraceEmissionSnapshot())) }))
	}
	_ = reg.Register(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "fleet_safehttp_trace_in_flight", Help: "Legacy trace emissions currently in flight.",
	}, func() float64 { return float64(safehttp.TraceEmissionSnapshot().InFlight) }))
	return c
}
