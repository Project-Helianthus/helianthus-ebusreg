package owner

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/nativepoints"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

const otherZone = selectedZone + 1

type settingRegister struct {
	group, instance byte
	register        uint16
}

// settingBus is a synthetic controller: register values, description records
// and the effects its writes have. A description without a range answers a
// record that states none.
type settingBus struct {
	values map[settingRegister][]byte
	ranges map[settingRegister][3]float32
	// effect applies an accepted write; nil stores the payload.
	effect func(*settingBus, settingRegister, []byte)
	nack   settingRegister
}

func zoneRegister(zone byte, register uint16) settingRegister {
	return settingRegister{3, zone, register}
}

func float32Bytes(value float32) []byte {
	return binary.LittleEndian.AppendUint32(nil, math.Float32bits(value))
}

func newSettingBus(zones ...byte) *settingBus {
	bus := &settingBus{values: map[settingRegister][]byte{
		{1, 0, 3}: {1, 0},
		{1, 0, 4}: float32Bytes(45),
	}, ranges: map[settingRegister][3]float32{}}
	for _, zone := range zones {
		// Each zone holds its own manual setpoint, which identifies its resource.
		bus.values[zoneRegister(zone, 0x22)] = float32Bytes(20 + float32(zone-selectedZone))
		bus.values[zoneRegister(zone, 0x06)] = []byte{1, 0}
		bus.values[zoneRegister(zone, 0x08)] = float32Bytes(19)
		bus.values[zoneRegister(zone, 0x26)] = float32Bytes(3)
		bus.values[zoneRegister(zone, 0x0e)] = []byte{0}
		bus.values[zoneRegister(zone, 0x1b)] = []byte{0, 0}
	}
	return bus
}

func (b *settingBus) wire() *zoneWire {
	return &zoneWire{respond: func(frame []byte) []byte {
		if !bytes.HasPrefix(frame, []byte{zoneTestSource, zoneTestTarget, 0xb5, 0x24}) {
			return nil
		}
		body := frame[5:]
		switch {
		case len(body) == 5 && body[0] == 1:
			key := settingRegister{body[1], body[2], binary.LittleEndian.Uint16(body[3:])}
			spans, ok := b.ranges[key]
			if !ok {
				return []byte{0}
			}
			reply := []byte{key.group, body[3], body[4]}
			for _, span := range spans {
				reply = append(reply, float32Bytes(span)...)
			}
			return reply
		case len(body) == 6 && body[0] == 2 && body[1] == 0:
			key := settingRegister{body[2], body[3], binary.LittleEndian.Uint16(body[4:])}
			value, ok := b.values[key]
			if !ok {
				return nil
			}
			return append([]byte{2, key.group, body[4], body[5]}, value...)
		case len(body) > 6 && body[0] == 2 && body[1] == 1:
			key := settingRegister{body[2], body[3], binary.LittleEndian.Uint16(body[4:])}
			if key == b.nack {
				return nil
			}
			if b.effect != nil {
				b.effect(b, key, slices.Clone(body[6:]))
			} else {
				b.values[key] = slices.Clone(body[6:])
			}
			return []byte{0}
		}
		return nil
	}}
}

func readFrame(key settingRegister) []byte {
	return []byte{zoneTestSource, zoneTestTarget, 0xb5, 0x24, 6, 2, 0, key.group, key.instance, byte(key.register), byte(key.register >> 8)}
}

func writeFrameBytes(key settingRegister, payload ...byte) []byte {
	frame := []byte{zoneTestSource, zoneTestTarget, 0xb5, 0x24, byte(6 + len(payload)), 2, 1, key.group, key.instance, byte(key.register), byte(key.register >> 8)}
	return append(frame, payload...)
}

func describeFrameBytes(key settingRegister) []byte {
	return []byte{zoneTestSource, zoneTestTarget, 0xb5, 0x24, 5, 1, key.group, key.instance, byte(key.register), byte(key.register >> 8)}
}

func isWriteFrame(frame []byte) bool { return len(frame) > 11 && frame[5] == 2 && frame[6] == 1 }

