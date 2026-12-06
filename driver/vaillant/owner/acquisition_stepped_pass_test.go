package owner

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

func TestSteppedObserverReceivesHubPayloadsInOrder(t *testing.T) {
	type event struct {
		kind    string
		payload any
	}
	var got []event
	observer := cacheFactoryObserver{observe: func(kind string, payload any) {
		got = append(got, event{kind, payload})
	}}
	acquired := NewAcquisition(Config{SteppedPassObserver: observer}, Substrate{})
	hub := publicationOwner(acquired.poller).events.(*publicationHub)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waterUpdates, err := hub.SubscribeDHW(ctx)
	if err != nil {
		t.Fatal(err)
	}
	zone := output.Zone{ID: "zone-2"}
	waterTemp, boilerTemp := 45.5, 36.0
	water := &output.DhwStatus{State: output.DhwState{CurrentTempC: &waterTemp}}
	energy := &output.EnergyTotals{RegisterDirections: []output.EnergyDirection{{}}}
	boiler := &output.BoilerStatus{State: output.BoilerState{FlowTemperatureC: &boilerTemp}}
	radio := []output.RadioDevice{{Group: 3, Instance: 2}}
	hub.PublishZoneUpdate(zone)
	hub.PublishDHWUpdate(water)
	hub.PublishEnergyUpdate(energy)
	hub.PublishBoilerStatusUpdate(boiler)
	hub.PublishRadioDevicesUpdate(radio)
	hub.PublishDHWUpdate(nil)
	want := []event{{"zone", zone}, {"dhw", water}, {"energy", energy}, {"boiler", boiler}, {"radio_devices", radio}, {"dhw", (*output.DhwStatus)(nil)}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("observer hub updates = %+v, want %+v", got, want)
	}
	select {
	case update := <-waterUpdates:
		if !reflect.DeepEqual(update, water) {
			t.Fatalf("hot-water subscriber received %+v, want %+v", update, water)
		}
	default:
		t.Fatal("hot-water subscriber missed the update")
	}
	select {
	case update := <-waterUpdates:
		t.Fatalf("hot-water subscriber received an extra update: %+v", update)
	default:
	}
}

func TestSteppedPassUsesSuppliedClock(t *testing.T) {
	cfg := Config{ObserveFirstEnabled: true, PassiveStateDirectApply: true}
	acquired := NewAcquisition(cfg, Substrate{})
	p := acquired.poller
	originalShadow := p.shadow
	now := time.Date(2040, time.March, 4, 12, 0, 0, 0, time.UTC)
	acquired.PrepareSteppedPass(context.Background(), func() time.Time { return now }, nil)
	if !p.now().Equal(now) {
		t.Fatal("poller did not read the supplied clock")
	}
	if got := publicationOwner(p).state.EnergyReferenceTime(); !got.Equal(now) {
		t.Fatalf("energy reference = %v, want %v", got, now)
	}
	if err := p.tasks.submit(semanticTaskPriorityLow, func(context.Context) {}); err != nil {
		t.Fatal(err)
	}
	if got := p.tasks.queue[0].enqueuedAt; !got.Equal(now) {
		t.Fatalf("task enqueue time = %v, want %v", got, now)
	}
	if p.shadow == originalShadow || !reflect.DeepEqual(p.shadow.FeatureFlags().State(), originalShadow.FeatureFlags().State()) {
		t.Fatal("shadow cache was not replaced with the same feature flags")
	}
	assertSteppedPassReadClock(t, p, &now)
}

func assertSteppedPassReadClock(t *testing.T, p *vaillantSemanticPoller, now *time.Time) {
	t.Helper()
	ctx := context.Background()
	key := engine.NewB509WatchKey(0x08, boilerB509FlowTemperature)
	maxAge := p.prepareSemanticReadWatch(key)
	if write := p.shadow.Write(engine.ShadowWrite{
		Key: key, Source: engine.ShadowWriteSourcePassive, Confidence: engine.ShadowConfidenceHigh,
		Value: []byte{7}, ObservedAt: *now,
	}); !write.Accepted {
		t.Fatalf("shadow write rejected: %s", write.Reason)
	}
	if got := p.shadow.Lookup(key, maxAge); !got.Eligible {
		t.Fatal("shadow rejected a value fresh on the supplied clock")
	}
	fetches := 0
	fetch := func(context.Context) ([]byte, error) {
		fetches++
		return []byte{9}, nil
	}
	if value, err := p.scheduler.GetWatch(ctx, key, maxAge, fetch); err != nil || len(value) != 1 || value[0] != 7 || fetches != 0 {
		t.Fatalf("poll scheduler did not use the replacement shadow: %v, %v, %d fetches", value, err, fetches)
	}
	if _, err := p.scheduler.Get(ctx, "clock", time.Second, fetch); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(maxAge + 2*time.Second)
	if p.shadow.Lookup(key, maxAge).Eligible {
		t.Fatal("shadow kept a value expired on the supplied clock")
	}
	if _, err := p.scheduler.Get(ctx, "clock", time.Second, fetch); err != nil || fetches != 2 {
		t.Fatalf("poll scheduler kept a value expired on the supplied clock: %v, %d fetches", err, fetches)
	}
}

