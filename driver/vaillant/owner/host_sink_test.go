package owner

import (
	"context"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/router"
)

type hostSinkRecord struct {
	name  string
	value any
}

type replayableSinkCall struct {
	hostSinkRecord
	replay func(*vaillantSemanticPublication)
}

type recordingHostSink struct {
	mu             sync.Mutex
	calls          []replayableSinkCall
	observed       []hostSinkRecord
	adapterUpdates chan struct{}
	replay         *vaillantSemanticPublication
}

func (s *recordingHostSink) record(name string, value any, replay func(*vaillantSemanticPublication)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, replayableSinkCall{hostSinkRecord{name, value}, replay})
	if s.replay != nil && replay != nil {
		replay(s.replay)
	}
	if name == "SetAdapterHardwareInfo" && s.adapterUpdates != nil {
		s.adapterUpdates <- struct{}{}
	}
}

func (s *recordingHostSink) snapshot() ([]replayableSinkCall, []hostSinkRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls), slices.Clone(s.observed)
}

func (s *recordingHostSink) ObservePublication(kind string, value any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.observed = append(s.observed, hostSinkRecord{kind, value})
}

func (*recordingHostSink) Save(output.SemanticCacheSnapshot) error { return nil }

func recordRetainedCall[T any](s *recordingHostSink, name string, value T, set func(*retainedSemanticState, T)) {
	s.record(name, value, func(p *vaillantSemanticPublication) {
		set(p.state, value)
	})
}

func (s *recordingHostSink) SetZones(value []output.Zone) {
	recordRetainedCall(s, "SetZones", value, (*retainedSemanticState).SetZones)
}

func (s *recordingHostSink) SetZonesFromCache(value []output.Zone) {
	recordRetainedCall(s, "SetZonesFromCache", value, (*retainedSemanticState).SetZonesFromCache)
}

func (s *recordingHostSink) SetDHW(value *output.DhwStatus) {
	recordRetainedCall(s, "SetDHW", value, (*retainedSemanticState).SetDHW)
}

func (s *recordingHostSink) SetDHWFromCache(value *output.DhwStatus) {
	recordRetainedCall(s, "SetDHWFromCache", value, (*retainedSemanticState).SetDHWFromCache)
}

func (s *recordingHostSink) SetCircuits(value []output.CircuitStatus) {
	recordRetainedCall(s, "SetCircuits", value, (*retainedSemanticState).SetCircuits)
}

func (s *recordingHostSink) SetCircuitsFromCache(value []output.CircuitStatus) {
	recordRetainedCall(s, "SetCircuitsFromCache", value, (*retainedSemanticState).SetCircuitsFromCache)
}

func (s *recordingHostSink) SetRadioDevices(value []output.RadioDevice) {
	recordRetainedCall(s, "SetRadioDevices", value, (*retainedSemanticState).SetRadioDevices)
}

func (s *recordingHostSink) SetRadioDevicesFromCache(value []output.RadioDevice) {
	recordRetainedCall(s, "SetRadioDevicesFromCache", value, (*retainedSemanticState).SetRadioDevicesFromCache)
}

func (s *recordingHostSink) SetBoilerStatus(value *output.BoilerStatus) {
	recordRetainedCall(s, "SetBoilerStatus", value, (*retainedSemanticState).SetBoilerStatus)
}

func (s *recordingHostSink) SetBoilerStatusFromCache(value *output.BoilerStatus) {
	recordRetainedCall(s, "SetBoilerStatusFromCache", value, (*retainedSemanticState).SetBoilerStatusFromCache)
}

func (s *recordingHostSink) SetSystem(value *output.SystemStatus) {
	recordRetainedCall(s, "SetSystem", value, (*retainedSemanticState).SetSystem)
}

func (s *recordingHostSink) SetSystemFromCache(value *output.SystemStatus) {
	recordRetainedCall(s, "SetSystemFromCache", value, (*retainedSemanticState).SetSystemFromCache)
}

func (s *recordingHostSink) SetSolar(value *output.SolarStatus) {
	recordRetainedCall(s, "SetSolar", value, (*retainedSemanticState).SetSolar)
}

