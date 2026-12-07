package driver

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/router"
)

type hostSinkCall struct {
	name  string
	value any
}

type steppedHostSink struct {
	calls     []hostSinkCall
	published []hostSinkCall
}

func (s *steppedHostSink) record(name string, value any) {
	s.calls = append(s.calls, hostSinkCall{name, value})
}

func (s *steppedHostSink) publish(name string, value any) {
	s.record(name, value)
	s.published = append(s.published, hostSinkCall{name, value})
}

func (s *steppedHostSink) SetZones(value []output.Zone) {
	s.record("SetZones", value)
}

func (s *steppedHostSink) SetZonesFromCache(value []output.Zone) {
	s.record("SetZonesFromCache", value)
}

func (s *steppedHostSink) SetDHW(value *output.DhwStatus) {
	s.record("SetDHW", value)
}

func (s *steppedHostSink) SetDHWFromCache(value *output.DhwStatus) {
	s.record("SetDHWFromCache", value)
}

func (s *steppedHostSink) SetCircuits(value []output.CircuitStatus) {
	s.record("SetCircuits", value)
}

func (s *steppedHostSink) SetCircuitsFromCache(value []output.CircuitStatus) {
	s.record("SetCircuitsFromCache", value)
}

func (s *steppedHostSink) SetRadioDevices(value []output.RadioDevice) {
	s.record("SetRadioDevices", value)
}

func (s *steppedHostSink) SetRadioDevicesFromCache(value []output.RadioDevice) {
	s.record("SetRadioDevicesFromCache", value)
}

func (s *steppedHostSink) SetBoilerStatus(value *output.BoilerStatus) {
	s.record("SetBoilerStatus", value)
}

func (s *steppedHostSink) SetBoilerStatusFromCache(value *output.BoilerStatus) {
	s.record("SetBoilerStatusFromCache", value)
}

func (s *steppedHostSink) SetSystem(value *output.SystemStatus) {
	s.record("SetSystem", value)
}

func (s *steppedHostSink) SetSystemFromCache(value *output.SystemStatus) {
	s.record("SetSystemFromCache", value)
}

func (s *steppedHostSink) SetSolar(value *output.SolarStatus) {
	s.record("SetSolar", value)
}

func (s *steppedHostSink) SetSolarFromCache(value *output.SolarStatus) {
	s.record("SetSolarFromCache", value)
}

func (s *steppedHostSink) SetCylinders(value []output.CylinderStatus) {
	s.record("SetCylinders", value)
}

func (s *steppedHostSink) SetCylindersFromCache(value []output.CylinderStatus) {
	s.record("SetCylindersFromCache", value)
}

func (s *steppedHostSink) SetFunctionModuleInterpretation(value output.FunctionModuleInterpretation) {
	s.record("SetFunctionModuleInterpretation", value)
}

func (s *steppedHostSink) SetFunctionModuleInterpretationFromCache(value output.FunctionModuleInterpretation) {
	s.record("SetFunctionModuleInterpretationFromCache", value)
}

func (s *steppedHostSink) SetSchedules(value *output.ScheduleStatus) {
	s.record("SetSchedules", value)
}

func (s *steppedHostSink) SetAdapterHardwareInfo(value *output.AdapterHardwareInfo) {
	s.record("SetAdapterHardwareInfo", value)
}

func (s *steppedHostSink) SetVaillantRegulatorCapability(value output.VaillantRegulatorCapability) {
	s.record("SetVaillantRegulatorCapability", value)
}

func (s *steppedHostSink) SetNoSupportedHeatSourcePath(value bool) {
	s.record("SetNoSupportedHeatSourcePath", value)
}

func (s *steppedHostSink) SetEnergyClock(value func() time.Time) {
	s.record("SetEnergyClock", value)
}

func (s *steppedHostSink) ApplyBroadcast(event router.BroadcastEvent) {
	s.record("ApplyBroadcast", event)
}

func (s *steppedHostSink) PublishZoneUpdate(value output.Zone) {
	s.publish("zone", value)
}

func (s *steppedHostSink) PublishDHWUpdate(value *output.DhwStatus) {
	s.publish("dhw", value)
}

func (s *steppedHostSink) PublishEnergyUpdate(value *output.EnergyTotals) {
	s.publish("energy", value)
}

