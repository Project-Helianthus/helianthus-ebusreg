package driver

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/thermal"
)

func TestPortalHeatingLimitUsesAcquiredGenerator(t *testing.T) {
	var generators []semreg.ResourceID
	for _, profile := range []struct {
		key            semdriver.InstanceKey
		withController bool
		wireLimit      uint32
		kelvin         string
	}{
		{"controller-installation", true, 70 * 16, "34315"},
		{"standalone-boiler", false, 65 * 16, "33815"},
	} {
		t.Run(string(profile.key), func(t *testing.T) {
			original, replacement := testPortalHeatingLimit(t, profile.key, profile.withController, profile.wireLimit, profile.kelvin)
			generators = append(generators, original, replacement)
		})
	}
	seen := map[semreg.ResourceID]bool{}
	for _, id := range generators {
		if seen[id] {
			t.Fatalf("generator identity reused across instances or replacements: %s", id)
		}
		seen[id] = true
	}
}

func testPortalHeatingLimit(t *testing.T, key semdriver.InstanceKey, withController bool, wireLimit uint32, kelvin string) (semreg.ResourceID, semreg.ResourceID) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	const boiler, controller = 0x08, 0x15
	var limit atomic.Uint32
	limit.Store(wireLimit)
	wire := portalBoilerWire(boiler, controller, withController, &limit)
	devices := registry.NewDeviceRegistry(nil)
	identity := registry.DeviceInfo{Address: boiler, Manufacturer: "Vaillant", DeviceID: "BAI00", SerialNumber: "synthetic-boiler"}
	devices.Register(identity)
	if withController {
		devices.Register(registry.DeviceInfo{Address: controller, Manufacturer: "Vaillant", DeviceID: "controller-700", SerialNumber: "synthetic-controller"})
	}
	bus := protocol.NewBus(wire, protocol.BusConfig{Observer: protocol.BusObserverFunc(wire.observe)}, 0)
	bus.Run(ctx)
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{Bus: bus, Transport: wire, Registry: devices}, nil
	})
	plans, err := factory.Plan(semdriver.Config{Instance: string(key), Enabled: true,
		Transport: json.RawMessage(`{"scan_source":49}`), Options: optionsWithoutStartupScan(t, nil)})
	if err != nil || len(plans) != 1 {
		t.Fatalf("plan = %v, %v", plans, err)
	}
	built, err := factory.Construct(ctx, plans[0])
	if err != nil {
		t.Fatal(err)
	}
	steps := built.(*instance)
	steps.HoldPolling()
	base := time.Now()
	var elapsed atomic.Int64
	steps.SetPollTiming(func() time.Time { return base.Add(time.Duration(elapsed.Load())) }, func(context.Context, time.Duration) bool { return true })
	service, err := runtime.NewCutService(runtime.Options{
		Incarnation: "synthetic", Clock: portalBoilerClock{vendorKernelClock{base}, &elapsed},
		EvaluateMonotonic: semreg.MonotonicPoint{ClockEpochID: "clock.synthetic", Nanoseconds: "0"},
	})
	if err != nil {
		t.Fatal(err)
	}
	kernel, err := service.OpenSession(runtime.SessionSpec{Driver: Kind, Instance: key, Asset: "asset:synthetic",
		Source: "source:synthetic", Epoch: "epoch:synthetic", Generation: "1", Validators: []semreg.PackValidator{thermal.New()}, Graph: true})
	if err != nil {
		t.Fatal(err)
	}
	native := newIndexedSession(key).registry.(*indexedRegistry)
	native.methods = make(map[semdriver.MemberKey]semdriver.NativeMethod)
	if err := built.Start(ctx, vendorKernelSession{native: native, kernel: kernel}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { built.Stop(context.Background()) })

	contribution := func() []byte {
		t.Helper()
		wire.drainRequests()
		data, err := factory.PortalContribution(key)
		if requests := wire.drainRequests(); err != nil || len(requests) != 0 {
			t.Fatalf("Portal contribution: %v, requests %v", err, requests)
		}
		return data
	}
	initial := contribution()
	var document portalContribution
	if err := json.Unmarshal(initial, &document); err != nil {
		t.Fatal(err)
	}
	if document.Contributor.DriverID != string(key) || len(document.Fields) != 1 {
		t.Fatalf("contribution for %s: %+v", key, document)
	}
	field := document.Fields[0]
	before := vendorSnapshot(t, kernel)
	if len(before.Resources) != 0 {
		t.Fatalf("resources before discovery: %+v", before.Resources)
	}
	assertPortalHeatingFactAbsent(t, before, field)

	assertSteppedRefresh(t, steps.RunRefreshStep, "discovery")
	assertSteppedRefresh(t, steps.RunRefreshStep, "boiler_fast")
	discovered := vendorSnapshot(t, kernel)
	generator := portalFixtureGenerator(t, native, discovered, withController)
	if slices.ContainsFunc(discovered.Services, func(service semreg.ServiceInstance) bool { return service.Definition == field.ServiceRef }) {
		t.Fatal("generator service was published without a ceiling sample")
	}
	assertPortalHeatingFactAbsent(t, discovered, field)

	assertSteppedRefresh(t, steps.RunRefreshStep, "boiler_medium")
	assertPortalHeatingFact(t, vendorSnapshot(t, kernel), field, generator, kelvin)

	identity.SerialNumber = "synthetic-replacement"
	devices.Register(identity)
	limit.Store(0x8000)
	elapsed.Add(int64(30 * time.Minute))
	assertSteppedRefresh(t, steps.RunRefreshStep, "boiler_medium")
	unsupported := vendorSnapshot(t, kernel)
	replacement := portalFixtureGenerator(t, native, unsupported, withController)
	if !slices.ContainsFunc(unsupported.Services, func(service semreg.ServiceInstance) bool {
		return service.Definition == field.ServiceRef && service.Resource != nil && *service.Resource == replacement
	}) || !slices.ContainsFunc(unsupported.Facts, func(fact semreg.FactEnvelope) bool {
		return fact.Key.FactID == "thermal.limit.heat_generator_dhw_charging_flow_temperature_maximum" && len(fact.Candidates) == 1
	}) {
		t.Fatal("the replacement did not publish its service and other ceiling")
	}
	assertPortalHeatingFactAbsent(t, unsupported, field)

	limit.Store(60 * 16)
	elapsed.Add(int64(30 * time.Minute))
	assertSteppedRefresh(t, steps.RunRefreshStep, "boiler_medium")
	assertPortalHeatingFact(t, vendorSnapshot(t, kernel), field, replacement, "33315")
	if !slices.Equal(initial, contribution()) {
		t.Fatal("generator replacement changed the instance descriptor")
	}
	return generator, replacement
}