func (s *recordingHostSink) SetSolarFromCache(value *output.SolarStatus) {
	recordRetainedCall(s, "SetSolarFromCache", value, (*retainedSemanticState).SetSolarFromCache)
}

func (s *recordingHostSink) SetCylinders(value []output.CylinderStatus) {
	recordRetainedCall(s, "SetCylinders", value, (*retainedSemanticState).SetCylinders)
}

func (s *recordingHostSink) SetCylindersFromCache(value []output.CylinderStatus) {
	recordRetainedCall(s, "SetCylindersFromCache", value, (*retainedSemanticState).SetCylindersFromCache)
}

func (s *recordingHostSink) SetFunctionModuleInterpretation(value output.FunctionModuleInterpretation) {
	recordRetainedCall(s, "SetFunctionModuleInterpretation", value, (*retainedSemanticState).SetFunctionModuleInterpretation)
}

func (s *recordingHostSink) SetFunctionModuleInterpretationFromCache(value output.FunctionModuleInterpretation) {
	recordRetainedCall(s, "SetFunctionModuleInterpretationFromCache", value, (*retainedSemanticState).SetFunctionModuleInterpretationFromCache)
}

func (s *recordingHostSink) SetSchedules(value *output.ScheduleStatus) {
	recordRetainedCall(s, "SetSchedules", value, (*retainedSemanticState).SetSchedules)
}

func (s *recordingHostSink) SetAdapterHardwareInfo(value *output.AdapterHardwareInfo) {
	recordRetainedCall(s, "SetAdapterHardwareInfo", value, (*retainedSemanticState).SetAdapterHardwareInfo)
}

func (s *recordingHostSink) SetVaillantRegulatorCapability(value output.VaillantRegulatorCapability) {
	recordRetainedCall(s, "SetVaillantRegulatorCapability", value, (*retainedSemanticState).SetVaillantRegulatorCapability)
}

func (s *recordingHostSink) SetNoSupportedHeatSourcePath(value bool) {
	s.record("SetNoSupportedHeatSourcePath", value, func(p *vaillantSemanticPublication) {
		p.state.SetNoSupportedHeatSourcePath(value)
	})
}

func (s *recordingHostSink) SetEnergyClock(value func() time.Time) {
	recordRetainedCall(s, "SetEnergyClock", value, (*retainedSemanticState).SetEnergyClock)
}

func (s *recordingHostSink) PublishZoneUpdate(value output.Zone) {
	s.record("zone", value, nil)
}

func (s *recordingHostSink) PublishDHWUpdate(value *output.DhwStatus) {
	s.record("dhw", value, nil)
}

func (s *recordingHostSink) PublishEnergyUpdate(value *output.EnergyTotals) {
	s.record("energy", value, nil)
}

func (s *recordingHostSink) PublishBoilerStatusUpdate(value *output.BoilerStatus) {
	s.record("boiler", value, nil)
}

func (s *recordingHostSink) PublishRadioDevicesUpdate(value []output.RadioDevice) {
	s.record("radio_devices", value, nil)
}

func (s *recordingHostSink) ApplyBroadcast(event router.BroadcastEvent) {
	s.record("ApplyBroadcast", event, func(p *vaillantSemanticPublication) {
		p.state.ApplyBroadcast(event)
	})
}

func (s *recordingHostSink) ApplyLifetimeEnergy(channel, usage string, kwh float64) {
	s.record("ApplyLifetimeEnergy", []any{channel, usage, kwh}, func(p *vaillantSemanticPublication) {
		p.applyLifetimeEnergy(channel, usage, kwh)
	})
}

func (s *recordingHostSink) ApplyWindowEnergy(channel, usage, period, label string, ref time.Time, kwh float64) {
	s.record("ApplyWindowEnergy", []any{channel, usage, period, label, ref, kwh}, func(p *vaillantSemanticPublication) {
		p.applyWindowEnergy(channel, usage, period, label, ref, kwh)
	})
}

