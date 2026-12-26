package owner

import (
	"context"
	"encoding/binary"
	"maps"
	"math"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusgo/types"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/router"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/system"
)

type broadcastReplaySink struct {
	*recordingHostSink
	forwarded chan router.BroadcastEvent
}

func (s broadcastReplaySink) ApplyBroadcast(event router.BroadcastEvent) {
	s.recordingHostSink.ApplyBroadcast(event)
	s.forwarded <- event
}

func TestRouterEnergyBroadcastsReachRetainedStateAndHostSink(t *testing.T) {
	start := time.Date(2026, time.February, 26, 12, 0, 0, 0, time.UTC)
	var elapsed atomic.Int64
	clock := func() time.Time { return start.Add(time.Duration(elapsed.Load())) }
	var passive atomic.Value
	passive.Store("warming_up")
	passiveState := func() string { return passive.Load().(string) }

	replay := newVaillantSemanticPublication(newRetainedSemanticState(), nil, nil)
	replay.state.SetEnergyPassiveStateProvider(passiveState)
	sink := broadcastReplaySink{
		recordingHostSink: &recordingHostSink{replay: replay},
		forwarded:         make(chan router.BroadcastEvent, 64),
	}
	busRouter := router.NewBusEventRouter(nil)
	plane := system.NewProvider().CreatePlanes(registry.DeviceInfo{Manufacturer: "Vaillant"})[0].(router.Plane)
	busRouter.SetPlanes([]router.Plane{plane})
	acquired := NewAcquisition(Config{HostSink: sink, SteppedPassObserver: sink}, Substrate{
		Router: busRouter, PassiveState: passiveState,
	})
	publication := publicationOwner(acquired.poller)
	publication.state.SetEnergyClock(clock)

	ctx, cancel := context.WithCancel(context.Background())
	stop := func() {
		acquired.StopHostSink()
		cancel()
		acquired.ReleaseCatalogueState()
	}
	t.Cleanup(stop)
	acquired.HoldStartup()
	acquired.Begin(ctx)

	retained := func(step string) *output.EnergyTotals {
		t.Helper()
		got := acquired.RetainedView().EnergyTotals()
		if want := replay.state.EnergyTotals(); got == nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: retained energy = %+v, sink replay = %+v", step, got, want)
		}
		return got
	}
	point := func(step string, value float64, provenance output.EnergyProvenance, state output.EnergyFreshnessState, stale bool) {
		t.Helper()
		series := retained(step).Gas.Climate
		if meta := series.TodayMeta; series.Today != value || meta.Provenance != provenance || meta.FreshnessState != state || meta.Stale != stale {
			t.Fatalf("%s: gas climate today = %v %+v, want %v %s %s stale=%v", step, series.Today, meta, value, provenance, state, stale)
		}
	}

	send := func(frame protocol.Frame, publishes bool) {
		t.Helper()
		assertRoutedEnergyBroadcast(t, busRouter, plane, sink, frame, publishes)
	}
	send(broadcastEnergyFrame(12500), true)
	point("first broadcast", 12.5, output.EnergyProvenanceBroadcast, output.EnergyFreshnessStateWarmingUp, false)

	send(broadcastEnergyFrame(13000), false)
	point("same-time conflict", 12.5, output.EnergyProvenanceBroadcast, output.EnergyFreshnessStateWarmingUp, false)

	passive.Store("ready")
	elapsed.Store(int64(3 * time.Minute))
	point("at the warmup threshold", 12.5, output.EnergyProvenanceBroadcast, output.EnergyFreshnessStateWarmingUp, false)
	elapsed.Store(int64(10 * time.Minute))
	point("past the warmup threshold", 12.5, output.EnergyProvenanceBroadcast, output.EnergyFreshnessStateStale, true)
	passive.Store("unavailable")
	elapsed.Store(int64(time.Hour))
	point("passive feed unavailable", 12.5, output.EnergyProvenanceBroadcast, output.EnergyFreshnessStateUnavailable, true)
	passive.Store("warming_up")
	point("passive feed warming up again", 12.5, output.EnergyProvenanceBroadcast, output.EnergyFreshnessStateWarmingUp, false)

	passive.Store("ready")
	send(broadcastEnergyFrame(14000), true)
	point("newer broadcast", 14, output.EnergyProvenanceBroadcast, output.EnergyFreshnessStateWarmingUp, false)

	if !publication.applyWindowEnergy("gas", "climate", "day", "", clock(), 15, time.Time{}) {
		t.Fatal("qualified register value was rejected")
	}
	publication.publishEnergyTotals()
	point("register overrides broadcast", 15, output.EnergyProvenanceRegister, output.EnergyFreshnessStateFresh, false)

	elapsed.Add(int64(time.Minute))
	send(broadcastEnergyFrame(16000), false)
	point("later broadcast cannot override register", 15, output.EnergyProvenanceRegister, output.EnergyFreshnessStateFresh, false)

	calls, observed := sink.snapshot()
	assertHostSinkHubRecords(t, calls, observed)
	stop()
	if errs := busRouter.HandleBroadcast(broadcastEnergyFrame(17000)); len(errs) != 0 {
		t.Fatalf("HandleBroadcast after stop: %v", errs)
	}
	after, afterObserved := sink.snapshot()
	if len(after) != len(calls) || len(afterObserved) != len(observed) || len(busRouter.Events()) == 0 {
		t.Fatal("stopped acquisition consumed a broadcast or delivered a callback")
	}
	point("after stop", 15, output.EnergyProvenanceRegister, output.EnergyFreshnessStateFresh, false)
}

