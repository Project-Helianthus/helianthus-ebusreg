package owner

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

// Statement fields, and the production mutation each assertion catches:
//   - controller serial: read from the registry entry at the controller address. Using the address as the serial keeps "serial-alpha" out of the statement.
//   - zone presence: an absent zone is dropped. Publishing it keeps instance 4.
//   - zone assignment and valve: copied from the zone snapshot. Dropping either leaves the assignment nil or the valve unreported.
//   - circuit activity: an inactive circuit is dropped. Publishing it keeps instance 3.
//   - cylinder instance: copied from the reported store. Dropping it leaves the cylinder list empty.
//   - generator serial: read from the boiler address. Using the controller serial instead keeps "generator-serial" out.
//   - heat-pump serial: a heat-pump device id with a serial. Using the controller serial instead keeps "pump-serial" out.
//   - nil publisher: publishThermalGraph returns without a statement.

type captureThermalPublisher struct {
	statements []heat.Statement
}

func (c *captureThermalPublisher) Publish(context.Context, semdriver.Session, heat.Statement) error {
	return nil
}

func (c *captureThermalPublisher) record(statement heat.Statement) {
	c.statements = append(c.statements, statement)
}

func TestThermalRegistration(t *testing.T) {
	reg := registry.NewDeviceRegistry(nil)
	reg.Register(registry.DeviceInfo{Address: 0x10, Manufacturer: "Family", DeviceID: "REG00", SerialNumber: "serial-alpha"})
	reg.Register(registry.DeviceInfo{Address: 0x11, Manufacturer: "Family", DeviceID: "EHP00", SerialNumber: "pump-serial"})
	reg.Register(registry.DeviceInfo{Address: 0x12, Manufacturer: "Family", DeviceID: "REG00", SerialNumber: "generator-serial"})
	assignment := uint16(0)
	valve := uint16(1)
	poller := &vaillantSemanticPoller{
		reg:                 reg,
		controller:          0x10,
		boilerAddress:       0x12,
		boiler:              &vaillantBoilerSnapshot{},
		dhw:                 &vaillantDhwSnapshot{},
		zones:               map[byte]*vaillantZoneSnapshot{2: {Instance: 2, Present: true, ConfigurationAssociatedCircuitRaw: &assignment, StateValveStatusRaw: &valve}, 4: {Instance: 4, Present: false}},
		circuits:            map[byte]*vaillantCircuitSnapshot{0: {Instance: 0, Active: true}, 3: {Instance: 3, Active: false}},
		solarCylinders:      map[byte]*vaillantCylinderSnapshot{7: {Instance: 7}},
		installationSession: &energyCatalogueSession{},
		installationCtx:     context.Background(),
	}
	captured := &captureThermalPublisher{}
	poller.RegisterThermalPublisher(&recordingThermalPublisher{capture: captured})
	if published, err := poller.publishThermalGraph(); !published || err != nil {
		t.Fatalf("registration returned published=%t, error=%v", published, err)
	}
	if len(captured.statements) != 1 {
		t.Fatalf("statements = %d", len(captured.statements))
	}
	got := captured.statements[0]
	if !got.ControllerPresent || got.ControllerSerial != "serial-alpha" || !got.GeneratorPresent || got.GeneratorSerial != "generator-serial" || !got.HotWater {
		t.Fatalf("statement identity = %+v", got)
	}
	if len(got.Zones) != 1 || got.Zones[0].Instance != 2 || !got.Zones[0].ValveReported || got.Zones[0].Assignment == nil || *got.Zones[0].Assignment != 0 {
		t.Fatalf("zones = %+v", got.Zones)
	}
	if len(got.Circuits) != 1 || got.Circuits[0].Instance != 0 {
		t.Fatalf("circuits = %+v", got.Circuits)
	}
	if len(got.Cylinders) != 1 || got.Cylinders[0].Instance != 7 {
		t.Fatalf("cylinders = %+v", got.Cylinders)
	}
	if len(got.HeatPumps) != 1 || got.HeatPumps[0].Serial != "pump-serial" {
		t.Fatalf("heat pumps = %+v", got.HeatPumps)
	}
	poller.thermalGraph = nil
	if published, err := poller.publishThermalGraph(); published || err != nil {
		t.Fatalf("registration without publisher returned published=%t, error=%v", published, err)
	}
	if len(captured.statements) != 1 {
		t.Fatal("nil publisher published another statement")
	}
	if published, err := (&vaillantSemanticPoller{}).publishThermalGraph(); published || err != nil {
		t.Fatalf("empty poller returned published=%t, error=%v", published, err)
	}
}

