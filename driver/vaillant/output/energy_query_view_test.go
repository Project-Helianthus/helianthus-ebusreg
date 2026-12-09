package output

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

type energyQueryTestSource struct {
	ViewSource
	totals *EnergyTotals
}

func (s energyQueryTestSource) EnergyTotals() *EnergyTotals { return s.totals }

func TestEnergyQueryViewPreservesPresence(t *testing.T) {
	observedAt := time.Date(2041, time.February, 3, 4, 5, 6, 0, time.UTC)
	readAt := observedAt
	unobserved := EnergyPointMeta{FreshnessState: EnergyFreshnessStateNeverSeen, Provenance: EnergyProvenanceNone}
	observed := EnergyPointMeta{
		FreshnessState: EnergyFreshnessStateFresh, Provenance: EnergyProvenanceRegister,
		LastObservedUTC: observedAt.Format(time.RFC3339), AgeSeconds: readAt.Sub(observedAt).Seconds(),
	}
	totals := &EnergyTotals{Gas: EnergyChannel{
		DHW: EnergySeries{TodayMeta: unobserved},
		Climate: EnergySeries{
			Today: 3.75, TodayMeta: observed,
			Monthly: []float64{1.25, 2.5}, Yearly: []float64{0, 3.75},
			YearlyMeta: []EnergyPointMeta{unobserved, observed},
		},
	}}
	registry := registerTestQueryView(t, energyQueryTestSource{totals: totals})
	doc, err := registry.readers["query.energy_totals"](context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := decodeRecorded[map[string]map[string]json.RawMessage](t, doc)
	wants := map[string]string{
		"dhw": `{
			"today": 0, "monthly": [], "yearly": [], "monthly_meta": null, "yearly_meta": null,
			"today_meta": {"age_seconds": null, "last_observed_utc": null, "freshness_state": "never_seen", "provenance": "none", "stale": false}
		}`,
		"climate": `{
			"today": 3.75, "monthly": [1.25, 2.5], "yearly": [0, 3.75], "monthly_meta": null,
			"today_meta": {"age_seconds": 0, "last_observed_utc": "2041-02-03T04:05:06Z", "freshness_state": "fresh", "provenance": "register", "stale": false},
			"yearly_meta": [
				{"age_seconds": null, "last_observed_utc": null, "freshness_state": "never_seen", "provenance": "none", "stale": false},
				{"age_seconds": 0, "last_observed_utc": "2041-02-03T04:05:06Z", "freshness_state": "fresh", "provenance": "register", "stale": false}
			]
		}`,
	}
	for usage, want := range wants {
		series := got["gas"][usage]
		if !reflect.DeepEqual(decodeRecorded[any](t, series), decodeRecorded[any](t, []byte(want))) {
			t.Errorf("gas.%s = %s, want %s", usage, series, want)
		}
	}
}
