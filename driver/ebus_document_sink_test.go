package driver

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusgo/types"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/router"
)

type documentSinkCall struct {
	kind      string
	plane     string
	fromCache bool
	value     any
}

type recordingDocumentSink struct {
	calls []documentSinkCall
}

func (s *recordingDocumentSink) Retained(plane string, fromCache bool, doc []byte) {
	s.calls = append(s.calls, documentSinkCall{"retained", plane, fromCache, doc})
}

func (s *recordingDocumentSink) Published(plane string, doc []byte) {
	s.calls = append(s.calls, documentSinkCall{"published", plane, false, doc})
}

func (s *recordingDocumentSink) NoSupportedHeatSourcePath(active bool) {
	s.calls = append(s.calls, documentSinkCall{"no_supported_heat_source_path", "", false, active})
}

func (s *recordingDocumentSink) EnergyClock(clock func() time.Time) {
	s.calls = append(s.calls, documentSinkCall{"clock", "", false, clock})
}

func (s *recordingDocumentSink) LifetimeEnergy(channel, usage string, kwh float64) {
	s.calls = append(s.calls, documentSinkCall{"lifetime", "", false, []any{channel, usage, kwh}})
}

func (s *recordingDocumentSink) WindowEnergy(channel, usage, period, label string, ref time.Time, kwh float64) {
	s.calls = append(s.calls, documentSinkCall{"window", "", false, []any{channel, usage, period, label, ref, kwh}})
}

func (s *recordingDocumentSink) Broadcast(plane string, values map[string]any) {
	s.calls = append(s.calls, documentSinkCall{"broadcast", plane, false, values})
}

func (s *recordingDocumentSink) Undeliverable(plane string, err error) {
	s.calls = append(s.calls, documentSinkCall{"undeliverable", plane, false, err})
}

type observedBroadcast struct {
	values     map[string]any
	observedAt time.Time
}

type recordingTimestampedDocumentSink struct {
	*recordingDocumentSink
}

func (s recordingTimestampedDocumentSink) BroadcastAt(plane string, values map[string]any, observedAt time.Time) {
	s.calls = append(s.calls, documentSinkCall{"broadcast_at", plane, false, observedBroadcast{values, observedAt}})
}

func TestDocumentSinkMatchesTypedInstanceCallbacks(t *testing.T) {
	for _, preload := range []bool{false, true} {
		name := "stepped_discovery"
		if preload {
			name = "cache_preload"
		}
		t.Run(name, func(t *testing.T) {
			var options json.RawMessage
			if preload {
				seed := output.NewSemanticCacheStore("vaillant/owner/testdata/semantic_cache_seed.json", t.Logf)
				snapshot, ok := seed.Load()
				if !ok {
					t.Fatal("failed to read cache seed")
				}
				target := filepath.Join(t.TempDir(), "semantic.json")
				if err := output.NewSemanticCacheStore(target, t.Logf).Save(snapshot); err != nil {
					t.Fatal(err)
				}
				options = semanticCacheOptions(t, target)
			}

			typed := &steppedHostSink{}
			docs := &recordingDocumentSink{}
			start := func(run func(*instance) error) {
				built, session, wire := constructSteppedPassFixtureWithOptions(t, options)
				steps := built.(*instance)
				if err := run(steps); err != nil {
					t.Fatal(err)
				}
				steps.HoldPolling()
				now := time.Date(2040, time.January, 5, 5, 30, 0, 0, time.UTC)
				steps.SetPollTiming(func() time.Time { return now }, func(_ context.Context, d time.Duration) bool {
					now = now.Add(d)
					return true
				})
				startSteppedPassFixture(t, built, session)
				if preload {
					assertSeededSemanticView(t, steps.acquired.RetainedView())
					return
				}
				runCacheDiscovery(t, steps, wire)
			}
			start(func(steps *instance) error { return steps.factory.AttachHostSink(steps.key, typed) })
			start(func(steps *instance) error { return steps.factory.AttachDocumentSink(steps.key, docs) })

			wantCount := 24
			if preload {
				wantCount = 5
			}
			if len(typed.calls) != wantCount || len(docs.calls) != wantCount {
				t.Fatalf("typed calls = %d, document calls = %d, want %d each", len(typed.calls), len(docs.calls), wantCount)
			}
			for index, call := range typed.calls {
				assertTypedDocumentCall(t, index, call, docs.calls[index])
			}
		})
	}
}

