package driver

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

func TestFactoryWatchSummaryReturnsInstanceCacheSnapshot(t *testing.T) {
	built, session, wire := constructSteppedPassFixtureWithOptions(t, json.RawMessage(`{"observe_first":true,"passive_state_direct_apply":true}`))
	steps := built.(*instance)
	factory := steps.factory
	if _, err := factory.WatchSummary("unknown"); err == nil {
		t.Fatal("WatchSummary accepted an unknown instance")
	}
	if _, err := factory.WatchSummary(steps.key); err == nil {
		t.Fatal("WatchSummary accepted an unstarted instance")
	}
	steps.HoldPolling()
	steps.SetPollTiming(nil, func(_ context.Context, _ time.Duration) bool { return true })
	startSteppedPassFixture(t, built, session)
	before, err := factory.WatchSummary(steps.key)
	if err != nil {
		t.Fatal(err)
	}
	runCacheDiscovery(t, steps, wire)
	drainRetainedCalls(t, steps)
	got, err := factory.WatchSummary(steps.key)
	want := steps.acquired.WatchSummary()
	if err != nil || got.Inventory.TotalEntries <= before.Inventory.TotalEntries || !reflect.DeepEqual(got, want) {
		t.Fatalf("WatchSummary after discovery = %+v, %v, want %+v", got, err, want)
	}
	if len(got.Inventory.StateClasses) == 0 {
		t.Fatal("summary did not include state classes")
	}
	t.Logf("watch inventory count after scheduled reads: %d", got.Inventory.TotalEntries)
	got.Inventory.StateClasses[0].Count++
	again, err := factory.WatchSummary(steps.key)
	if err != nil || !reflect.DeepEqual(again, want) {
		t.Fatalf("WatchSummary after modifying a snapshot = %+v, %v, want %+v", again, err, want)
	}
}
