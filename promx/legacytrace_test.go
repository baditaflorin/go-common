package promx

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

func TestLegacyTraceCollectorsExposeBoundedOutcomes(t *testing.T) {
	reg := prometheus.NewRegistry()
	NewLegacyTraceCollectors(reg)
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]int{}
	outcomes := map[string]bool{}
	for _, family := range families {
		names[family.GetName()] = len(family.Metric)
		if family.GetName() == "fleet_safehttp_trace_terminal_total" {
			for _, metric := range family.Metric {
				if len(metric.Label) != 1 || metric.Label[0].GetName() != "outcome" {
					t.Fatalf("unexpected labels: %+v", metric.Label)
				}
				outcomes[metric.Label[0].GetValue()] = true
			}
		}
	}
	for _, outcome := range []string{"accepted", "rejected", "failed", "invalid", "unconfirmed"} {
		if !outcomes[outcome] {
			t.Errorf("outcome %s missing from %+v", outcome, outcomes)
		}
	}
	for name, want := range map[string]int{
		"fleet_safehttp_trace_admitted_total": 1,
		"fleet_safehttp_trace_dropped_total":  1,
		"fleet_safehttp_trace_terminal_total": 5,
		"fleet_safehttp_trace_in_flight":      1,
	} {
		if names[name] != want {
			t.Errorf("%s: %d series, want %d", name, names[name], want)
		}
	}
}