func assertTypedDocumentCall(t *testing.T, index int, typed hostSinkCall, doc documentSinkCall) {
	t.Helper()
	name := strings.TrimSuffix(typed.name, "FromCache")
	retained := map[string]string{
		"SetZones": "zones", "SetDHW": "dhw", "SetCircuits": "circuits", "SetRadioDevices": "radio_devices",
		"SetBoilerStatus": "boiler_status", "SetSystem": "system", "SetSolar": "solar", "SetCylinders": "cylinders",
		"SetFunctionModuleInterpretation": "function_module", "SetSchedules": "schedules",
		"SetAdapterHardwareInfo": "adapter_hardware_info", "SetVaillantRegulatorCapability": "regulator_capability",
	}
	switch {
	case retained[name] != "":
		assertCallKind(t, doc, "retained", retained[name], name != typed.name)
	case name == "boiler":
		assertCallKind(t, doc, "published", "boiler_status", false)
	case name == "zone", name == "dhw", name == "energy", name == "radio_devices":
		assertCallKind(t, doc, "published", name, false)
	case name == "SetNoSupportedHeatSourcePath":
		if want := (documentSinkCall{"no_supported_heat_source_path", "", false, typed.value}); doc != want {
			t.Fatalf("call %d = %+v, want %+v", index, doc, want)
		}
		return
	case name == "SetEnergyClock":
		assertCallKind(t, doc, "clock", "", false)
		clock, ok := doc.value.(func() time.Time)
		if !ok || !clock().Equal(typed.value.(func() time.Time)()) {
			t.Fatalf("call %d did not carry the matching clock", index)
		}
		return
	default:
		t.Fatalf("unexpected typed call %d: %s", index, name)
	}

	expected, err := json.Marshal(typed.value)
	if err != nil {
		t.Fatal(err)
	}
	var want any
	if err := json.Unmarshal(expected, &want); err != nil {
		t.Fatal(err)
	}
	var got any
	if err := json.Unmarshal(doc.value.([]byte), &got); err != nil {
		t.Fatal(err)
	}
	if system, ok := typed.value.(*output.SystemStatus); ok && system != nil && system.Config.DhwBivalenceBound != nil {
		bound := got.(map[string]any)["Config"].(map[string]any)["DhwBivalenceBound"].(map[string]any)
		delete(bound, "ControllerAddress")
		delete(bound, "ControllerRegistryIdentity")
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("call %d (%s) = %s, want %s", index, typed.name, doc.value, expected)
	}
}

func assertCallKind(t *testing.T, call documentSinkCall, kind, plane string, fromCache bool) {
	t.Helper()
	if call.kind != kind || call.plane != plane || call.fromCache != fromCache {
		t.Fatalf("callback = (%s, %q, %t), want (%s, %q, %t)", call.kind, call.plane, call.fromCache, kind, plane, fromCache)
	}
}

