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