func writeFramesOf(frames [][]byte) [][]byte {
	var writes [][]byte
	for _, frame := range frames {
		if isWriteFrame(frame) {
			writes = append(writes, frame)
		}
	}
	return writes
}

func settingPoller(ctx context.Context, wire *zoneWire, family string, zones ...byte) *vaillantSemanticPoller {
	bus := protocol.NewBus(wire, protocol.BusConfig{}, 8)
	bus.Run(ctx)
	p := &vaillantSemanticPoller{
		reg:    newTestRegistry(registry.DeviceInfo{Address: zoneTestTarget, Manufacturer: "Vaillant", DeviceID: family, SerialNumber: "synthetic-controller"}),
		source: zoneTestSource, controller: zoneTestTarget, bus: bus, scheduler: engine.NewSemanticReadScheduler(),
		dhw: &vaillantDhwSnapshot{}, dhwStaleTTL: 15 * time.Minute, requestTimeout: time.Second,
		zones: map[byte]*vaillantZoneSnapshot{},
	}
	for _, zone := range zones {
		p.zones[zone] = &vaillantZoneSnapshot{Instance: zone, Present: true}
	}
	return p
}

// sweepZoneStates feeds the special function state of each zone through the
// register sweep, which is the only poll that reads it.
func sweepZoneStates(ctx context.Context, p *vaillantSemanticPoller, family string, zones []byte) {
	reads := native.RegisterSweep(nativepoints.DeviceClassController, family,
		map[native.RegisterGroup][]byte{{Opcode: localZones.opcode, Group: localZones.group}: zones}, nil)
	witness := p.nativeDeviceWitness(zoneTestTarget)
	for _, read := range reads {
		if read.Selector.Opcode != localZones.opcode || read.Selector.Group != localZones.group || read.Selector.Register != zoneSpecialFunctionState {
			continue
		}
		request := read.Request(zoneTestSource, zoneTestTarget)
		request.FrameType = protocol.FrameTypeInitiatorTarget
		if reply, err := p.bus.Send(ctx, request); err == nil && reply != nil {
			_, fresh := p.sweepFreshness(sweepWatch(sweepKey{zoneTestTarget, read.Selector}), read.Selector.Opcode)
			p.observeSweptControllerRead(request, read, witness, reply.Data, p.now(), fresh)
		}
	}
}

// startSettingOwner also returns the poller behind the session.
func startSettingOwner(t *testing.T, ctx context.Context, wire *zoneWire, family string, zones ...byte) (semdriver.Session, *vaillantSemanticPoller) {
	t.Helper()
	return startSettingPoller(t, ctx, wire, settingPoller(ctx, wire, family, zones...), family, zones...)
}

// startSettingPoller starts the session of a prepared poller.
func startSettingPoller(t *testing.T, ctx context.Context, wire *zoneWire, poller *vaillantSemanticPoller, family string, zones ...byte) (semdriver.Session, *vaillantSemanticPoller) {
	t.Helper()
	return startSettingFixture(t, ctx, wire, poller, func(ctx context.Context) {
		poller.readDhwUint16(ctx, dhwOperationMode)
		poller.readDhwFloat(ctx, dhwTargetTemp)
		for _, zone := range zones {
			for _, register := range []uint16{zoneTargetTemp, zoneHeatingOpMode, zoneQuickVetoTemp, zoneQuickVetoDuration} {
				poller.readB524ValueLive(ctx, localZones.opcode, localZones.group, zone, register)
			}
		}
		if len(zones) != 0 {
			sweepZoneStates(ctx, poller, family, zones)
		}
	})
}

func startSettingFixture(t *testing.T, ctx context.Context, wire *zoneWire, poller *vaillantSemanticPoller, acquire func(context.Context)) (semdriver.Session, *vaillantSemanticPoller) {
	t.Helper()
	poller.thermalGraph = &diagnosticThermalPublisher{t: t, base: &heat.Publisher{}}
	factory := &zoneTestFactory{poller: poller, started: make(chan semdriver.Session, 1), acquire: acquire}
	host, err := runtime.OpenHost(ctx, life.Installation{
		Key: "thermal.synthetic", Bridge: "thermal.bridge", StateDir: t.TempDir(),
		Instances: []life.InstanceConfig{{Driver: "ebusreg", Instance: "synthetic", Enabled: true}},
	}, runtime.HostOptions{}, factory)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { releaseTestHost(host) })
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
		status, _ := host.Snapshot(life.Ref{Driver: "ebusreg", Instance: "synthetic"})
		t.Fatalf("acquisition did not publish: %+v, frames %x", status, wire.sentFrames())
		return nil, nil
	}
}