func assertDocumentRoundTrip[T any](t *testing.T, plane string, retained, cached, published func(owner.HostSink, T), values ...T) {
	t.Helper()
	var populated T
	populateDocumentFixture(t, reflect.ValueOf(&populated).Elem(), plane)
	values = append([]T{populated}, values...)
	sink := &recordingDocumentSink{}
	adapter := documentHostSink{sink: sink}
	for _, call := range []struct {
		send      func(owner.HostSink, T)
		kind      string
		fromCache bool
	}{{retained, "retained", false}, {cached, "retained", true}, {published, "published", false}} {
		if call.send == nil {
			continue
		}
		name := call.kind + "_" + plane
		if call.fromCache {
			name += "_from_cache"
		}
		t.Run(name, func(t *testing.T) {
			for _, want := range values {
				sink.calls = nil
				call.send(adapter, want)
				if len(sink.calls) != 1 {
					t.Fatalf("received %d callbacks, want one", len(sink.calls))
				}
				got := sink.calls[0]
				assertCallKind(t, got, call.kind, plane, call.fromCache)
				var decoded T
				if err := json.Unmarshal(got.value.([]byte), &decoded); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(decoded, want) {
					t.Fatalf("round trip = %#v, want %#v, document = %s", decoded, want, got.value)
				}
			}
		})
	}
}

func populateDocumentFixture(t *testing.T, value reflect.Value, label string) {
	t.Helper()
	switch value.Kind() {
	case reflect.Pointer:
		value.Set(reflect.New(value.Type().Elem()))
		populateDocumentFixture(t, value.Elem(), label)
	case reflect.Slice:
		value.Set(reflect.MakeSlice(value.Type(), 1, 1))
		populateDocumentFixture(t, value.Index(0), label)
	case reflect.Struct:
		if value.Type() == reflect.TypeOf(time.Time{}) {
			value.Set(reflect.ValueOf(time.Date(2040, time.January, 5, 0, 0, 0, 0, time.UTC)))
			return
		}
		for i := 0; i < value.NumField(); i++ {
			field := value.Type().Field(i)
			if field.IsExported() && field.Tag.Get("json") != "-" {
				populateDocumentFixture(t, value.Field(i), field.Name)
			}
		}
	case reflect.String:
		value.SetString("fixture-" + label)
	case reflect.Bool:
		value.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		value.SetInt(3)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		value.SetUint(7)
	case reflect.Float32, reflect.Float64:
		value.SetFloat(17.25)
	default:
		t.Fatalf("no document fixture for %s", value.Type())
	}
}

func TestDocumentSinkRoundTripsRetainedAndPublishedRecords(t *testing.T) {
	assertDocumentRoundTrip(t, "zones", owner.HostSink.SetZones, owner.HostSink.SetZonesFromCache, nil, nil, []output.Zone{})
	assertDocumentRoundTrip(t, "zone", nil, nil, owner.HostSink.PublishZoneUpdate, output.Zone{},
		output.Zone{Config: output.ZoneConfig{AllowedModes: []string{}}})
	assertDocumentRoundTrip(t, "dhw", owner.HostSink.SetDHW, owner.HostSink.SetDHWFromCache, owner.HostSink.PublishDHWUpdate, nil,
		&output.DhwStatus{}, &output.DhwStatus{State: output.DhwState{Enumerations: []output.CatalogueEnumeration{}}})
	assertDocumentRoundTrip(t, "circuits", owner.HostSink.SetCircuits, owner.HostSink.SetCircuitsFromCache, nil, nil, []output.CircuitStatus{})
	assertDocumentRoundTrip(t, "radio_devices", owner.HostSink.SetRadioDevices, owner.HostSink.SetRadioDevicesFromCache, owner.HostSink.PublishRadioDevicesUpdate, nil, []output.RadioDevice{})
	assertDocumentRoundTrip(t, "boiler_status", owner.HostSink.SetBoilerStatus, owner.HostSink.SetBoilerStatusFromCache, owner.HostSink.PublishBoilerStatusUpdate, nil,
		&output.BoilerStatus{}, &output.BoilerStatus{Operations: []output.RawOperation{}})
	assertDocumentRoundTrip(t, "system", owner.HostSink.SetSystem, owner.HostSink.SetSystemFromCache, nil, &output.SystemStatus{}, nil)
	assertDocumentRoundTrip(t, "solar", owner.HostSink.SetSolar, owner.HostSink.SetSolarFromCache, nil, nil)
	assertDocumentRoundTrip(t, "cylinders", owner.HostSink.SetCylinders, owner.HostSink.SetCylindersFromCache, nil, nil, []output.CylinderStatus{})
	assertDocumentRoundTrip(t, "function_module", owner.HostSink.SetFunctionModuleInterpretation, owner.HostSink.SetFunctionModuleInterpretationFromCache, nil)
	assertDocumentRoundTrip(t, "schedules", owner.HostSink.SetSchedules, nil, nil, nil,
		&output.ScheduleStatus{}, &output.ScheduleStatus{Programs: []output.ScheduleProgram{}})
	assertDocumentRoundTrip(t, "adapter_hardware_info", owner.HostSink.SetAdapterHardwareInfo, nil, nil, nil,
		&output.AdapterHardwareInfo{}, &output.AdapterHardwareInfo{JumperFlags: []string{}})
	assertDocumentRoundTrip(t, "regulator_capability", owner.HostSink.SetVaillantRegulatorCapability, nil, nil, output.VaillantRegulatorCapabilityPresent)
	assertDocumentRoundTrip(t, "energy", nil, nil, owner.HostSink.PublishEnergyUpdate, nil, &output.EnergyTotals{},
		&output.EnergyTotals{Gas: output.EnergyChannel{Climate: output.EnergySeries{Yearly: []float64{}}}})
}

