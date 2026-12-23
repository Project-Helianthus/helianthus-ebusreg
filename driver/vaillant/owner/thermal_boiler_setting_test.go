package owner

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

func TestThermalBoilerCeilingsConfirmAddressedReadback(t *testing.T) {
	for _, setting := range []struct {
		name     string
		suffix   string
		register byte
	}{
		{"heating", "heat_generator_heating_flow_temperature_maximum", 0x0e},
		{"dhw charging", "heat_generator_dhw_charging_flow_temperature_maximum", 0x0f},
	} {
		for _, c := range []struct {
			name     string
			want     operation.Outcome
			relation operation.ReadbackRelation
		}{
			{"matching", operation.OutcomeApplied, operation.ReadbackConfirms},
			{"mismatching", operation.OutcomeConflict, operation.ReadbackContradicts},
			{"neighbour selector", operation.OutcomeAcknowledgedUnverified, ""},
			{"unavailable sentinel", operation.OutcomeAcknowledgedUnverified, ""},
		} {
			t.Run(setting.name+"/"+c.name, func(t *testing.T) {
				fixtureCtx, cancelFixture := context.WithCancel(context.Background())
				t.Cleanup(cancelFixture)
				wire := boilerCeilingWire(setting.register, c.name)
				session, poller := startBoilerCeilingSession(t, fixtureCtx, wire)
				setupCtx, cancelSetup := context.WithCancel(fixtureCtx)
				defer cancelSetup()
				request := boilerCeilingRequest(t, setupCtx, session, setting.suffix)
				// The readback mode takes effect only after a write. Exercise
				// the same initial refusal paths once per selector.
				if c.want == operation.OutcomeApplied {
					checkBoilerCeilingRefusals(t, setupCtx, session, request)
				}
				if len(wire.sentFrames()) != 2 {
					t.Fatalf("refused operations reached the bus: %x", wire.sentFrames())
				}
				// End setup before invoking so the request's timeout starts at admission.
				cancelSetup()
				result, err := session.ScopedOperations().Invoke(fixtureCtx, request)
				if err != nil || result.KernelOutcome != c.want || result.Delivery != operation.DeliverySent ||
					result.Acknowledgement != operation.AckAccepted || result.ReadbackRelation != c.relation {
					t.Fatalf("boiler result = %+v, %v, frames %x", result, err, wire.sentFrames())
				}
				frames := wire.sentFrames()
				wantWrite := []byte{0x31, 0x08, 0xb5, 0x09, 5, 0x0e, setting.register, 0x04, 0x71, 0x03}
				wantRead := []byte{0x31, 0x08, 0xb5, 0x09, 3, 0x0d, setting.register, 0x04}
				if len(frames) != 4 || !bytes.Equal(frames[2], wantWrite) || !bytes.Equal(frames[3], wantRead) {
					t.Fatalf("frames %x, want a single write %x followed by %x", frames, wantWrite, wantRead)
				}
				if c.want == operation.OutcomeApplied {
					updated := boilerCeilingRequest(t, fixtureCtx, session, setting.suffix)
					if updated.CapabilityInstanceID != request.CapabilityInstanceID || updated.ExpectedSemanticRevision == request.ExpectedSemanticRevision {
						t.Fatalf("readback did not advance the existing device setting: before %+v, after %+v", request, updated)
					}
					poller.reg.Register(registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant", DeviceID: "BAI00", SerialNumber: "replacement-boiler"})
					assertBoilerCeilingNotSent(t, fixtureCtx, session, updated)
					if len(wire.sentFrames()) != len(frames) {
						t.Fatal("an admitted route sent to the replacement boiler")
					}
				}
			})
		}
	}
}

// The route limits come from the native write rows. The hot-water charging
// ceiling is written up to 80 °C, and one DATA2c step above it is never sent.
func TestThermalBoilerCeilingRouteLimits(t *testing.T) {
	for _, c := range []struct {
		name, suffix, min, max, requested string
		register                          byte
		wire                              []byte // nil: refused before it is sent
	}{
		{"dhw 75", "heat_generator_dhw_charging_flow_temperature_maximum", "30315", "35315", "34815", 0x0f, []byte{0xb0, 0x04}},
		{"dhw 80", "heat_generator_dhw_charging_flow_temperature_maximum", "30315", "35315", "35315", 0x0f, []byte{0x00, 0x05}},
		{"dhw 80.0625", "heat_generator_dhw_charging_flow_temperature_maximum", "30315", "35315", "3532125", 0x0f, nil},
		{"heating 80", "heat_generator_heating_flow_temperature_maximum", "29315", "35315", "35315", 0x0e, []byte{0x00, 0x05}},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			var written []byte
			wire := &zoneWire{respond: func(frame []byte) []byte {
				if !bytes.HasPrefix(frame, []byte{0x31, 0x08, 0xb5, 0x09}) || len(frame) < 8 || frame[7] != 4 {
					return nil
				}
				if frame[5] == 0x0e {
					written = bytes.Clone(frame[8:10])
					return []byte{0x0e, frame[6], 4}
				}
				if frame[6] == c.register && written != nil {
					return append([]byte{0x0d, frame[6], 4}, written...)
				}
				return []byte{0x0d, frame[6], 4, 0x20, 0x03}
			}}
			session, _ := startBoilerCeilingSession(t, ctx, wire)
			request := boilerCeilingRequest(t, ctx, session, c.suffix)
			cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{})
			if err != nil {
				t.Fatal(err)
			}
			for _, route := range cut.SettingRoutes {
				if route.Operation.ID != request.Operation.ID {
					continue
				}
				wantMin := semreg.Decimal{Coefficient: c.min, Exponent10: -2}
				wantMax := semreg.Decimal{Coefficient: c.max, Exponent10: -2}
				if route.Limits == nil || route.Limits.Min.Number != wantMin || route.Limits.Max.Number != wantMax {
					t.Fatalf("limits = %+v, want %v to %v", route.Limits, wantMin, wantMax)
				}
			}
			exponent := int32(-2)
			if len(c.requested) == 7 {
				exponent = -4
			}
			request.Arguments[0].Value.Quantity.Number = semreg.Decimal{Coefficient: c.requested, Exponent10: exponent}
			before := len(wire.sentFrames())
			if c.wire == nil {
				assertBoilerCeilingNotSent(t, ctx, session, request)
				if frames := wire.sentFrames()[before:]; len(frames) != 0 {
					t.Fatalf("refused value reached the bus: %x", frames)
				}
				return
			}
			result, err := session.ScopedOperations().Invoke(ctx, request)
			frames := wire.sentFrames()[before:]
			if err != nil || result.KernelOutcome != operation.OutcomeApplied || result.ReadbackRelation != operation.ReadbackConfirms {
				t.Fatalf("result = %+v, %v, frames %x", result, err, frames)
			}
			wantWrite := append([]byte{0x31, 0x08, 0xb5, 0x09, 5, 0x0e, c.register, 0x04}, c.wire...)
			if len(frames) != 2 || !bytes.Equal(frames[0], wantWrite) {
				t.Fatalf("frames %x, want write %x and one readback", frames, wantWrite)
			}
		})
	}
}