func broadcastEnergyFrame(wh float32) protocol.Frame {
	frame := protocol.Frame{
		Primary: 0xB5, Secondary: 0x16,
		Data: []byte{0x01, 0x00, 0xFF, 0x04, 0x03, 0x5A, 0x34, 0, 0, 0, 0},
	}
	binary.LittleEndian.PutUint32(frame.Data[7:], math.Float32bits(wh))
	return frame
}

func assertRoutedEnergyBroadcast(t *testing.T, busRouter *router.BusEventRouter, plane router.Plane, sink broadcastReplaySink, frame protocol.Frame, publishes bool) {
	t.Helper()
	selector := protocol.Frame{
		Primary: frame.Primary, Secondary: frame.Secondary,
		Data: []byte{0x10, 0x01, 0xFF, 0xFF, 0x04, 0x03, 0x5A, 0x34},
	}
	before, _ := sink.snapshot()
	if errs := busRouter.HandleBroadcast(frame); len(errs) != 0 {
		t.Fatalf("HandleBroadcast response: %v", errs)
	}
	if errs := busRouter.HandleBroadcast(selector); len(errs) != 0 {
		t.Fatalf("HandleBroadcast selector: %v", errs)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var remaining int
	for _, subscription := range plane.Subscriptions() {
		if subscription.Primary == frame.Primary && subscription.Secondary == frame.Secondary {
			remaining++
		}
	}
	for remaining > 0 {
		select {
		case evt := <-sink.forwarded:
			if reflect.DeepEqual(evt.Frame, selector) {
				remaining--
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for the forwarded selector")
		}
	}

	values, handled, err := plane.(router.BroadcastDecoder).DecodeBroadcast(frame)
	if !handled || err != nil {
		t.Fatalf("fixture response decode: handled=%v error=%v", handled, err)
	}
	want := router.BroadcastEvent{Plane: plane.Name(), Frame: frame, Values: values}
	after, _ := sink.snapshot()
	calls := after[len(before):]
	if len(calls) == 0 || calls[0].name != "ApplyBroadcast" || !reflect.DeepEqual(calls[0].value, want) {
		t.Fatalf("first sink call = %v, want matching ApplyBroadcast event %+v", calls, want)
	}
	var published int
	for i, call := range calls {
		if call.name != "energy" {
			continue
		}
		published++
		if i != 1 || !reflect.DeepEqual(call.value, sink.replay.state.EnergyTotals()) {
			t.Fatalf("energy publication did not follow matching apply with the retained totals: %v", calls)
		}
	}
	if (publishes && published != 1) || (!publishes && published != 0) {
		t.Fatalf("got %d publications, want update=%v", published, publishes)
	}
}

func TestEnergyBroadcastValidatesWindowIdentity(t *testing.T) {
	now := time.Date(2026, time.February, 26, 12, 0, 0, 0, time.UTC)
	values := map[string]types.Value{
		"wh":     {Valid: true, Value: float32(1000)},
		"source": {Valid: true, Value: "gas"},
		"usage":  {Valid: true, Value: "heating"},
		"period": {Valid: true, Value: "day"},
		"year":   {Valid: true, Value: uint16(2026)},
		"month":  {Valid: true, Value: uint8(2)},
		"day":    {Valid: true, Value: uint8(26)},
	}
	for field, invalid := range map[string]any{
		"wh": "1000", "source": "environmental", "usage": "all", "period": "month",
		"year": uint16(2025), "month": uint8(1), "day": uint8(25),
	} {
		t.Run(field, func(t *testing.T) {
			provider := newRetainedSemanticState()
			provider.SetEnergyClock(func() time.Time { return now })
			fields := maps.Clone(values)
			fields[field] = types.Value{Valid: true, Value: invalid}
			if totals, ok := provider.ApplyBroadcast(router.BroadcastEvent{Values: fields}); ok || totals != nil {
				t.Fatalf("accepted incompatible %s: %+v", field, totals)
			}
			fields[field] = types.Value{Value: values[field].Value}
			if totals, ok := provider.ApplyBroadcast(router.BroadcastEvent{Values: fields}); ok || totals != nil {
				t.Fatalf("accepted invalid %s: %+v", field, totals)
			}
		})
	}
	provider := newRetainedSemanticState()
	provider.SetEnergyClock(func() time.Time { return now })
	values["source"] = types.Value{Valid: true, Value: "electricity"}
	values["usage"] = types.Value{Valid: true, Value: "hot_water"}
	values["period"] = types.Value{Valid: true, Value: "year"}
	for year, wh := range map[uint16]float32{2024: 3000, 2025: 2000, 2026: 1000, 2027: 4000} {
		values["year"] = types.Value{Valid: true, Value: year}
		values["wh"] = types.Value{Valid: true, Value: wh}
		if _, ok := provider.ApplyBroadcast(router.BroadcastEvent{Values: values}); ok != (year == 2025 || year == 2026) {
			t.Fatalf("year %d accepted = %v", year, ok)
		}
	}
	totals := provider.EnergyTotals()
	if got := totals.Electric.DHW.Yearly; !reflect.DeepEqual(got, []float64{2, 1}) {
		t.Fatalf("previous/current electricity hot water = %v, want [2 1]", got)
	}
}