type recordingThermalPublisher struct {
	capture *captureThermalPublisher
}

func (r *recordingThermalPublisher) Publish(_ context.Context, _ semdriver.Session, statement heat.Statement) error {
	r.capture.record(statement)
	return nil
}

func TestThermalPublicationRefusalIsReturned(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	executed := make(chan thermalExecution, 1)
	poller, session := startThermalRefusalFixture(t, ctx, executed)
	refusal := errors.New("thermal graph refused")
	poller.RegisterThermalPublisher(refusedThermalPublisher{err: refusal})
	if published, err := poller.publishThermalGraph(); published || err != refusal {
		t.Fatalf("registration returned published=%t, error=%v", published, err)
	}

	for _, setting := range []struct {
		id      semreg.DefinitionID
		value   semreg.Value
		outcome operation.Outcome
	}{
		{"thermal.operation.set_temperature", testThermalQuantity("29465", -2), operation.OutcomeIndeterminate},
		{"thermal.operation.set_dhw_mode", semreg.Value{Kind: semreg.ValueSymbol, Symbol: &semreg.Symbol{Namespace: "thermal.mode.dhw", Token: "manual", Known: true}}, operation.OutcomeIndeterminate},
		{"thermal.operation.set_heat_generator_heating_flow_temperature_maximum", testThermalQuantity("3282125", -4), operation.OutcomeAcknowledgedUnverified},
	} {
		t.Run(string(setting.id), func(t *testing.T) {
			request := thermalRefusalRequest(t, ctx, session, setting.id, setting.value)
			result, err := session.ScopedOperations().Invoke(ctx, request)
			select {
			case execution := <-executed:
				if execution.err != refusal || execution.completion.Outcome != setting.outcome || execution.completion.Readback != nil {
					t.Fatalf("executor completion %+v, error %v", execution.completion, execution.err)
				}
			default:
				t.Fatalf("executor did not run: result %+v, error %v", result, err)
			}
			if err != nil || result.Delivery != operation.DeliverySent || result.KernelOutcome != setting.outcome {
				t.Fatalf("host completion %+v, error %v", result, err)
			}
		})
	}
}