func TestDocumentSinkPreservesControllerBinding(t *testing.T) {
	type hostIdentity struct {
		Valid                                                    bool
		Address                                                  byte
		Generation                                               uint64
		Manufacturer, DeviceID, SoftwareVersion, HardwareVersion string
		SerialNumber, MacAddress                                 string
	}
	type hostBound struct {
		ControllerAddress          byte
		ControllerRegistryIdentity hostIdentity
	}
	bindings := []hostBound{
		{17, hostIdentity{true, 19, 7, "manufacturer-a", "device-a", "software-a", "hardware-a", "serial-field-a", "address-field-a"}},
		{23, hostIdentity{false, 29, 11, "manufacturer-b", "device-b", "software-b", "hardware-b", "serial-field-b", "address-field-b"}},
	}
	sink := &recordingDocumentSink{}
	adapter := documentHostSink{sink: sink}
	for _, binding := range bindings {
		sink.calls = nil
		bound := &output.ConfigBound{
			ControllerAddress:          binding.ControllerAddress,
			ControllerRegistryIdentity: output.ControllerRegistryIdentity(binding.ControllerRegistryIdentity),
		}
		status := &output.SystemStatus{Config: output.SystemConfig{DhwBivalenceBound: bound}}
		adapter.SetSystem(status)
		adapter.SetSystemFromCache(status)
		if len(sink.calls) != 2 {
			t.Fatalf("received %d callbacks, want two", len(sink.calls))
		}
		for index, call := range sink.calls {
			assertCallKind(t, call, "retained", "system", index == 1)
			var decoded struct {
				Config struct{ DhwBivalenceBound *hostBound }
			}
			if err := json.Unmarshal(call.value.([]byte), &decoded); err != nil {
				t.Fatal(err)
			}
			if got := decoded.Config.DhwBivalenceBound; got == nil || *got != binding {
				t.Fatalf("controller binding = %+v, want %+v", got, binding)
			}
		}
	}
}