func TestBoilerWritesStopAtWithdrawalFence(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wire := boilerCeilingWire(0x0e, "matching")
	session, poller := startBoilerCeilingSession(t, ctx, wire)
	request := boilerCeilingRequest(t, ctx, session, "heat_generator_heating_flow_temperature_maximum")
	const target = 0x08
	bound := boundBoilerConfig{poller: poller, target: target, authority: poller.nativeDeviceWitness(target).IdentityAuthority}
	registered := writeMethodRegistry{methods: make(map[semdriver.MemberID]semdriver.NativeMethod)}
	if err := native.DeclareQualifiedBoilerConfigWrites(registered, semdriver.NodeRef{}, "test-scope", bound.resolve); err != nil {
		t.Fatal(err)
	}
	method := registered.methods["maximum_dhw_flow_temperature_setpoint"]
	if method == nil {
		t.Fatal("DHW ceiling native hook was not registered")
	}
	(&Acquisition{poller: poller}).Suspend()
	defer poller.ResumeAcquisition()
	t.Run("managed", func(t *testing.T) {
		before := len(wire.sentFrames())
		result, err := session.ScopedOperations().Invoke(ctx, request)
		frames := wire.sentFrames()[before:]
		if err != nil || result.Delivery != operation.DeliveryNotSent || len(frames) != 0 {
			t.Fatalf("suspended managed ceiling delivery = %v, error %v, frames %x", result.Delivery, err, frames)
		}
	})
	t.Run("native", func(t *testing.T) {
		before := len(wire.sentFrames())
		_, err := method(ctx, []byte(`55.0625`))
		frames := wire.sentFrames()[before:]
		if !errors.Is(err, errBoilerConfigRoute) || len(frames) != 0 {
			t.Fatalf("suspended native boiler hook error = %v, frames %x", err, frames)
		}
	})
}