func newHostSinkAcquisitionFixture(t *testing.T, sink *recordingHostSink) (*Acquisition, *vaillantPublicationSite) {
	t.Helper()
	site := newVaillantPublicationSite()
	wire := newVaillantPublicationWire(site)
	bus := protocol.NewBus(wire, protocol.DefaultBusConfig(), 0)
	ctx, cancel := context.WithCancel(context.Background())
	bus.Run(ctx)
	t.Cleanup(func() {
		cancel()
		_ = wire.Close()
	})
	reg := registry.NewDeviceRegistry(nil)
	vaillantPublicationRegisterDevices(t, reg)
	acquired := NewAcquisition(Config{
		HostSink: sink, SteppedPassObserver: sink,
		ScanSource:             vaillantPublicationSource,
		SemanticRequestTimeout: 2 * time.Second,
	}, Substrate{Registry: reg, Bus: bus, Transport: wire})
	acquired.poller.sendFrameFn = site.send
	return acquired, site
}

func TestHostSinkReplaysSteppedRetainedViews(t *testing.T) {
	replay := newVaillantSemanticPublication(newRetainedSemanticState(), nil, nil)
	sink := &recordingHostSink{replay: replay}
	acquired, site := newHostSinkAcquisitionFixture(t, sink)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	acquired.PrepareSteppedPass(ctx, site.clock.Now, site.clock.pause)
	check := func(step string) {
		t.Helper()
		calls, observed := sink.snapshot()
		got, _ := replay.state.SteppedPublicViews()
		want, _ := publicationOwner(acquired.poller).state.SteppedPublicViews()
		assertHostSinkViews(t, step, got, want)
		assertHostSinkHubRecords(t, calls, observed)
	}
	check("Start")
	for _, step := range []string{
		"discovery", "state", "config", "circuits", "system", "energy", "schedules",
		"boiler_fast", "boiler_medium", "boiler_slow", "radio_devices", "function_module",
	} {
		if err := acquired.RunRefreshStep(ctx, step); err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		check(step)
	}

	ledger := publicationOwner(acquired.poller)
	ref := site.clock.Now()
	before, _ := sink.snapshot()
	ledger.applyLifetimeEnergy("gas", "climate", 31.25)
	ledger.applyLifetimeEnergy("electricity", "hot_water", 42.5)
	ledger.applyWindowEnergy("gas", "climate", "month", "current", ref, 43.75)
	ledger.applyWindowEnergy("electricity", "hot_water", "year", "previous", ref.AddDate(0, 0, -1), 54.25)
	after, _ := sink.snapshot()
	want := []hostSinkRecord{
		{"ApplyLifetimeEnergy", []any{"gas", "climate", 31.25}},
		{"ApplyLifetimeEnergy", []any{"electricity", "hot_water", 42.5}},
		{"ApplyWindowEnergy", []any{"gas", "climate", "month", "current", ref, 43.75}},
		{"ApplyWindowEnergy", []any{"electricity", "hot_water", "year", "previous", ref.AddDate(0, 0, -1), 54.25}},
	}
	assertHostSinkRecords(t, after[len(before):], want)
	check("energy ledger arguments")
	if totals := ledger.state.EnergyTotals(); totals == nil || len(totals.Gas.Climate.Yearly) == 0 || len(totals.Electric.DHW.Yearly) == 0 {
		t.Fatalf("energy replay must compare populated channel series: %+v", totals)
	}
}

func assertHostSinkViews(t *testing.T, step string, gotViews, wantViews map[string]any) {
	t.Helper()
	for _, name := range []string{
		"Zones", "DHW", "Circuits", "RadioDevices", "FM5SemanticMode", "FM5Interpretation",
		"Solar", "Cylinders", "BoilerStatus", "System", "Schedules", "AdapterHardwareInfo",
		"VaillantRegulatorCapability",
	} {
		if !reflect.DeepEqual(gotViews[name], wantViews[name]) {
			t.Errorf("%s replay %s = %+v, want %+v", step, name, gotViews[name], wantViews[name])
		}
	}

	channels := func(energy *output.EnergyTotals) []any {
		if energy == nil {
			return nil
		}
		return []any{energy.Gas, energy.Electric, energy.Solar}
	}
	if !reflect.DeepEqual(channels(gotViews["EnergyTotals"].(*output.EnergyTotals)), channels(wantViews["EnergyTotals"].(*output.EnergyTotals))) {
		t.Errorf("%s replay energy channel series differ", step)
	}
}