func TestDocumentSinkForwardsPlainValues(t *testing.T) {
	sink := &recordingDocumentSink{}
	adapter := documentHostSink{sink: sink}
	ref := time.Date(2041, time.February, 3, 0, 0, 0, 0, time.UTC)
	now := ref
	clock := func() time.Time { return now }
	adapter.SetEnergyClock(clock)
	adapter.SetNoSupportedHeatSourcePath(true)
	adapter.SetNoSupportedHeatSourcePath(false)
	adapter.ApplyLifetimeEnergy("solar", "heating", 52.75)
	adapter.ApplyWindowEnergy("gas", "hot_water", "month", "February", ref, 18.5)
	adapter.ApplyBroadcast(router.BroadcastEvent{
		Plane: "test_plane",
		Frame: protocol.Frame{Data: []byte{1, 2}},
		Values: map[string]types.Value{
			"reading":  {Valid: true, Value: float32(12.5)},
			"count":    {Valid: true, Value: uint16(9)},
			"source":   {Valid: true, Value: "solar"},
			"disabled": {Valid: true, Value: false},
			"invalid":  {Valid: false, Value: "omit"},
		},
	})
	adapter.ApplyBroadcast(router.BroadcastEvent{
		Plane:  "other_plane",
		Values: map[string]types.Value{"invalid": {Value: "omit"}},
	})
	want := []documentSinkCall{
		{"no_supported_heat_source_path", "", false, true},
		{"no_supported_heat_source_path", "", false, false},
		{"lifetime", "", false, []any{"solar", "heating", 52.75}},
		{"window", "", false, []any{"gas", "hot_water", "month", "February", ref, 18.5}},
		{"broadcast", "test_plane", false, map[string]any{"reading": float32(12.5), "count": uint16(9), "source": "solar", "disabled": false}},
		{"broadcast", "other_plane", false, map[string]any{}},
	}
	if len(sink.calls) != len(want)+1 {
		t.Fatalf("received %d callbacks, want %d", len(sink.calls), len(want)+1)
	}
	assertCallKind(t, sink.calls[0], "clock", "", false)
	delivered, ok := sink.calls[0].value.(func() time.Time)
	now = now.Add(time.Hour)
	if !ok || reflect.ValueOf(delivered).Pointer() != reflect.ValueOf(clock).Pointer() || !delivered().Equal(now) {
		t.Fatal("energy clock was not forwarded")
	}
	if !reflect.DeepEqual(sink.calls[1:], want) {
		t.Fatalf("plain callbacks = %#v, want %#v", sink.calls[1:], want)
	}
}

func TestDocumentSinkSharesRetainedBroadcastObservationTime(t *testing.T) {
	for _, name := range []string{"legacy", "timestamped"} {
		t.Run(name, func(t *testing.T) {
			observedAt := time.Date(2041, time.February, 3, 12, 0, 0, 123, time.FixedZone("fixture", 3600))
			readAt := observedAt.Add(11250 * time.Millisecond)
			recorder := &recordingDocumentSink{}
			var sink DocumentSink = recorder
			if name == "timestamped" {
				sink = recordingTimestampedDocumentSink{recorder}
			}
			acquired := owner.NewAcquisition(owner.Config{HostSink: documentHostSink{sink: sink}}, owner.Substrate{})
			state := acquired.RetainedView().(interface {
				ApplyBroadcast(router.BroadcastEvent) (*output.EnergyTotals, bool)
				SetEnergyClock(func() time.Time)
			})
			now := observedAt
			state.SetEnergyClock(func() time.Time {
				sampled := now
				now = readAt
				return sampled
			})
			recorder.calls = nil

			decoded := map[string]any{
				"wh": float32(12500), "source": "gas", "usage": "heating", "period": "day",
				"year": uint16(2041), "month": uint8(2), "day": uint8(3),
			}
			values := map[string]types.Value{"invalid": {Value: "omit"}}
			for field, value := range decoded {
				values[field] = types.Value{Valid: true, Value: value}
			}
			totals, accepted := state.ApplyBroadcast(router.BroadcastEvent{Plane: "test_plane", Values: values})
			if !accepted || totals == nil {
				t.Fatal("synthetic broadcast was not retained")
			}
			series := totals.Gas.Climate
			if series.Today != 12.5 || series.TodayMeta.Provenance != output.EnergyProvenanceBroadcast ||
				series.TodayMeta.AgeSeconds != readAt.Sub(observedAt).Seconds() {
				t.Fatalf("retained energy = %v, metadata = %+v", series.Today, series.TodayMeta)
			}

			if totals, accepted := state.ApplyBroadcast(router.BroadcastEvent{Plane: "other_plane"}); accepted || totals != nil {
				t.Fatal("empty broadcast changed retained energy")
			}
			want := []documentSinkCall{
				{"broadcast", "test_plane", false, decoded},
				{"broadcast", "other_plane", false, map[string]any{}},
			}
			if name == "timestamped" {
				want = []documentSinkCall{
					{"broadcast_at", "test_plane", false, observedBroadcast{decoded, observedAt}},
					{"broadcast_at", "other_plane", false, observedBroadcast{map[string]any{}, readAt}},
				}
			}
			if !reflect.DeepEqual(recorder.calls, want) {
				t.Fatalf("broadcast callbacks = %#v, want %#v", recorder.calls, want)
			}
			if name == "timestamped" {
				received := recorder.calls[0].value.(observedBroadcast).observedAt
				if received != observedAt || readAt.Sub(received).Seconds() != series.TodayMeta.AgeSeconds {
					t.Fatalf("callback time = %v, want %v at retained age %v", received, observedAt, series.TodayMeta.AgeSeconds)
				}
			}
		})
	}
}