func startBoilerCeilingSession(t *testing.T, ctx context.Context, wire *zoneWire) (semdriver.Session, *vaillantSemanticPoller) {
	t.Helper()
	bus := protocol.NewBus(wire, protocol.BusConfig{}, 8)
	bus.Run(ctx)
	poller := &vaillantSemanticPoller{
		reg: newTestRegistry(
			registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant", DeviceID: "BAI00", SerialNumber: "synthetic-boiler"},
			registry.DeviceInfo{Address: 0x15, Manufacturer: "Vaillant", DeviceID: "controller-700", SerialNumber: "synthetic-controller"},
		),
		controller:    0x15,
		boilerAddress: 0x08, source: 0x31, bus: bus, scheduler: engine.NewSemanticReadScheduler(),
		requestTimeout: time.Second, dhwStaleTTL: 15 * time.Minute,
		thermalGraph: &diagnosticThermalPublisher{t: t, base: &heat.Publisher{}},
	}
	factory := &zoneTestFactory{poller: poller, started: make(chan semdriver.Session, 1), acquire: func(ctx context.Context) {
		poller.readB509Value(ctx, 0x08, 0x0e04)
		poller.readB509Value(ctx, 0x08, 0x0f04)
	}}
	host, err := runtime.OpenHost(ctx, life.Installation{
		Key: "thermal.synthetic", Bridge: "thermal.bridge", StateDir: t.TempDir(),
		Instances: []life.InstanceConfig{{Driver: "ebusreg", Instance: "synthetic", Enabled: true}},
	}, runtime.HostOptions{}, factory)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = host.Close(context.Background()) })
	if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := host.WaitInitial(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case session := <-factory.started:
		return session, poller
	default:
		t.Fatal("boiler acquisition did not publish")
		return nil, nil
	}
}