// releaseTestHost ends a fixture host after its test has read every outcome.
// The context is already canceled: the host stops its driver without first
// publishing the withdrawal of facts that are discarded with it. The tests that
// restart a host close it with a live context and check the result.
func releaseTestHost(host *runtime.Runtime) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = host.Close(ctx)
}

func startZoneModeSession(t *testing.T, ctx context.Context, wire *zoneWire, family string, zones ...byte) semdriver.Session {
	t.Helper()
	poller := settingPoller(ctx, wire, family, zones...)
	poller.dhw = nil
	session, _ := startSettingFixture(t, ctx, wire, poller, func(ctx context.Context) {
		for _, zone := range zones {
			// The target read also qualifies the native zone binding.
			poller.readB524ValueLive(ctx, localZones.opcode, localZones.group, zone, zoneTargetTemp)
			poller.readB524ValueLive(ctx, localZones.opcode, localZones.group, zone, zoneHeatingOpMode)
		}
	})
	return session
}

func startDhwTargetSession(t *testing.T, ctx context.Context, wire *zoneWire, family string) (semdriver.Session, *vaillantSemanticPoller) {
	t.Helper()
	poller := settingPoller(ctx, wire, family)
	return startSettingFixture(t, ctx, wire, poller, func(ctx context.Context) {
		poller.readDhwFloat(ctx, dhwTargetTemp)
	})
}

// settingRequest builds a request for the zone's route of operation. A negative
// zone selects the only route, which is the hot-water one.
func settingRequest(t *testing.T, ctx context.Context, session semdriver.Session, id semreg.DefinitionID, zone int, args ...semreg.TypedField) (semdriver.OperationRequest, semdriver.SettingRoute) {
	t.Helper()
	cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	return settingRequestFromCut(t, cut, id, zone, args...)
}

func settingRequestFromCut(t *testing.T, cut semdriver.SemanticCut, id semreg.DefinitionID, zone int, args ...semreg.TypedField) (semdriver.OperationRequest, semdriver.SettingRoute) {
	t.Helper()
	var routes []semdriver.SettingRoute
	for _, route := range cut.SettingRoutes {
		if route.Operation.ID != id {
			continue
		}
		if zone >= 0 && string(route.For.Subject.ID) != zoneResource(t, cut, byte(zone)) {
			continue
		}
		routes = append(routes, route)
	}
	if len(routes) != 1 {
		t.Fatalf("%s routes %+v of %+v", id, routes, cut.SettingRoutes)
	}
	route := routes[0]
	for _, snap := range cut.Snapshots {
		for _, capability := range snap.Capabilities {
			if capability.InstanceID != route.Route.CapabilityInstance {
				continue
			}
			return semdriver.OperationRequest{
				AssetID: snap.AssetID, BindingID: route.Route.BindingID, CapabilityInstanceID: capability.InstanceID,
				Operation: route.Operation, Timeout: 30 * time.Second, ExpectedSemanticRevision: snap.Revisions.Semantic,
				ExpectedCapabilityRevision: snap.Revisions.Capabilities, ExpectedCapabilityInstanceRevision: capability.Revision,
				ExpectedDriverGeneration: route.Route.DriverGeneration, ExpectedSourceEpochID: route.Route.SourceEpochID,
				Preconditions: []operation.Precondition{}, Arguments: args,
			}, route
		}
	}
	t.Fatalf("%s capability was absent", id)
	return semdriver.OperationRequest{}, route
}