func assertHostSinkHubRecords(t *testing.T, calls []replayableSinkCall, observed []hostSinkRecord) {
	t.Helper()
	var hub []hostSinkRecord
	for _, call := range calls {
		if call.replay == nil {
			hub = append(hub, call.hostSinkRecord)
		}
	}
	if !reflect.DeepEqual(hub, observed) {
		t.Fatalf("sink hub calls = %v, observer = %v", hub, observed)
	}
}

func assertHostSinkRecords(t *testing.T, calls []replayableSinkCall, want []hostSinkRecord) {
	t.Helper()
	got := make([]hostSinkRecord, 0, len(calls))
	for _, call := range calls {
		got = append(got, call.hostSinkRecord)
	}
	if len(got) != len(want) {
		t.Fatalf("sink calls = %v, want %v", got, want)
	}
	for i, call := range got {
		if !reflect.DeepEqual(call, want[i]) {
			t.Errorf("sink call %d = %s %+v, want %s %+v", i, call.name, call.value, want[i].name, want[i].value)
		}
	}
}

func TestHostSinkMatchesObserverDuringNormalPolling(t *testing.T) {
	setupStart := time.Now()
	sink := &recordingHostSink{adapterUpdates: make(chan struct{}, 2)}
	acquired, site := newHostSinkAcquisitionFixture(t, sink)
	p := acquired.poller
	p.pauseFn = site.clock.pause
	// This fixture supplies active replies and has no passive watch feed.
	p.shadow = nil
	p.scheduler.SetShadowCache(nil)
	energyNow := site.clock.Now()
	publicationOwner(p).state.SetEnergyClock(func() time.Time { return energyNow })
	t.Logf("fixture setup took %s", time.Since(setupStart))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer func() {
		cancel()
		acquired.WaitPolling()
	}()
	begin := time.Now()
	acquired.Begin(ctx)
	for i := range 2 {
		select {
		case <-sink.adapterUpdates:
			t.Logf("adapter publication %d received %s after Begin", i+1, time.Since(begin))
		case <-ctx.Done():
			t.Fatalf("waiting for adapter publication %d after Begin: %v", i+1, ctx.Err())
		}
	}
	done := make(chan struct{})
	var refreshStart int
	var calls []replayableSinkCall
	var observed []hostSinkRecord
	var wantViews map[string]any
	enqueued := time.Now()
	p.enqueueTask(semanticTaskKey("host_sink_test_poll"), semanticTaskPriorityLow, func(ctx context.Context) {
		t.Logf("fixture refreshes started %s after enqueue", time.Since(enqueued))
		before, _ := sink.snapshot()
		refreshStart = len(before)
		refresh := func(name string, run func(context.Context)) {
			start := time.Now()
			run(ctx)
			t.Logf("%s refresh took %s", name, time.Since(start))
		}
		refresh("state", p.refreshState)
		refresh("fast boiler status", p.boilerStatusTierTask(boilerStatusTierFast))
		refresh("radio", p.refreshRadioDevices)
		refresh("energy", p.refreshEnergy)
		// Read both sides before the scheduler starts another poll task.
		calls, observed = sink.snapshot()
		wantViews, _ = publicationOwner(p).state.SteppedPublicViews()
		close(done)
	})
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatalf("fixture refreshes did not complete within %s of enqueue: %v", time.Since(enqueued), ctx.Err())
	}
	assertHostSinkHubRecords(t, calls, observed)
	var retainedOrder []string
	for _, call := range calls[refreshStart:] {
		if call.replay != nil {
			retainedOrder = append(retainedOrder, call.name)
		}
	}
	wantRetained := []string{
		"SetZones", "SetDHW", "SetBoilerStatus", "SetRadioDevices",
		"SetFunctionModuleInterpretation", "SetSolar", "SetCylinders", "SetCircuits",
		"ApplyLifetimeEnergy", "ApplyLifetimeEnergy", "ApplyLifetimeEnergy", "ApplyLifetimeEnergy",
		"ApplyWindowEnergy", "ApplyWindowEnergy", "ApplyWindowEnergy", "ApplyWindowEnergy",
		"ApplyWindowEnergy", "ApplyWindowEnergy", "ApplyWindowEnergy", "ApplyWindowEnergy",
	}
	if !slices.Equal(retainedOrder, wantRetained) {
		t.Fatalf("normal polling retained order = %v, want %v", retainedOrder, wantRetained)
	}
	kinds := make(map[string]bool)
	for _, event := range observed {
		kinds[event.name] = true
	}
	for _, name := range []string{"zone", "dhw", "boiler", "radio_devices", "energy"} {
		if !kinds[name] {
			t.Errorf("normal poll worker emitted no %s event", name)
		}
	}
	replay := newVaillantSemanticPublication(newRetainedSemanticState(), nil, nil)
	for _, call := range calls {
		if call.replay != nil {
			call.replay(replay)
		}
	}
	gotViews, _ := replay.state.SteppedPublicViews()
	assertHostSinkViews(t, "normal polling", gotViews, wantViews)
}

