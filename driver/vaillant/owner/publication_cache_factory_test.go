package owner

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
)

type cacheFactoryObserver struct {
	observe func(string, any)
	save    func(output.SemanticCacheSnapshot) error
}

func (o cacheFactoryObserver) ObservePublication(kind string, payload any) {
	if o.observe != nil {
		o.observe(kind, payload)
	}
}

func (o cacheFactoryObserver) Save(snapshot output.SemanticCacheSnapshot) error {
	return o.save(snapshot)
}

func TestAcquisitionPersistsLiveCacheWithObserver(t *testing.T) {
	path := filepath.Join(t.TempDir(), "semantic.json")
	store := output.NewSemanticCacheStore(path, t.Logf)
	var observed []float64
	observer := cacheFactoryObserver{save: func(snapshot output.SemanticCacheSnapshot) error {
		if snapshot.DHW == nil || snapshot.DHW.State.CurrentTempC == nil {
			t.Fatalf("observer did not receive hot water: %+v", snapshot)
		}
		saved, ok := store.Load()
		if !ok || !output.DhwEquals(snapshot.DHW, saved.DHW) {
			t.Fatalf("saved hot water = %+v, observer received %+v", saved.DHW, snapshot.DHW)
		}
		observed = append(observed, *snapshot.DHW.State.CurrentTempC)
		return errors.New("synthetic observer error")
	}}
	acquired := NewAcquisition(Config{SemanticCachePath: path, SteppedPassObserver: observer}, Substrate{})
	p := acquired.poller
	for _, temp := range []float64{41, 44} {
		p.dhw = &vaillantDhwSnapshot{CurrentTempC: &temp}
		p.publishDHW(semanticSnapshotSourceCache)
		p.publishDHW(semanticSnapshotSourceLive)
	}
	if want := []float64{41, 44}; !reflect.DeepEqual(observed, want) {
		t.Fatalf("observed saves = %v, want %v", observed, want)
	}
}

func TestAcquisitionStartsWithoutCacheOnMissingOrInvalidFile(t *testing.T) {
	for _, input := range []struct {
		name string
		data []byte
	}{
		{name: "missing"},
		{name: "invalid", data: []byte("{")},
	} {
		t.Run(input.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "semantic.json")
			if input.data != nil {
				if err := os.WriteFile(path, input.data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			acquired := NewAcquisition(Config{SemanticCachePath: path}, Substrate{})
			view, p := acquired.RetainedView(), acquired.poller
			if len(view.Zones()) != 0 || view.DHW() != nil || view.BoilerStatus() != nil ||
				len(p.zones) != 0 || p.dhw != nil || p.boiler != nil {
				t.Fatal("unloadable file seeded the retained view or poller")
			}
			if !publicationOwner(p).persistsCache() {
				t.Fatal("unloadable file disabled future saves")
			}
		})
	}
}

func TestAcquisitionWithoutCacheOrObserverHasNoPersister(t *testing.T) {
	acquired := NewAcquisition(Config{}, Substrate{})
	if publicationOwner(acquired.poller).persistsCache() {
		t.Fatal("acquisition without cache or observer has a persister")
	}
}