// zoneResource finds the resource of a zone through its manual setpoint fact,
// which newSettingBus makes distinct per zone.
func zoneResource(t *testing.T, cut semdriver.SemanticCut, zone byte) string {
	t.Helper()
	want := semreg.Decimal{Coefficient: fmt.Sprint(29315 + 100*(int(zone)-selectedZone)), Exponent10: -2}
	for _, snap := range cut.Snapshots {
		for _, envelope := range snap.Facts {
			if envelope.Key.FactID != "thermal.setpoint.temperature_setpoint" {
				continue
			}
			for _, candidate := range envelope.Candidates {
				if candidate.Value != nil && candidate.Value.Quantity != nil && candidate.Value.Quantity.Number == want {
					return *envelope.Key.Dimensions[0].Value.Text
				}
			}
		}
	}
	t.Fatalf("zone %d has no setpoint fact", zone)
	return ""
}

func symbolField(id, token string) semreg.TypedField {
	return semreg.TypedField{ID: semreg.DefinitionID(id), Value: semreg.Value{Kind: semreg.ValueSymbol,
		Symbol: &semreg.Symbol{Namespace: semreg.DefinitionID(id), Token: token, Known: true}}}
}

func quantityField(id, unit, coefficient string, exponent int32) semreg.TypedField {
	return semreg.TypedField{ID: semreg.DefinitionID(id), Value: semreg.Value{Kind: semreg.ValueQuantity,
		Quantity: &semreg.Quantity{Unit: semreg.DefinitionID(unit), Number: semreg.Decimal{Coefficient: coefficient, Exponent10: exponent}}}}
}

// factText reads the published value of one fact as "token" or "number unit".
func factText(t *testing.T, ctx context.Context, session semdriver.Session, id semreg.DefinitionID) []string {
	t.Helper()
	cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	return capturedFactText(cut, id)
}

func capturedFactText(cut semdriver.SemanticCut, id semreg.DefinitionID) []string {
	var values []string
	for _, snap := range cut.Snapshots {
		for _, envelope := range snap.Facts {
			if envelope.Key.FactID != id {
				continue
			}
			for _, candidate := range envelope.Candidates {
				switch value := candidate.Value; {
				case value == nil:
				case value.Symbol != nil:
					values = append(values, value.Symbol.Token)
				case value.Quantity != nil:
					values = append(values, fmt.Sprintf("%se%d %s", value.Quantity.Number.Coefficient, value.Quantity.Number.Exponent10, value.Quantity.Unit))
				}
			}
		}
	}
	return values
}

func nativeSettingMethod(t *testing.T, ctx context.Context, wire *zoneWire, family, method, args string) {
	t.Helper()
	poller := settingPoller(ctx, wire, family, selectedZone)
	poller.installationCtx, poller.installationSession = ctx, &energyCatalogueSession{}
	poller.readDhwFloat(ctx, dhwTargetTemp)
	for _, register := range []uint16{zoneHeatingOpMode, zoneQuickVetoTemp, zoneQuickVetoDuration} {
		poller.readB524ValueLive(ctx, localZones.opcode, localZones.group, selectedZone, register)
	}
	witness := poller.nativeDeviceWitness(zoneTestTarget)
	writer := boundControllerConfig{poller: poller, target: zoneTestTarget, authority: witness.IdentityAuthority}
	methods := writeMethodRegistry{methods: make(map[semdriver.MemberID]semdriver.NativeMethod)}
	if err := output.DeclareControllerConfigMethods(methods, semdriver.NodeRef{}, "test-scope", writer); err != nil {
		t.Fatal(err)
	}
	call := methods.methods[semdriver.MemberID(method)]
	if call == nil {
		t.Fatalf("native method %s missing", method)
	}
	if result, err := call(ctx, []byte(args)); err != nil || string(result) != `{"success":true}` {
		t.Fatalf("native %s %s: result %q, error %v", method, args, result, err)
	}
}

// nativeWrites returns the write frames the existing method sends for one
// setting of the same synthetic controller.
func nativeWrites(t *testing.T, family, method, args string) [][]byte {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wire := newSettingBus(selectedZone).wire()
	nativeSettingMethod(t, ctx, wire, family, method, args)
	return writeFramesOf(wire.sentFrames())
}

func checkFrames(t *testing.T, got [][]byte, want ...[]byte) {
	t.Helper()
	if !slices.EqualFunc(got, want, bytes.Equal) {
		t.Fatalf("frames %x, want %x", got, want)
	}
}
