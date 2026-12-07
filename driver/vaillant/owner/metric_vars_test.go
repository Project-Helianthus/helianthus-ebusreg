package owner

import (
	"expvar"
	"fmt"
	"testing"
)

func TestMetricVarsReusePublished(t *testing.T) {
	checkPublishedMetrics(t, metricMap, expvar.NewMap, func(v *expvar.Map) { v.Add("fixture", 7) }, []string{
		"semantic_read_breaker_transitions_total",
		"semantic_read_breaker_suppressed_total",
		"semantic_zone_presence_transitions_total",
		"semantic_regulator_transitions_total",
		"semantic_b524_width_mismatch_total",
		"semantic_startup_phase_transitions_total",
		"semantic_energy_merges_total",
		"semantic_energy_rejections_total",
		"energy_broadcast_selectors",
		"energy_broadcast_freshness_transitions_total",
		"ebus_adapter_info_queries_total",
	})
	checkPublishedMetrics(t, metricInt, expvar.NewInt, func(v *expvar.Int) { v.Set(9) }, []string{
		"semantic_zone_count",
		"semantic_dhw_stale_expiry_total",
		"semantic_dhw_updates_total",
		"semantic_cache_epoch",
		"semantic_live_epoch",
		"ebus_adapter_info_supported",
		"ebus_adapter_info_health",
	})
	checkPublishedMetrics(t, metricString, expvar.NewString, func(v *expvar.String) { v.Set("fixture") }, []string{
		"semantic_regulator_state",
		"semantic_startup_current_phase",
	})
	checkPublishedMetrics(t, metricFloat, expvar.NewFloat, func(v *expvar.Float) { v.Set(1.25) }, []string{
		"ebus_adapter_temperature_celsius",
		"ebus_adapter_supply_voltage_millivolts",
		"ebus_adapter_bus_voltage_max_decivolts",
		"ebus_adapter_bus_voltage_min_decivolts",
		"ebus_adapter_wifi_rssi_dbm",
		"ebus_adapter_restart_count",
	})
}

func checkPublishedMetrics[T interface {
	expvar.Var
	comparable
}](t *testing.T, lookup, publish func(string) T, seed func(T), names []string) {
	t.Helper()
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			// A file-list test run has no owner package initializers.
			published := expvar.Get(name)
			if published == nil {
				fixture := publish(name)
				seed(fixture)
				published = fixture
			}
			want, ok := published.(T)
			if !ok {
				t.Fatalf("published %q has type %T", name, published)
			}
			value := want.String()
			got := lookup(name)
			if got != want || expvar.Get(name) != want {
				t.Fatalf("lookup did not reuse the published variable for %q", name)
			}
			if got.String() != value {
				t.Fatalf("value for %q = %s, want %s", name, got.String(), value)
			}
		})
	}
}

func TestMetricVarsPublishMissing(t *testing.T) {
	for _, tc := range []struct {
		kind   string
		create func(string) expvar.Var
		zero   string
	}{
		{"map", func(name string) expvar.Var { return metricMap(name) }, "{}"},
		{"int", func(name string) expvar.Var { return metricInt(name) }, "0"},
		{"string", func(name string) expvar.Var { return metricString(name) }, `""`},
		{"float", func(name string) expvar.Var { return metricFloat(name) }, "0"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			var name string
			for suffix := 0; ; suffix++ {
				name = fmt.Sprintf("%s/%d", t.Name(), suffix)
				if expvar.Get(name) == nil {
					break
				}
			}
			got := tc.create(name)
			if got == nil || expvar.Get(name) != got {
				t.Fatalf("creation did not publish the returned variable for %q", name)
			}
			if value := got.String(); value != tc.zero {
				t.Fatalf("initial value for %q = %s, want %s", name, value, tc.zero)
			}
		})
	}
}
