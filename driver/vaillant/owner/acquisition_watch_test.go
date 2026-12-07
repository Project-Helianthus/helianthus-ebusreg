package owner

import (
	"reflect"
	"testing"
)

func TestAcquisitionWatchSummaryMatchesShadowAfterScheduledReads(t *testing.T) {
	h := newVaillantPublicationHarness(t, "")
	a := &Acquisition{poller: h.poller}
	before := a.WatchSummary()
	a.EnqueueDiscoveryRefresh()
	h.drainTasks()
	want := a.poller.shadow.WatchSummary()
	got := a.WatchSummary()
	if want.Inventory.TotalEntries <= before.Inventory.TotalEntries || !reflect.DeepEqual(got, want) {
		t.Fatalf("watch inventory before discovery = %d, after = %d, cache = %d", before.Inventory.TotalEntries, got.Inventory.TotalEntries, want.Inventory.TotalEntries)
	}
	if len(got.Inventory.StateClasses) == 0 || got.LastUpdatedAt == nil {
		t.Fatalf("watch summary did not include observed state: %+v", got)
	}
	got.Inventory.StateClasses[0].Count++
	*got.LastUpdatedAt = got.LastUpdatedAt.AddDate(0, 0, 1)
	if current := a.WatchSummary(); !reflect.DeepEqual(current, want) {
		t.Fatalf("mutating the returned summary changed the cache summary: got %+v, want %+v", current, want)
	}
}