func (s *steppedHostSink) PublishBoilerStatusUpdate(value *output.BoilerStatus) {
	s.publish("boiler", value)
}

func (s *steppedHostSink) PublishRadioDevicesUpdate(value []output.RadioDevice) {
	s.publish("radio_devices", value)
}

func (s *steppedHostSink) ApplyLifetimeEnergy(channel, usage string, kwh float64) {
	s.record("ApplyLifetimeEnergy", []any{channel, usage, kwh})
}

func (s *steppedHostSink) ApplyWindowEnergy(channel, usage, period, label string, ref time.Time, kwh float64) {
	s.record("ApplyWindowEnergy", []any{channel, usage, period, label, ref, kwh})
}

func TestFactoryHostSinkMatchesSteppedDiscovery(t *testing.T) {
	built, session, wire := constructSteppedPassFixtureWithOptions(t, nil)
	steps := built.(*instance)
	sink := &steppedHostSink{}
	if err := steps.factory.AttachHostSink(steps.key, sink); err != nil {
		t.Fatal(err)
	}
	observer := &cacheDiscoveryObserver{}
	steps.HoldPolling()
	now := time.Date(2040, time.January, 5, 5, 30, 0, 0, time.UTC)
	steps.SetPollTiming(func() time.Time { return now }, func(_ context.Context, d time.Duration) bool {
		now = now.Add(d)
		return true
	})
	steps.SetSteppedPassObserver(observer)
	startSteppedPassFixture(t, built, session)
	if len(sink.calls) == 0 || sink.calls[0].name != "SetAdapterHardwareInfo" {
		t.Fatalf("first sink call without cache: %v", sink.calls)
	}
	runCacheDiscovery(t, steps, wire)
	assertObservedCacheDiscovery(t, observer)

	event := 0
	var names []string
	var observed []hostSinkCall
	for _, name := range observer.kinds {
		if name != "save" {
			observed = append(observed, hostSinkCall{name, observer.payloads[event]})
			event++
		}
	}
	if !reflect.DeepEqual(sink.published, observed) {
		t.Fatalf("sink hub calls = %v, observer = %v", sink.published, observed)
	}
	for _, call := range sink.calls {
		names = append(names, call.name)
	}
	want := []string{
		"SetAdapterHardwareInfo", "SetEnergyClock", "SetVaillantRegulatorCapability",
		"SetNoSupportedHeatSourcePath", "SetSchedules", "SetDHW", "dhw", "SetSystem",
		"SetBoilerStatus", "boiler", "SetZones",
		"zone", "zone", "zone", "zone", "zone", "zone", "zone", "zone", "zone",
		"SetCircuits", "SetSolar", "SetCylinders", "SetRadioDevices",
	}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("stepped interleaving = %v, want %v", names, want)
	}

	now = now.Add(time.Hour)
	before := len(sink.calls)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := steps.RunRefreshStep(cancelled, "state"); err != nil {
		t.Fatal(err)
	}
	last := sink.calls[before:]
	wantWithdrawal := []hostSinkCall{
		{"SetDHWFromCache", (*output.DhwStatus)(nil)}, {"dhw", (*output.DhwStatus)(nil)},
	}
	if len(last) < 2 || !reflect.DeepEqual(last[len(last)-2:], wantWithdrawal) {
		t.Fatalf("stepped withdrawal ended with %v, want %v", last, wantWithdrawal)
	}
	if payload := observer.payloads[len(observer.payloads)-1]; payload != (*output.DhwStatus)(nil) ||
		!reflect.DeepEqual(sink.published[len(sink.published)-1], hostSinkCall{"dhw", payload}) {
		t.Fatalf("observer and sink differ on withdrawn hot water: %v, %v", payload, sink.published)
	}
}

