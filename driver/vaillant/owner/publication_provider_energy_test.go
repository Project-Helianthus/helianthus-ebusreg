package owner

import (
	"context"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
)

type registerProjectionHostSink struct {
	*recordingHostSink
	companion *energyMergeStore
	readAt    time.Time
}

func (s registerProjectionHostSink) ApplyLifetimeEnergyAt(channel, usage string, kwh float64, observedAt time.Time) {
	s.record("ApplyLifetimeEnergyAt", []any{channel, usage, kwh, observedAt}, nil)
	s.companion.Apply(energyLifetimeKey(channel, usage), kwh, energySourceRegister, observedAt)
}

func (s registerProjectionHostSink) ApplyWindowEnergyAt(channel, usage, period, label string, ref time.Time, kwh float64, observedAt time.Time) {
	s.record("ApplyWindowEnergyAt", []any{channel, usage, period, label, ref, kwh, observedAt}, nil)
	s.companion.Apply(energyWindowKey(channel, usage, period, label, ref), kwh, energySourceRegister, observedAt)
}

func (s registerProjectionHostSink) EnergyReadReference(context.Context) time.Time {
	return s.readAt
}

func TestRegisterCallbacksShareRetainedIngestionTime(t *testing.T) {
	zone := time.FixedZone("fixture", 3600)
	ingress := time.Date(2042, time.January, 1, 0, 0, 1, 125000000, zone)
	step := 1500 * time.Millisecond
	monthlyRef := ingress.Add(-3 * time.Second)
	yearlyRef := ingress.Add(250 * time.Millisecond)
	readAt := ingress.Add(10 * time.Second)
	sink := registerProjectionHostSink{&recordingHostSink{}, newEnergyMergeStore(), readAt}
	state := newRetainedSemanticState()
	state.hostSink = &hostSinkDelivery{sink: sink}
	clockCalls := 0
	state.SetEnergyClock(func() time.Time {
		sample := ingress.Add(time.Duration(clockCalls) * step)
		clockCalls++
		return sample
	})
	sink.calls = nil
	ledger := newVaillantSemanticPublication(state, nil, nil)

	accepted := []bool{
		ledger.applyLifetimeEnergy("gas", "heating", 102, time.Time{}),
		ledger.applyLifetimeEnergy("solar", "hot_water", 73.25, time.Time{}),
		ledger.applyWindowEnergy("electricity", "hot_water", "month", "current", monthlyRef, 102, time.Time{}),
		ledger.applyWindowEnergy("gas", "cooling", "year", "previous", yearlyRef, 214.5, time.Time{}),
	}
	for i, ok := range accepted {
		if !ok {
			t.Fatalf("register sample %d was rejected", i)
		}
	}
	calls, _ := sink.snapshot()
	assertHostSinkRecords(t, calls, []hostSinkRecord{
		{"ApplyLifetimeEnergyAt", []any{"gas", "heating", float64(102), ingress}},
		{"ApplyLifetimeEnergyAt", []any{"solar", "hot_water", 73.25, ingress.Add(step)}},
		{"ApplyWindowEnergyAt", []any{"electricity", "hot_water", "month", "current", monthlyRef, float64(102), ingress.Add(2 * step)}},
		{"ApplyWindowEnergyAt", []any{"gas", "cooling", "year", "previous", yearlyRef, 214.5, ingress.Add(3 * step)}},
	})

	driver := state.EnergyTotalsForRead(context.Background())
	companion := sink.companion.SnapshotWithContext(readAt, "")
	if driver == nil || companion == nil {
		t.Fatal("both projections must contain retained energy")
	}
	points := []struct {
		driverValues, companionValues []float64
		driverMeta, companionMeta     []output.EnergyPointMeta
		slot                          int
		kwh                           float64
	}{
		{driver.Gas.Climate.Yearly, companion.Gas.Climate.Yearly, driver.Gas.Climate.YearlyMeta, companion.Gas.Climate.YearlyMeta, 1, 102},
		{driver.Solar.DHW.Yearly, companion.Solar.DHW.Yearly, driver.Solar.DHW.YearlyMeta, companion.Solar.DHW.YearlyMeta, 1, 73.25},
		{driver.Electric.DHW.Monthly, companion.Electric.DHW.Monthly, driver.Electric.DHW.MonthlyMeta, companion.Electric.DHW.MonthlyMeta, 0, 102},
		{driver.Gas.Climate.Yearly, companion.Gas.Climate.Yearly, driver.Gas.Climate.YearlyMeta, companion.Gas.Climate.YearlyMeta, 0, 214.5},
	}
	for i, point := range points {
		observedAt := ingress.Add(time.Duration(i) * step)
		for _, projection := range []struct {
			name   string
			values []float64
			meta   []output.EnergyPointMeta
		}{
			{"driver", point.driverValues, point.driverMeta},
			{"companion", point.companionValues, point.companionMeta},
		} {
			if len(projection.values) != 2 || len(projection.meta) != 2 {
				t.Fatalf("%s sample %d: want two slots, got %+v", projection.name, i, projection)
			}
			meta := projection.meta[point.slot]
			if projection.values[point.slot] != point.kwh || meta.Provenance != output.EnergyProvenanceRegister ||
				meta.AgeSeconds != readAt.Sub(observedAt).Seconds() || meta.LastObservedUTC != observedAt.UTC().Format(time.RFC3339) {
				t.Fatalf("%s sample %d at %v: got %v kWh with %+v, want %v kWh observed at %v",
					projection.name, i, readAt, projection.values[point.slot], meta, point.kwh, observedAt)
			}
		}
	}
	if clockCalls != len(points) {
		t.Fatalf("clock sampled %d times, want one sample per register", clockCalls)
	}
}

func TestRegisterCallbackSharesWallClockFallback(t *testing.T) {
	state := newRetainedSemanticState()
	state.hostSink = &hostSinkDelivery{sink: &recordingHostSink{}}
	state.SetEnergyClock(func() time.Time { return time.Time{} })
	key := energyLifetimeKey("gas", "climate")
	var observedAt time.Time
	accepted := state.applyEnergyFromRegister(key, 102, func(_ HostSink, at time.Time) {
		if rev := state.energyMerge.Revision(); rev != 0 {
			t.Errorf("merge revision during callback = %d, want 0", rev)
		}
		observedAt = at
	})
	if point := state.energyMerge.points[key]; !accepted || observedAt.IsZero() || point.IngestAt != observedAt {
		t.Fatalf("register accepted = %t, retained time = %v, callback time = %v", accepted, point.IngestAt, observedAt)
	}
}
