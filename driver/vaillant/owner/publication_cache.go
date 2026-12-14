package owner

import (
	"errors"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
)

type combinedCachePersister struct {
	store    *output.SemanticCacheStore
	observer output.SemanticCachePersister
}

func (p combinedCachePersister) Save(snapshot output.SemanticCacheSnapshot) error {
	return errors.Join(p.store.Save(snapshot), p.observer.Save(snapshot))
}

func acquisitionCachePersister(store *output.SemanticCacheStore, observer output.SemanticCachePersister) output.SemanticCachePersister {
	if store == nil {
		return observer
	}
	if observer == nil {
		return store
	}
	return combinedCachePersister{store: store, observer: observer}
}

func preloadSemanticCache(state *retainedSemanticState, cacheStore *output.SemanticCacheStore) (VaillantCacheHydration, bool) {
	if state == nil || cacheStore == nil {
		return VaillantCacheHydration{}, false
	}
	snapshot, ok := cacheStore.Load()
	if !ok {
		return VaillantCacheHydration{}, false
	}
	if len(snapshot.Zones) > 0 {
		state.SetZonesFromCache(snapshot.Zones)
	}
	if snapshot.DHW != nil {
		state.SetDHWFromCache(snapshot.DHW)
	}
	if snapshot.Boiler != nil {
		state.SetBoilerStatusFromCache(snapshot.Boiler)
	}
	return cacheHydrationFromSnapshot(snapshot), true
}

func cacheHydrationFromSnapshot(snapshot output.SemanticCacheSnapshot) VaillantCacheHydration {
	native := output.CacheHydrationFromSnapshot(snapshot)
	hydration := VaillantCacheHydration{persistedAt: native.PersistedAt}
	if native.Zones != nil {
		hydration.zones = make([]*vaillantZoneSnapshot, 0, len(native.Zones))
		for _, zone := range native.Zones {
			hydration.zones = append(hydration.zones, ownerZoneSnapshot(zone))
		}
	}
	hydration.dhw = ownerDhwSnapshot(native.Dhw)
	if native.Boiler != nil {
		hydration.boiler = (*vaillantBoilerSnapshot)(native.Boiler)
	}
	return hydration
}

func (o *vaillantSemanticPublication) persistsCache() bool {
	return o.cache != nil
}

func (o *vaillantSemanticPublication) persistCache(overlays map[byte]vaillantZoneCacheOverlay) {
	native := make(map[byte]output.NativeZoneCacheOverlay, len(overlays))
	for instance, overlay := range overlays {
		native[instance] = output.NativeZoneCacheOverlay{
			CurrentTempC:         overlay.currentTempC,
			HumidityPct:          overlay.humidityPct,
			RoomMappingRaw:       overlay.roomMappingRaw,
			AssociatedCircuitRaw: overlay.associatedCircuitRaw,
		}
	}
	_ = o.cache.Save(output.SemanticCacheSnapshot{
		Zones:  output.CacheZones(o.state.Zones(), native),
		DHW:    o.state.DHW(),
		Boiler: o.state.boilerForCache(),
	})
}
