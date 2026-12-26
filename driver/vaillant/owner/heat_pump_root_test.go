package owner

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/productids"
)

// newLoneHeatPumpPoller is the owner as it is constructed, on a simulated bus
// where the only device is a heat pump.
func newLoneHeatPumpPoller(deviceID string, bus *refrigerantBus, recorder *pumpRecorder) *vaillantSemanticPoller {
	reg := registry.NewDeviceRegistry(nil)
	reg.Register(registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant", DeviceID: deviceID, SerialNumber: "synthetic-pump"})
	p := newVaillantSemanticPoller(Config{ScanSource: 0x31}, Substrate{Registry: reg}, newRetainedSemanticState(), nil, nil)
	p.sendFrameFn = bus.send
	p.nowFn = func() time.Time { return time.Unix(100, 0) }
	p.pauseFn = func(ctx context.Context, _ time.Duration) bool { return ctx.Err() == nil }
	p.installationSession, p.installationCtx = recorder, context.Background()
	return p
}

func TestHeatPumpAloneOnTheBusIsTheRootAndStartupCompletes(t *testing.T) {
	bus := &refrigerantBus{replies: map[string]string{
		evaporatingRequest: "0201a70e000080c0", speedRequest: "02010d0ae1fa6a42", pressureRequest: "02016a0933334341",
	}}
	recorder := &pumpRecorder{}
	p := newLoneHeatPumpPoller("HMU00", bus, recorder)
	runStartupTasks(t, p)

	batch := recorder.staged[len(recorder.staged)-1]
	kinds := make(map[semreg.DefinitionID]semreg.ResourceID)
	for _, resource := range batch.ResourceUpserts {
		kinds[resource.Kind] = resource.ResourceID
	}
	for _, kind := range []semreg.DefinitionID{"resource.heat_generator", "resource.refrigerant_circuit", "resource.compressor"} {
		if kinds[kind] == "" {
			t.Fatalf("no %s in %+v", kind, batch.ResourceUpserts)
		}
	}
	if !strings.HasPrefix(string(kinds["resource.heat_generator"]), "thermal.generator.") {
		t.Fatalf("root %s", kinds["resource.heat_generator"])
	}

	got := make(map[semreg.DefinitionID]string)
	for _, fact := range batch.FactUpserts {
		resource := semreg.ResourceID(*fact.Key.Dimensions[0].Value.Text)
		got[fact.Key.FactID] = plainDecimal(fact.Value.Quantity.Number) + " " + string(fact.Value.Quantity.Unit) + " " + string(resource)
	}
	refrigerant, compressor := string(kinds["resource.refrigerant_circuit"]), string(kinds["resource.compressor"])
	wantFacts := map[semreg.DefinitionID]string{
		"thermal.measurement.refrigerant_evaporating_temperature": "269.15 unit.kelvin " + refrigerant,
		"thermal.measurement.refrigerant_high_side_pressure":      "1321325 unit.pascal " + refrigerant,
		"thermal.measurement.compressor_speed":                    "58.745 unit.reciprocal_second " + compressor,
	}
	if !reflect.DeepEqual(got, wantFacts) {
		t.Fatalf("facts %v, want %v", got, wantFacts)
	}
}

// runStartupTasks runs the startup tasks of the schedule in their order and
// checks that the startup completes.
func runStartupTasks(t *testing.T, p *vaillantSemanticPoller) {
	t.Helper()
	state := publishedProvider(p)
	if phase := state.StartupPhase(); phase != semanticStartupPhaseBootInit {
		t.Fatalf("phase before the startup tasks = %s", phase)
	}
	for _, task := range p.pollSchedule().initial {
		task.refresh(context.Background())
	}
	if phase, reason := state.StartupPhase(), state.StartupReason(); phase != semanticStartupPhaseLiveReady || reason != "" {
		t.Fatalf("phase %s, reason %q", phase, reason)
	}
}

// A heat pump without refrigerant registers has no refrigerant task: the
// startup completes all the same.
func TestHeatPumpWithoutRefrigerantRegistersCompletesStartup(t *testing.T) {
	recorder := &pumpRecorder{}
	runStartupTasks(t, newLoneHeatPumpPoller("VWL00", &refrigerantBus{}, recorder))
	if batch := recorder.staged[len(recorder.staged)-1]; len(batch.ResourceUpserts) != 4 || len(batch.FactUpserts) != 0 {
		t.Fatalf("batch %+v", batch)
	}
}

func TestHeatPumpStartupWithCachedBoiler(t *testing.T) {
	recorder := &pumpRecorder{}
	p := newLoneHeatPumpPoller("VWL00", &refrigerantBus{}, recorder)
	state := publishedProvider(p)
	pressure := 1.5
	cached := &output.BoilerStatus{State: output.BoilerState{WaterPressureBar: &pressure}}
	state.SetBoilerStatusFromCache(cached)
	p.HydrateFromCache(cacheHydrationFromSnapshot(output.SemanticCacheSnapshot{Boiler: cached}))
	if phase := state.StartupPhase(); phase != semanticStartupPhaseCacheLoadedStale || p.boiler == nil {
		t.Fatalf("cached startup phase = %s, boiler = %+v", phase, p.boiler)
	}

	for _, task := range p.pollSchedule().initial {
		task.refresh(context.Background())
	}
	if len(recorder.staged) == 0 {
		t.Error("no heat-pump graph was published")
	} else if batch := recorder.staged[len(recorder.staged)-1]; len(batch.ResourceUpserts) != 4 {
		t.Errorf("heat-pump graph has %d resources, want 4", len(batch.ResourceUpserts))
	}
	if phase, reason := state.StartupPhase(), state.StartupReason(); phase != semanticStartupPhaseLiveReady || reason != "" {
		t.Errorf("phase %s, reason %q", phase, reason)
	}
	if got := state.BoilerStatus(); !reflect.DeepEqual(got, cached) {
		t.Errorf("retained boiler status = %+v, want %+v", got, cached)
	}
}

// A controller that the bus has, or had, keeps its place while it does not
// answer. Each input, and the mutation the case catches:
//   - a root discovered earlier: the controllerEverDiscovered term removed;
//   - a catalogued controller: the regulator capability term removed.
func TestHeatPumpDoesNotReplaceAControllerThatDoesNotAnswer(t *testing.T) {
	for name, set := range map[string]func(*vaillantSemanticPoller){
		"discovered earlier": func(p *vaillantSemanticPoller) { p.controllerEverDiscovered = true },
		"catalogued":         func(p *vaillantSemanticPoller) { p.regulatorCapability = productids.ControllerPresent },
	} {
		t.Run(name, func(t *testing.T) {
			recorder := &pumpRecorder{}
			p := newLoneHeatPumpPoller("HMU00", &refrigerantBus{}, recorder)
			set(p)
			if _, err := p.publishThermalGraph(); err != nil {
				t.Fatal(err)
			}
			if len(recorder.staged) != 0 || publishedProvider(p).StartupPhase() != semanticStartupPhaseBootInit {
				t.Fatalf("staged %+v, phase %s", recorder.staged, publishedProvider(p).StartupPhase())
			}
		})
	}
}