func boilerCeilingRequest(t *testing.T, ctx context.Context, session semdriver.Session, suffix string) semdriver.OperationRequest {
	t.Helper()
	cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{})
	if err != nil || len(cut.SettingRoutes) != 2 {
		t.Fatalf("capture boiler limits: routes %v, snapshots %d, error %v", cut.SettingRoutes, len(cut.Snapshots), err)
	}
	var snap semreg.Snapshot
	for _, candidate := range cut.Snapshots {
		if len(candidate.Capabilities) != 0 {
			snap = candidate
		}
	}
	for _, route := range cut.SettingRoutes {
		if route.Operation.ID != semreg.DefinitionID("thermal.operation.set_"+suffix) {
			continue
		}
		for _, capability := range snap.Capabilities {
			if capability.InstanceID == route.Route.CapabilityInstance {
				generator := false
				for _, resource := range snap.Resources {
					generator = generator || (resource.ResourceID == route.For.Subject.ID && resource.Kind == "resource.heat_generator")
				}
				if !generator || capability.Definition.ID != semreg.DefinitionID("thermal.capability.set_"+suffix) ||
					route.For.Key.FactID != semreg.DefinitionID("thermal.limit."+suffix) {
					t.Fatalf("route did not bind %s to the generator: %+v", suffix, route)
				}
				return semdriver.OperationRequest{
					AssetID: snap.AssetID, BindingID: route.Route.BindingID, CapabilityInstanceID: capability.InstanceID,
					Operation: route.Operation, Timeout: 3 * time.Second, Preconditions: []operation.Precondition{},
					ExpectedSemanticRevision: snap.Revisions.Semantic, ExpectedCapabilityRevision: snap.Revisions.Capabilities,
					ExpectedCapabilityInstanceRevision: capability.Revision, ExpectedDriverGeneration: route.Route.DriverGeneration,
					ExpectedSourceEpochID: route.Route.SourceEpochID,
					Arguments: []semreg.TypedField{{ID: semreg.DefinitionID("thermal.limit." + suffix), Value: semreg.Value{
						Kind: semreg.ValueQuantity, Quantity: &semreg.Quantity{Unit: "unit.kelvin", Number: semreg.Decimal{Coefficient: "3282125", Exponent10: -4}},
					}}},
				}
			}
		}
	}
	t.Fatalf("missing boiler setting %s", suffix)
	return semdriver.OperationRequest{}
}

func checkBoilerCeilingRefusals(t *testing.T, ctx context.Context, session semdriver.Session, request semdriver.OperationRequest) {
	t.Helper()
	stale := request
	stale.ExpectedDriverGeneration = "999"
	assertBoilerCeilingNotSent(t, ctx, session, stale)
	wrong := request
	wrong.BindingID = "binding.other-boiler"
	assertBoilerCeilingNotSent(t, ctx, session, wrong)
	for _, number := range []semreg.Decimal{{Coefficient: "32821", Exponent10: -2}, {Coefficient: "37315", Exponent10: -2}} {
		invalid := request
		invalid.Arguments = []semreg.TypedField{{ID: request.Arguments[0].ID, Value: semreg.Value{
			Kind: semreg.ValueQuantity, Quantity: &semreg.Quantity{Unit: "unit.kelvin", Number: number},
		}}}
		assertBoilerCeilingNotSent(t, ctx, session, invalid)
	}
}

func assertBoilerCeilingNotSent(t *testing.T, ctx context.Context, session semdriver.Session, request semdriver.OperationRequest) {
	t.Helper()
	result, err := session.ScopedOperations().Invoke(ctx, request)
	if err != nil || result.Delivery != operation.DeliveryNotSent {
		t.Fatalf("unowned boiler dispatch = %+v, %v", result, err)
	}
}

func boilerCeilingWire(register byte, mode string) *zoneWire {
	wrote := false
	return &zoneWire{respond: func(frame []byte) []byte {
		if !bytes.HasPrefix(frame, []byte{0x31, 0x08, 0xb5, 0x09}) || len(frame) < 8 || frame[7] != 4 {
			return nil
		}
		opcode, selector := frame[5], frame[6]
		if opcode == 0x0e && selector == register {
			wrote = true
			return []byte{0x0e, selector, 4}
		}
		if opcode != 0x0d || (selector != 0x0e && selector != 0x0f) {
			return nil
		}
		if wrote && selector == register {
			switch mode {
			case "matching":
				return []byte{0x0d, selector, 4, 0x71, 0x03}
			case "neighbour selector":
				return []byte{0x0d, selector ^ 1, 4, 0x71, 0x03}
			case "unavailable sentinel":
				return []byte{0x0d, selector, 4, 0, 0x80}
			}
		}
		return []byte{0x0d, selector, 4, 0x20, 0x03}
	}}
}