func TestDocumentSinkReportsNonFiniteRecordsOnce(t *testing.T) {
	sink := &recordingDocumentSink{}
	adapter := documentHostSink{sink: sink}
	bad := math.Inf(1)
	adapter.SetDHWFromCache(&output.DhwStatus{State: output.DhwState{CurrentTempC: &bad}})
	adapter.PublishEnergyUpdate(&output.EnergyTotals{Gas: output.EnergyChannel{Climate: output.EnergySeries{Today: math.NaN()}}})
	if len(sink.calls) != 2 {
		t.Fatalf("received %d callbacks, want two errors", len(sink.calls))
	}
	for i, plane := range []string{"dhw", "energy"} {
		call := sink.calls[i]
		assertCallKind(t, call, "undeliverable", plane, false)
		var unsupported *json.UnsupportedValueError
		if err, ok := call.value.(error); !ok || !errors.As(err, &unsupported) {
			t.Fatalf("%s error = %v, want a JSON unsupported value error", plane, call.value)
		}
	}
}

func TestFactoryDocumentSinkSharesTypedRegistration(t *testing.T) {
	built, session, _ := constructSteppedPassFixture(t)
	steps := built.(*instance)
	factory := steps.factory
	sink := &recordingDocumentSink{}
	var typedNil *recordingDocumentSink
	for _, empty := range []DocumentSink{nil, typedNil} {
		if err := factory.AttachDocumentSink(steps.key, empty); err == nil || !strings.Contains(err.Error(), "nil host sink") {
			t.Fatalf("nil document sink: %v", err)
		}
	}
	if err := factory.AttachHostSink("typed", &steppedHostSink{}); err != nil {
		t.Fatal(err)
	}
	if err := factory.AttachDocumentSink("typed", sink); err == nil || !strings.Contains(err.Error(), "already has a host sink") {
		t.Fatalf("document sink after a typed sink: %v", err)
	}
	if err := factory.AttachDocumentSink(steps.key, sink); err != nil {
		t.Fatal(err)
	}
	if err := factory.AttachDocumentSink(steps.key, &recordingDocumentSink{}); err == nil || !strings.Contains(err.Error(), "already has a host sink") {
		t.Fatalf("duplicate document sink: %v", err)
	}
	if err := factory.AttachHostSink(steps.key, &steppedHostSink{}); err == nil || !strings.Contains(err.Error(), "already has a host sink") {
		t.Fatalf("typed sink after a document sink: %v", err)
	}
	steps.HoldPolling()
	startSteppedPassFixture(t, built, session)
	if err := factory.AttachDocumentSink(steps.key, &recordingDocumentSink{}); err == nil || !strings.Contains(err.Error(), "already started") {
		t.Fatalf("document sink after Start: %v", err)
	}
	if len(sink.calls) != 1 {
		t.Fatalf("original document sink received %d callbacks at Start, want one", len(sink.calls))
	}
	assertCallKind(t, sink.calls[0], "retained", "adapter_hardware_info", false)
}