func TestHostSinkPreservesWithdrawalOrderAndCacheSource(t *testing.T) {
	sink := &recordingHostSink{}
	acquired := NewAcquisition(Config{HostSink: sink, SteppedPassObserver: sink}, Substrate{})
	p := acquired.poller
	publication := publicationOwner(p)
	now := time.Date(2040, 2, 4, 12, 0, 0, 0, time.UTC)
	p.nowFn = func() time.Time { return now }
	p.dhw, p.dhwLastUpdateAt = &vaillantDhwSnapshot{}, now
	p.publishDHW(semanticSnapshotSourceLive)
	flow := 35.5
	publication.publishBoilerStatusView(&vaillantBoilerSnapshot{FlowTemperatureC: &flow}, semanticSnapshotSourceLive, nil)
	first, second := vaillantZoneView{instance: 0, snapshot: &vaillantZoneSnapshot{}}, vaillantZoneView{instance: 1, snapshot: &vaillantZoneSnapshot{}}
	publication.publishZoneViews([]vaillantZoneView{first, second}, semanticSnapshotSourceLive)
	before, _ := sink.snapshot()

	now = now.Add(p.dhwStaleTTL)
	p.publishDHW(semanticSnapshotSourceCache)
	publication.withdrawBoilerFlowTemperature()
	boilerWithoutFlow := publication.state.BoilerStatus()
	if boilerWithoutFlow == nil || boilerWithoutFlow.State.FlowTemperatureC != nil {
		t.Fatal("flow was not withdrawn from the retained boiler")
	}
	publication.publishBoilerStatusView(nil, semanticSnapshotSourceLive, nil)
	publication.publishZoneViews([]vaillantZoneView{second}, semanticSnapshotSourceLive)

	after, observed := sink.snapshot()
	assertHostSinkRecords(t, after[len(before):], []hostSinkRecord{
		{"SetDHWFromCache", (*output.DhwStatus)(nil)}, {"dhw", (*output.DhwStatus)(nil)},
		{"SetBoilerStatus", boilerWithoutFlow}, {"boiler", boilerWithoutFlow},
		{"SetBoilerStatus", (*output.BoilerStatus)(nil)},
		{"SetZones", publication.state.Zones()},
	})
	if zones := publication.state.Zones(); len(zones) != 1 || zones[0].ID != "zone-2" {
		t.Fatalf("remaining zones = %v", zones)
	}
	assertHostSinkHubRecords(t, after, observed)

	acquired.StopHostSink()
	publication.state.SetDHW(nil)
	publication.events.PublishDHWUpdate(nil)
	last, afterStop := sink.snapshot()
	if len(last) != len(after) || len(afterStop) != len(observed)+1 {
		t.Fatalf("Stop changed sink or hub delivery: sink %d to %d, observer %d to %d", len(after), len(last), len(observed), len(afterStop))
	}
}