func startThermalRefusalFixture(t *testing.T, ctx context.Context, executed chan<- thermalExecution) (*vaillantSemanticPoller, semdriver.Session) {
	t.Helper()
	zone := &zoneWire{value: math.Float32bits(20)}
	dhw := dhwSettingWire(
		[]byte{0x31, 0x15, 0xb5, 0x24, 8, 2, 1, 1, 0, 3, 0, 2, 0},
		[]byte{0x31, 0x15, 0xb5, 0x24, 6, 2, 0, 1, 0, 3, 0}, []byte{0, 0}, "matching")
	boiler := boilerCeilingWire(0x0e, "matching")
	wire := &zoneWire{respond: func(frame []byte) []byte {
		if reply := dhw.reply(frame); reply != nil {
			return reply
		}
		if reply := boiler.reply(frame); reply != nil {
			return reply
		}
		return zone.reply(frame)
	}}
	poller := dhwSettingPoller(ctx, wire, "controller-700")
	poller.reg.Register(registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant", DeviceID: "BAI00", SerialNumber: "synthetic-generator"})
	poller.boilerAddress = 0x08
	poller.zones = map[byte]*vaillantZoneSnapshot{selectedZone: {Instance: selectedZone, Present: true}}
	poller.thermalGraph = &diagnosticThermalPublisher{t: t, base: &heat.Publisher{}}
	factory := &zoneTestFactory{poller: poller, started: make(chan semdriver.Session, 1)}
	factory.acquire = func(ctx context.Context) {
		poller.readB524ValueLive(ctx, localZones.opcode, localZones.group, selectedZone, zoneTargetTemp)
		poller.readDhwUint16(ctx, dhwOperationMode)
		poller.readB509Value(ctx, 0x08, 0x0e04)
	}
	factory.wrapSession = func(session semdriver.Session) semdriver.Session {
		return observingThermalSession{Session: session, executed: executed}
	}
	session, _ := startThermalTestHost(t, ctx, life.Installation{
		Key: "thermal.synthetic", Bridge: "thermal.bridge", StateDir: t.TempDir(),
		Instances: []life.InstanceConfig{{Driver: "ebusreg", Instance: "synthetic", Enabled: true}},
	}, factory)
	return poller, session
}

func testThermalQuantity(coefficient string, exponent int32) semreg.Value {
	return semreg.Value{Kind: semreg.ValueQuantity, Quantity: &semreg.Quantity{
		Unit: "unit.kelvin", Number: semreg.Decimal{Coefficient: coefficient, Exponent10: exponent},
	}}
}

func thermalRefusalRequest(t *testing.T, ctx context.Context, session semdriver.Session, id semreg.DefinitionID, value semreg.Value) semdriver.OperationRequest {
	t.Helper()
	cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, route := range cut.SettingRoutes {
		if route.Operation.ID != id {
			continue
		}
		for _, snapshot := range cut.Snapshots {
			for _, capability := range snapshot.Capabilities {
				if capability.InstanceID == route.Route.CapabilityInstance {
					return semdriver.OperationRequest{
						AssetID: snapshot.AssetID, BindingID: route.Route.BindingID, CapabilityInstanceID: capability.InstanceID,
						Operation: route.Operation, Timeout: 5 * time.Second, Preconditions: []operation.Precondition{},
						ExpectedSemanticRevision: snapshot.Revisions.Semantic, ExpectedCapabilityRevision: snapshot.Revisions.Capabilities,
						ExpectedCapabilityInstanceRevision: capability.Revision, ExpectedDriverGeneration: route.Route.DriverGeneration,
						ExpectedSourceEpochID: route.Route.SourceEpochID,
						Arguments:             []semreg.TypedField{{ID: route.For.Key.FactID, Value: value}},
					}
				}
			}
		}
	}
	t.Fatalf("missing route %s among %d routes", id, len(cut.SettingRoutes))
	return semdriver.OperationRequest{}
}

type refusedThermalPublisher struct{ err error }

func (p refusedThermalPublisher) Publish(context.Context, semdriver.Session, heat.Statement) error {
	return p.err
}

type thermalExecution struct {
	completion semdriver.Completion
	err        error
}

type observingThermalSession struct {
	semdriver.Session
	executed chan<- thermalExecution
}

func (s observingThermalSession) RegisterExecutor(route semdriver.SettingRoute, executor semdriver.Executor) (func(), error) {
	return s.Session.RegisterExecutor(route, observingThermalExecutor{Executor: executor, executed: s.executed})
}

type observingThermalExecutor struct {
	semdriver.Executor
	executed chan<- thermalExecution
}

func (e observingThermalExecutor) Execute(ctx context.Context, dispatch semdriver.Dispatch) (semdriver.Completion, error) {
	completion, err := e.Executor.Execute(ctx, dispatch)
	e.executed <- thermalExecution{completion: completion, err: err}
	return completion, err
}