type portalBoilerClock struct {
	vendorKernelClock
	elapsed *atomic.Int64
}

func (c portalBoilerClock) Now() time.Time {
	return c.vendorKernelClock.Now().Add(time.Duration(c.elapsed.Load()))
}

func (c portalBoilerClock) Sample() (uint64, error) {
	return uint64(time.Since(c.start).Nanoseconds() + c.elapsed.Load()), nil
}

func portalBoilerWire(boiler, controller byte, withController bool, limit *atomic.Uint32) *steppedPassWire {
	return &steppedPassWire{requested: make(chan struct{}), answer: func(command []byte) ([]byte, bool) {
		switch command[3] {
		case 0x24:
			return []byte{0}, !withController || command[1] != controller
		case 0x09:
			if command[1] == boiler && command[4] == 3 && command[5] == 0x0d {
				var value uint16
				switch binary.BigEndian.Uint16(command[6:8]) {
				case 0x0e04:
					value = uint16(limit.Load())
				case 0x0f04:
					value = 75 * 16
				case 0x1800:
					value = 40 * 16
				default:
					return []byte{0}, true
				}
				return binary.LittleEndian.AppendUint16(slices.Clone(command[5:8]), value), true
			}
			return []byte{0}, true
		}
		return nil, false
	}}
}

func portalFixtureGenerator(t *testing.T, native *indexedRegistry, snapshot semreg.Snapshot, withController bool) semreg.ResourceID {
	t.Helper()
	row := readBusQuery[struct {
		ResourceID semreg.ResourceID `json:"resource_id"`
	}](t, native, "boiler_status", nil)
	at := slices.IndexFunc(snapshot.Resources, func(resource semreg.Resource) bool {
		return resource.ResourceID == row.ResourceID && resource.Kind == "resource.heat_generator"
	})
	if at < 0 || (snapshot.Resources[at].Anchor.Parent != nil) != withController {
		t.Fatalf("generator %q in owner graph: %+v", row.ResourceID, snapshot.Resources)
	}
	return row.ResourceID
}

func assertPortalHeatingFactAbsent(t *testing.T, snapshot semreg.Snapshot, field portalField) {
	t.Helper()
	for _, fact := range snapshot.Facts {
		if fact.Key.FactID == field.Ref.ID && len(fact.Candidates) != 0 {
			t.Fatalf("unexpected limit candidate: %+v", fact)
		}
	}
}

func assertPortalHeatingFact(t *testing.T, snapshot semreg.Snapshot, field portalField, generator semreg.ResourceID, kelvin string) {
	t.Helper()
	var candidates []semreg.FactCandidate
	for _, fact := range snapshot.Facts {
		if fact.Key.FactID == field.Ref.ID {
			candidates = append(candidates, fact.Candidates...)
		}
	}
	if len(candidates) != 1 {
		t.Fatalf("limit candidates = %+v, want one for %s", candidates, generator)
	}
	fact := candidates[0]
	dimensions := fact.Key.Dimensions
	if fact.Key.PackID != field.Ref.Pack.ID || fact.Key.PackVersion != field.Ref.Pack.Version ||
		len(dimensions) != 1 || dimensions[0].ID != "thermal.dimension.heat_generator" ||
		dimensions[0].Value.Text == nil || *dimensions[0].Value.Text != string(generator) ||
		fact.Quality.Qualification != semreg.QualificationQualified || fact.Quality.Promotion != semreg.PromotionPromoted ||
		fact.Value == nil || fact.Value.Quantity == nil || fact.Value.Quantity.Unit != field.UnitRef.ID ||
		fact.Value.Quantity.Number != (semreg.Decimal{Coefficient: kelvin, Exponent10: -2}) {
		t.Fatalf("published limit for %s = %+v, want %s × 10⁻² K", generator, fact, kelvin)
	}
	at := slices.IndexFunc(snapshot.Services, func(service semreg.ServiceInstance) bool {
		return service.Definition == field.ServiceRef && service.Resource != nil && *service.Resource == generator &&
			fact.BindingID != nil && service.BindingID == *fact.BindingID
	})
	if at < 0 {
		t.Fatalf("no matching service for %s: %+v", generator, snapshot.Services)
	}
	service := snapshot.Services[at]
	if !slices.ContainsFunc(snapshot.Capabilities, func(capability semreg.CapabilityInstance) bool {
		return capability.Definition == field.CapabilityRef && capability.ServiceInstance == service.InstanceID &&
			capability.BindingID == service.BindingID && capability.SourceEpochID == service.SourceEpochID &&
			capability.DriverGeneration == service.DriverGeneration
	}) {
		t.Fatalf("no matching capability for %s: %+v", generator, snapshot.Capabilities)
	}
}