func TestHostSinkForwardsCatalogueUpdates(t *testing.T) {
	sink := &recordingHostSink{}
	acquired := NewAcquisition(Config{HostSink: sink, SteppedPassObserver: sink}, Substrate{})
	fixture, state := newPublishedCatalogueOwner(0x71, 0x15, 0x08, "controller-700")
	events := publicationOwner(acquired.poller).events
	state.hostSink = publicationOwner(acquired.poller).state.hostSink
	publicationOwner(fixture).events = events
	steady := time.Date(2040, 4, 10, 12, 0, 0, 0, time.UTC)
	state.SetEnergyClock(func() time.Time { return steady })
	before, _ := sink.snapshot()
	runCatalogueRefresh(t, fixture)
	assertPublishedCatalogueViews(t, state)

	after, observed := sink.snapshot()
	assertHostSinkRecords(t, after[len(before):], []hostSinkRecord{
		{"SetSystem", state.System()}, {"SetZones", state.Zones()},
		{"SetDHW", state.DHW()}, {"SetCircuits", state.Circuits()},
		{"SetBoilerStatus", state.BoilerStatus()},
		{"ApplyLifetimeEnergy", []any{"gas", "climate", float64(11)}},
		{"ApplyLifetimeEnergy", []any{"gas", "hot_water", float64(22)}},
		{"ApplyLifetimeEnergy", []any{"electricity", "climate", float64(33)}},
		{"ApplyLifetimeEnergy", []any{"electricity", "hot_water", float64(44)}},
		{"energy", state.EnergyTotals()},
	})
	assertHostSinkHubRecords(t, after, observed)
}

func TestHostSinkForwardsCacheVariantsAndUnnormalizedArguments(t *testing.T) {
	sink := &recordingHostSink{}
	acquired := NewAcquisition(Config{HostSink: sink}, Substrate{})
	state := publicationOwner(acquired.poller).state
	before, _ := sink.snapshot()
	invalid := output.FunctionModuleInterpretation{Mode: "invalid"}
	capability := output.VaillantRegulatorCapability("unrecognized")
	system, solar := &output.SystemStatus{}, &output.SolarStatus{}
	state.SetZonesFromCache(nil)
	state.SetZonesFromCache([]output.Zone{})
	state.SetCircuitsFromCache(nil)
	state.SetCircuitsFromCache([]output.CircuitStatus{})
	state.SetRadioDevicesFromCache(nil)
	state.SetRadioDevicesFromCache([]output.RadioDevice{})
	state.SetSystemFromCache(system)
	state.SetSolarFromCache(solar)
	state.SetCylindersFromCache(nil)
	state.SetCylindersFromCache([]output.CylinderStatus{})
	state.SetFunctionModuleInterpretationFromCache(invalid)
	state.SetFunctionModuleInterpretation(invalid)
	state.SetVaillantRegulatorCapability(capability)
	after, _ := sink.snapshot()
	assertHostSinkRecords(t, after[len(before):], []hostSinkRecord{
		{"SetZonesFromCache", []output.Zone(nil)}, {"SetZonesFromCache", []output.Zone{}},
		{"SetCircuitsFromCache", []output.CircuitStatus(nil)}, {"SetCircuitsFromCache", []output.CircuitStatus{}},
		{"SetRadioDevicesFromCache", []output.RadioDevice(nil)}, {"SetRadioDevicesFromCache", []output.RadioDevice{}},
		{"SetSystemFromCache", system}, {"SetSolarFromCache", solar},
		{"SetCylindersFromCache", []output.CylinderStatus(nil)}, {"SetCylindersFromCache", []output.CylinderStatus{}},
		{"SetFunctionModuleInterpretationFromCache", invalid}, {"SetFunctionModuleInterpretation", invalid},
		{"SetVaillantRegulatorCapability", capability},
	})
	if state.FunctionModuleSemanticMode() != output.FunctionModuleSemanticModeAbsent ||
		state.VaillantRegulatorCapability() != output.VaillantRegulatorCapabilityUnknown {
		t.Fatal("retained state accepted invalid function-module or capability input")
	}
}