// TestAcquisitionCacheOmitsTheFlowOfAnOwnedAdmission pins the persisted boiler record: a flow value
// published under an owned admission lifetime is never saved, even while that admission is live and
// whichever field triggers the save, so a replacement start with the same store shows none of it before it
// reads. The operating view keeps the live value, every other boiler field, the zones and hot water are
// saved, and a record without an admission lifetime keeps its flow in the file as before.
func TestAcquisitionCacheOmitsTheFlowOfAnOwnedAdmission(t *testing.T) {
	path := filepath.Join(t.TempDir(), "semantic.json")
	store := output.NewSemanticCacheStore(path, t.Logf)
	first := NewAcquisition(Config{SemanticCachePath: path}, Substrate{})
	owner := publicationOwner(first.poller)
	flow, returnTemp := 54.5, 31.5
	live := func() bool { return false }
	if !owner.publishBoilerStatusView(&vaillantBoilerSnapshot{FlowTemperatureC: &flow, ReturnTemperatureC: &returnTemp}, semanticSnapshotSourceLive, live) {
		t.Fatal("boiler snapshot not published")
	}
	owner.persistCache(nil)
	if status := first.RetainedView().BoilerStatus(); status == nil || status.State.FlowTemperatureC == nil || *status.State.FlowTemperatureC != flow {
		t.Fatalf("live view = %#v; want the owned flow while its admission lives", status)
	}
	assertSaved := func(stage string) {
		t.Helper()
		saved, ok := store.Load()
		if !ok || saved.Boiler == nil {
			t.Fatalf("%s: no saved boiler record", stage)
		}
		if saved.Boiler.State.FlowTemperatureC != nil {
			t.Fatalf("%s: saved flow = %v; want none", stage, *saved.Boiler.State.FlowTemperatureC)
		}
		if saved.Boiler.State.ReturnTemperatureC == nil || *saved.Boiler.State.ReturnTemperatureC != returnTemp {
			t.Fatalf("%s: saved return temperature = %v; want %v", stage, saved.Boiler.State.ReturnTemperatureC, returnTemp)
		}
	}
	assertSaved("boiler publication")

	// A save triggered by another field persists the same detached record.
	hotWater := 45.5
	first.poller.dhw = &vaillantDhwSnapshot{CurrentTempC: &hotWater}
	first.poller.publishDHW(semanticSnapshotSourceLive)
	assertSaved("hot water publication")
	if saved, _ := store.Load(); saved.DHW == nil || saved.DHW.State.CurrentTempC == nil || *saved.DHW.State.CurrentTempC != hotWater {
		t.Fatalf("saved hot water = %#v; want %v", saved.DHW, hotWater)
	}
	if status := first.RetainedView().BoilerStatus(); status == nil || status.State.FlowTemperatureC == nil {
		t.Fatal("saving changed the live view")
	}

	// A replacement start on the same store, with nothing read yet, has no flow and keeps the rest.
	second := NewAcquisition(Config{SemanticCachePath: path}, Substrate{})
	if status := second.RetainedView().BoilerStatus(); status == nil || status.State.FlowTemperatureC != nil ||
		status.State.ReturnTemperatureC == nil || *status.State.ReturnTemperatureC != returnTemp {
		t.Fatalf("replacement view = %#v; want return temperature without flow", status)
	}
	if second.poller.boiler != nil && second.poller.boiler.FlowTemperatureC != nil {
		t.Fatal("replacement poller was hydrated with the owned flow")
	}
	// A fresh eligible publication of the replacement carries the new value again.
	fresh := 51.0
	next := publicationOwner(second.poller)
	next.publishBoilerStatusView(&vaillantBoilerSnapshot{FlowTemperatureC: &fresh, ReturnTemperatureC: &returnTemp}, semanticSnapshotSourceLive, live)
	if status := second.RetainedView().BoilerStatus(); status == nil || status.State.FlowTemperatureC == nil || *status.State.FlowTemperatureC != fresh {
		t.Fatalf("fresh view = %#v; want %v", status, fresh)
	}
}

func TestAcquisitionCacheKeepsTheFlowWithoutAnAdmissionLifetime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "semantic.json")
	acquired := NewAcquisition(Config{SemanticCachePath: path}, Substrate{})
	flow := 54.5
	owner := publicationOwner(acquired.poller)
	owner.publishBoilerStatusView(&vaillantBoilerSnapshot{FlowTemperatureC: &flow}, semanticSnapshotSourceLive, nil)
	owner.persistCache(nil)
	saved, ok := output.NewSemanticCacheStore(path, t.Logf).Load()
	if !ok || saved.Boiler == nil || saved.Boiler.State.FlowTemperatureC == nil || *saved.Boiler.State.FlowTemperatureC != flow {
		t.Fatalf("saved boiler = %#v; want the untied flow kept", saved.Boiler)
	}
}