func TestFactoryHostSinkPreloadsOnlyCachedPlanes(t *testing.T) {
	seed := output.NewSemanticCacheStore("vaillant/owner/testdata/semantic_cache_seed.json", t.Logf)
	snapshot, ok := seed.Load()
	if !ok {
		t.Fatal("failed to read cache seed")
	}
	for _, scenario := range []string{"complete", "water_only"} {
		t.Run(scenario, func(t *testing.T) {
			cached := snapshot
			partial := scenario == "water_only"
			if partial {
				cached.Zones, cached.Boiler = nil, nil
			}
			path := filepath.Join(t.TempDir(), "semantic.json")
			if err := output.NewSemanticCacheStore(path, t.Logf).Save(cached); err != nil {
				t.Fatal(err)
			}
			built, session, wire := constructSteppedPassFixtureWithOptions(t, semanticCacheOptions(t, path))
			steps := built.(*instance)
			sink := &steppedHostSink{}
			if err := steps.factory.AttachHostSink(steps.key, sink); err != nil {
				t.Fatal(err)
			}
			steps.HoldPolling()
			startSteppedPassFixture(t, built, session)
			view := steps.acquired.RetainedView()
			want := []hostSinkCall{{"SetDHWFromCache", view.DHW()}}
			if !partial {
				assertSeededSemanticView(t, view)
				want = []hostSinkCall{
					{"SetZonesFromCache", view.Zones()},
					{"SetDHWFromCache", view.DHW()},
					{"SetBoilerStatusFromCache", view.BoilerStatus()},
				}
			} else if view.DHW() == nil || len(view.Zones()) != 0 || view.BoilerStatus() != nil {
				t.Fatal("partial cache did not preload only hot water")
			}
			want = append(want, hostSinkCall{"SetAdapterHardwareInfo", view.AdapterHardwareInfo()})
			if !reflect.DeepEqual(sink.calls, want) || len(sink.published) != 0 {
				t.Fatalf("Start sink calls = %v, want %v", sink.calls, want)
			}
			if requests := wire.drainRequests(); len(requests) != 0 {
				t.Fatalf("Start polled before its first step: %v", requests)
			}
		})
	}
}

func TestFactoryHostSinkRegistrationFollowsInstanceKey(t *testing.T) {
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{}, nil
	})
	sink := &steppedHostSink{}
	if err := factory.AttachHostSink("first", nil); err == nil {
		t.Fatal("nil sink was accepted")
	}
	var typedNil *steppedHostSink
	if err := factory.AttachHostSink("first", typedNil); err == nil {
		t.Fatal("typed nil sink was accepted")
	}
	if err := factory.AttachHostSink("first", sink); err != nil {
		t.Fatalf("attach before Plan: %v", err)
	}
	if err := factory.AttachHostSink("first", &steppedHostSink{}); err == nil {
		t.Fatal("duplicate sink was accepted")
	}
	lateSink := &steppedHostSink{}
	for _, key := range []semdriver.InstanceKey{"first", "second", "third"} {
		plans, err := factory.Plan(semdriver.Config{
			Instance: string(key), Enabled: true, Transport: json.RawMessage(`{"scan_source":49}`),
		})
		if err != nil || len(plans) != 1 {
			t.Fatalf("Plan(%s) = %v, %v", key, plans, err)
		}
		built, err := factory.Construct(context.Background(), plans[0])
		if err != nil {
			t.Fatal(err)
		}
		if key == "third" {
			if err := factory.AttachHostSink(key, lateSink); err != nil {
				t.Fatalf("attach to an already constructed key after another key started: %v", err)
			}
		}
		built.(*instance).HoldPolling()
		startSteppedPassFixture(t, built, newIndexedSession(key))
		if err := factory.AttachHostSink(key, &steppedHostSink{}); err == nil {
			t.Fatalf("attachment after Start of %s succeeded", key)
		}
		if len(sink.calls) != 1 || sink.calls[0].name != "SetAdapterHardwareInfo" {
			t.Fatalf("sink for first received %v after Start of %s", sink.calls, key)
		}
		if key == "first" {
			ctx := context.Background()
			if stopped := built.Stop(ctx); !stopped.Confirmed || stopped.Err != nil {
				t.Fatalf("Stop: %+v", stopped)
			}
			built.(*instance).acquired.PrepareSteppedPass(ctx, time.Now, nil)
			if len(sink.calls) != 1 {
				t.Fatalf("stopped instance still called its sink: %v", sink.calls)
			}
		}
	}
	if len(lateSink.calls) != 1 || lateSink.calls[0].name != "SetAdapterHardwareInfo" {
		t.Fatalf("sink for third received %v", lateSink.calls)
	}
}