func TestFirstRefreshStepSeesHydratedCacheUnderPollLock(t *testing.T) {
	acquired := NewAcquisition(Config{}, Substrate{Registry: registry.NewDeviceRegistry(nil)})
	p := acquired.poller
	now := time.Date(2040, time.March, 4, 12, 0, 0, 0, time.UTC)
	persistedAt := now.Add(-time.Minute)
	zoneTemp, waterTemp, returnTemp := 19.5, 47.0, 32.5
	hydration := CacheHydrationFromSnapshot(output.SemanticCacheSnapshot{
		Zones:       []output.Zone{{ID: "zone-3", State: output.ZoneState{CurrentTempC: &zoneTemp}}},
		DHW:         &output.DhwStatus{State: output.DhwState{CurrentTempC: &waterTemp}},
		Boiler:      &output.BoilerStatus{State: output.BoilerState{ReturnTemperatureC: &returnTemp}},
		PersistedAt: persistedAt,
	})
	reads := 0
	inRefresh := false
	acquired.PrepareSteppedPass(context.Background(), func() time.Time {
		if !inRefresh {
			return now
		}
		reads++
		if p.pollMu.TryLock() {
			p.pollMu.Unlock()
			t.Error("refresh read the clock outside the poll lock")
		}
		zone := p.zones[2]
		if zone == nil || zone.CurrentTempC == nil || *zone.CurrentTempC != zoneTemp {
			t.Error("first refresh did not see the seeded zone")
		}
		if p.dhw == nil || p.dhw.CurrentTempC == nil || *p.dhw.CurrentTempC != waterTemp || !p.dhwLastUpdateAt.Equal(persistedAt) {
			t.Error("first refresh did not see the seeded hot water and its timestamp")
		}
		if p.boiler == nil || p.boiler.ReturnTemperatureC == nil || *p.boiler.ReturnTemperatureC != returnTemp {
			t.Error("first refresh did not see the seeded boiler")
		}
		return now
	}, nil)
	acquired.HydrateFromCache(hydration)
	inRefresh = true
	if err := acquired.RunRefreshStep(context.Background(), "regulator_capability"); err != nil {
		t.Fatal(err)
	}
	if reads != 1 {
		t.Fatalf("first refresh read the clock %d times, want one", reads)
	}
}

func TestSteppedPassDrainsTasksAndExposesTheirRetainedViews(t *testing.T) {
	ctx := context.Background()
	acquired := NewAcquisition(Config{}, Substrate{})
	state := publicationOwner(acquired.poller).state
	if err := acquired.poller.tasks.submit(semanticTaskPriorityLow, func(context.Context) {
		temperature := 45.5
		state.SetDHWFromCache(&output.DhwStatus{State: output.DhwState{CurrentTempC: &temperature}})
	}); err != nil {
		t.Fatal(err)
	}
	before, _ := state.SteppedPublicViews()
	if got := before["DHW"].(*output.DhwStatus); got != nil {
		t.Fatalf("queued task already changed retained hot water: %+v", got)
	}
	if err := acquired.RunRefreshStep(ctx, "drain_tasks"); err != nil {
		t.Fatal(err)
	}
	provider, mcp := state.SteppedPublicViews()
	want := 45.5
	if got := provider["DHW"].(*output.DhwStatus); got == nil || got.State.CurrentTempC == nil || *got.State.CurrentTempC != want {
		t.Fatalf("provider hot water = %+v, want %g", got, want)
	}
	if got := mcp["DHW"]; !reflect.DeepEqual(got, output.MCPDHWFromGraphQL(provider["DHW"].(*output.DhwStatus))) {
		t.Fatalf("MCP hot water = %+v", got)
	}
}
