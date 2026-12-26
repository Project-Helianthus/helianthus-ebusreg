package owner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/input"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

// Cases of one family that differ only in what the controller does with the
// write share a session. A readback that verifies nothing withdraws the route,
// so such a case is the last of its session.
func TestDhwModeSessionWritesAndConfirms(t *testing.T) {
	type modeCase struct {
		token   string
		code    byte
		effect  string
		outcome operation.Outcome
	}
	for _, family := range []string{"controller-700", "controller-720"} {
		for _, shared := range [][]modeCase{
			// Each successful write leaves the initial mode of the next case.
			{
				{"auto", 1, "matching", operation.OutcomeApplied},
				{"off", 0, "matching", operation.OutcomeApplied},
				{"manual", 2, "unchanged", operation.OutcomeConflict},
				{"manual", 2, "matching", operation.OutcomeApplied},
			},
			{{"manual", 2, "missing", operation.OutcomeIndeterminate}},
			{{"manual", 2, "other register", operation.OutcomeIndeterminate}},
		} {
			wantRead := []byte{0x31, 0x15, 0xb5, 0x24, 6, 2, 0, 1, 0, 3, 0}
			device := &dhwSettingDevice{wantRead: wantRead, value: []byte{(shared[0].code + 1) % 3, 0}}
			wire := device.wire()
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			session, poller := startDhwModeSession(t, ctx, wire, family, nil)
			initialFrames := wire.sentFrames()
			if len(initialFrames) != 1 || !bytes.Equal(initialFrames[0], wantRead) {
				t.Fatalf("frames %x, want initial read %x", initialFrames, wantRead)
			}
			for _, tc := range shared {
				t.Run(family+"/"+tc.token+"/"+tc.effect, func(t *testing.T) {
					wantWrite := []byte{0x31, 0x15, 0xb5, 0x24, 8, 2, 1, 1, 0, 3, 0, tc.code, 0}
					startCode := (tc.code + 1) % 3
					wire.mu.Lock()
					device.wantWrite, device.value, device.effect, device.written = wantWrite, []byte{startCode, 0}, tc.effect, false
					wire.mu.Unlock()
					before := len(wire.sentFrames())
					request := dhwModeRequest(t, ctx, session, tc.token)
					if tc.effect == "matching" && tc.token == "manual" {
						checkDhwModeRefusals(t, ctx, session, request, wire)
					}
					result, err := session.ScopedOperations().Invoke(ctx, request)
					frames := wire.sentFrames()[before:]
					if err != nil || result.KernelOutcome != tc.outcome || result.Delivery != operation.DeliverySent {
						t.Fatalf("mode result %+v, error %v, frames %x", result, err, frames)
					}
					if len(frames) != 2 || !bytes.Equal(frames[0], wantWrite) || !bytes.Equal(frames[1], wantRead) {
						t.Fatalf("frames %x, want one write %x and same-register read", frames, wantWrite)
					}
					if tc.effect == "matching" {
						checkDhwModeNativeMethod(t, family, tc.token, []byte{startCode, 0}, append(slices.Clone(initialFrames), frames...))
					}
					if tc.effect == "matching" && tc.token == "manual" {
						updated := dhwModeRequest(t, ctx, session, "manual")
						if updated.CapabilityInstanceID != request.CapabilityInstanceID || updated.ExpectedSemanticRevision == request.ExpectedSemanticRevision {
							t.Fatalf("readback changed route or failed to advance revision: before %+v, after %+v", request, updated)
						}
					}
				})
			}
			if len(shared) > 1 {
				t.Run(family+"/replacement serial", func(t *testing.T) {
					request := dhwModeRequest(t, ctx, session, "manual")
					poller.reg.Register(registry.DeviceInfo{Address: 0x15, Manufacturer: "Vaillant", DeviceID: family, SerialNumber: "synthetic-replacement"})
					before := len(wire.sentFrames())
					refused, err := session.ScopedOperations().Invoke(ctx, request)
					if err != nil || refused.KernelOutcome != operation.OutcomeFailedNoContact || len(wire.sentFrames()) != before {
						t.Fatalf("replacement serial dispatch %+v, error %v", refused, err)
					}
				})
			}
		}
	}
}

func TestDhwModeSessionRenewsExpiredWriteWitness(t *testing.T) {
	read := []byte{0x31, 0x15, 0xb5, 0x24, 6, 2, 0, 1, 0, 3, 0}
	write := []byte{0x31, 0x15, 0xb5, 0x24, 8, 2, 1, 1, 0, 3, 0, 2, 0}
	for _, clearBit := range []bool{false, true} {
		t.Run(fmt.Sprintf("attribute-bit-clear=%t", clearBit), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			wire := dhwSettingWire(write, read, []byte{0, 0}, "matching")
			if clearBit {
				respond := wire.respond
				reads := 0
				wire.respond = func(frame []byte) []byte {
					reply := respond(frame)
					if bytes.Equal(frame, read) {
						reads++
						if reads > 1 {
							reply[0] = 0
						}
					}
					return reply
				}
			}
			var clock writeWitnessClock
			session, poller := startDhwModeSession(t, ctx, wire, "controller-700", clock.Now)
			request := dhwModeRequest(t, ctx, session, "manual")
			clock.observeExpiredWitness(poller, 0x15, dhwModeSelector, []byte{2, 1, 3, 0, 0, 0})
			before := len(wire.sentFrames())
			result, err := session.ScopedOperations().Invoke(ctx, request)
			wantOutcome, wantDelivery := operation.OutcomeApplied, operation.DeliverySent
			wantFrames := [][]byte{read, write, read}
			if err != nil || result.KernelOutcome != wantOutcome || result.Delivery != wantDelivery {
				t.Fatalf("mode result %+v, error %v, want %s and %s", result, err, wantOutcome, wantDelivery)
			}
			if got := wire.sentFrames()[before:]; !slices.EqualFunc(got, wantFrames, bytes.Equal) {
				t.Fatalf("mode frames %x, want %x", got, wantFrames)
			}
		})
	}
}

func checkDhwModeNativeMethod(t *testing.T, family, token string, initial []byte, sessionFrames [][]byte) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wire := dhwSettingWire(sessionFrames[1], sessionFrames[2], initial, "matching")
	poller := dhwSettingPoller(ctx, wire, family)
	poller.installationCtx, poller.installationSession = ctx, &energyCatalogueSession{}
	poller.readDhwUint16(ctx, dhwOperationMode)
	witness := poller.nativeDeviceWitness(0x15)
	writer := boundControllerConfig{poller: poller, target: 0x15, authority: witness.IdentityAuthority}
	methods := writeMethodRegistry{methods: make(map[semdriver.MemberID]semdriver.NativeMethod)}
	if err := output.DeclareControllerConfigMethods(methods, semdriver.NodeRef{}, "test-scope", writer); err != nil {
		t.Fatal(err)
	}
	method := methods.methods["thermal.operation.set_dhw_mode"]
	if method == nil {
		t.Fatal("DHW mode method missing")
	}
	before := len(wire.sentFrames())
	if _, err := method(ctx, []byte(`{"value":"eco"}`)); err == nil || len(wire.sentFrames()) != before {
		t.Fatalf("unsupported native mode returned error %v and sent frames %x", err, wire.sentFrames()[before:])
	}
	result, err := method(ctx, []byte(fmt.Sprintf(`{"value":%q}`, token)))
	if err != nil || string(result) != `{"success":true}` {
		t.Fatalf("native mode %q: result %q, error %v", token, result, err)
	}
	if frames := wire.sentFrames(); !slices.EqualFunc(frames, sessionFrames, bytes.Equal) {
		t.Fatalf("native frames %x differ from Session frames %x", frames, sessionFrames)
	}
}

func checkDhwModeRefusals(t *testing.T, ctx context.Context, session semdriver.Session, request semdriver.OperationRequest, wire *zoneWire) {
	t.Helper()
	staleGeneration, staleEpoch, otherBinding := request, request, request
	staleGeneration.ExpectedDriverGeneration = "999"
	staleEpoch.ExpectedSourceEpochID = "epoch.other"
	otherBinding.BindingID = "binding.other"
	for _, denied := range []semdriver.OperationRequest{staleGeneration, staleEpoch, otherBinding, dhwModeRequest(t, ctx, session, "eco")} {
		before := len(wire.sentFrames())
		refused, err := session.ScopedOperations().Invoke(ctx, denied)
		if refused.KernelOutcome == operation.OutcomeApplied || refused.Delivery == operation.DeliverySent || len(wire.sentFrames()) != before {
			t.Fatalf("unadmitted mode dispatch %+v, error %v", refused, err)
		}
	}
}

func startDhwModeSession(t *testing.T, ctx context.Context, wire *zoneWire, family string, now func() time.Time) (semdriver.Session, *vaillantSemanticPoller) {
	t.Helper()
	poller := dhwSettingPoller(ctx, wire, family)
	poller.nowFn = now
	poller.thermalGraph = &diagnosticThermalPublisher{t: t, base: &heat.Publisher{}}
	factory := &zoneTestFactory{poller: poller, started: make(chan semdriver.Session, 1), acquire: func(ctx context.Context) {
		poller.readDhwUint16(ctx, dhwOperationMode)
	}}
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
		t.Fatalf("DHW acquisition did not publish: %+v, frames %x", status, wire.sentFrames())
		return nil, nil
	}
}

func dhwModeRequest(t *testing.T, ctx context.Context, session semdriver.Session, token string) semdriver.OperationRequest {
	t.Helper()
	cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{})
	if err != nil || len(cut.SettingRoutes) != 1 {
		t.Fatalf("DHW setting routes %+v, error %v", cut.SettingRoutes, err)
	}
	route := cut.SettingRoutes[0]
	if route.Operation.ID != "thermal.operation.set_dhw_mode" || route.Limits != nil {
		t.Fatalf("DHW mode has wrong route %+v", route)
	}
	for _, snap := range cut.Snapshots {
		for _, capability := range snap.Capabilities {
			if capability.InstanceID != route.Route.CapabilityInstance {
				continue
			}
			return semdriver.OperationRequest{
				AssetID: snap.AssetID, BindingID: route.Route.BindingID, CapabilityInstanceID: capability.InstanceID,
				Operation: route.Operation, Timeout: 5 * time.Second, ExpectedSemanticRevision: snap.Revisions.Semantic,
				ExpectedCapabilityRevision: snap.Revisions.Capabilities, ExpectedCapabilityInstanceRevision: capability.Revision,
				ExpectedDriverGeneration: route.Route.DriverGeneration, ExpectedSourceEpochID: route.Route.SourceEpochID,
				Preconditions: []operation.Precondition{},
				Arguments: []semreg.TypedField{{ID: "thermal.mode.dhw", Value: semreg.Value{Kind: semreg.ValueSymbol,
					Symbol: &semreg.Symbol{Namespace: "thermal.mode.dhw", Token: token, Known: true}}}},
			}
		}
	}
	t.Fatal("DHW mode capability was absent")
	return semdriver.OperationRequest{}
}

func TestDhwTargetNativeMethodRequiresExactReadback(t *testing.T) {
	for _, tc := range []struct {
		name, kelvin, effect, wantError string
		payload                         []byte
		sends                           int
	}{
		{"50 degrees", "323.15", "matching", "", []byte{0, 0, 0x48, 0x42}, 2},
		{"80 degrees outside candidate range", "353.15", "matching", "", []byte{0, 0, 0xa0, 0x42}, 2},
		{"conflict", "323.15", "unchanged", "B524 configuration readback mismatch", []byte{0, 0, 0x48, 0x42}, 2},
		{"missing", "323.15", "missing", "B524 configuration write sent, readback unverified", []byte{0, 0, 0x48, 0x42}, 2},
		{"neighbour", "323.15", "other register", "B524 configuration write sent, readback unverified", []byte{0, 0, 0x48, 0x42}, 2},
		{"other register high byte", "323.15", "other register high", "B524 configuration write sent, readback unverified", []byte{0, 0, 0x48, 0x42}, 2},
		{"other group", "323.15", "other group", "B524 configuration write sent, readback unverified", []byte{0, 0, 0x48, 0x42}, 2},
		{"one-based instance alias", "323.15", "other instance", "B524 configuration write sent, readback unverified", []byte{0, 0, 0x48, 0x42}, 2},
		{"NACK", "323.15", "NACK", "", []byte{0, 0, 0x48, 0x42}, 1},
		{"NaN", "NaN", "", "invalid DHW target temperature in kelvin", nil, 0},
		{"positive infinity", "+Inf", "", "invalid DHW target temperature in kelvin", nil, 0},
		{"negative infinity", "-Inf", "", "invalid DHW target temperature in kelvin", nil, 0},
		{"overflow", "1e39", "", "invalid DHW target temperature in kelvin", nil, 0},
		{"negative overflow", "-1e39", "", "invalid DHW target temperature in kelvin", nil, 0},
		{"replacement serial", "323.15", "replacement", "controller configuration route is no longer admitted", nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			wantWrite := append([]byte{0x31, 0x15, 0xb5, 0x24, 10, 2, 1, 1, 0, 4, 0}, tc.payload...)
			wantRead := []byte{0x31, 0x15, 0xb5, 0x24, 6, 2, 0, 1, 0, 4, 0}
			initial := []byte{0, 0, 0x34, 0x42}
			wire := dhwSettingWire(wantWrite, wantRead, initial, tc.effect)
			poller := dhwSettingPoller(ctx, wire, "controller-700")
			poller.installationCtx, poller.installationSession = ctx, &energyCatalogueSession{}
			witness := poller.nativeDeviceWitness(0x15)
			writer := boundControllerConfig{poller: poller, target: 0x15, authority: witness.IdentityAuthority}
			selector := input.B524Selector{Opcode: 2, Group: 1, Instance: 0, Register: 4, Operation: input.OperationRead}
			if !controllerWriteAccessRead(selector) {
				t.Fatal("normal DHW reads do not track the target write witness")
			}
			frame := protocol.Frame{Source: 0x31, Target: 0x15}
			reply := append([]byte{2, 1, 4, 0}, initial...)
			poller.observeControllerWriteAccess(frame, selector, witness, reply)
			if tc.effect == "replacement" {
				poller.reg.Register(registry.DeviceInfo{Address: 0x15, Manufacturer: "Vaillant", DeviceID: "controller-700", SerialNumber: "synthetic-replacement"})
				poller.observeControllerWriteAccess(frame, selector, poller.nativeDeviceWitness(0x15), reply)
			}
			methods := writeMethodRegistry{methods: make(map[semdriver.MemberID]semdriver.NativeMethod)}
			if err := output.DeclareControllerConfigMethods(methods, semdriver.NodeRef{}, "test-scope", writer); err != nil {
				t.Fatal(err)
			}
			method := methods.methods["ebusreg.operation.dhw_temperature_setpoint"]
			if method == nil {
				t.Fatal("DHW target method missing")
			}
			result, err := method(ctx, []byte(fmt.Sprintf(`{"value":%q}`, tc.kelvin)))
			frames := wire.sentFrames()
			switch {
			case tc.effect == "NACK":
				if !errors.Is(err, ebuserrors.ErrNACK) {
					t.Fatalf("target NACK returned %v", err)
				}
			case tc.wantError != "":
				if err == nil || err.Error() != tc.wantError {
					t.Fatalf("target result %q, error %v, want %q", result, err, tc.wantError)
				}
			case err != nil || string(result) != `{"success":true}`:
				t.Fatalf("target result %q, error %v", result, err)
			}
			if len(frames) != tc.sends || tc.sends > 0 && !bytes.Equal(frames[0], wantWrite) ||
				tc.sends > 1 && !bytes.Equal(frames[1], wantRead) {
				t.Fatalf("frames %x, want %d from write %x and read %x", frames, tc.sends, wantWrite, wantRead)
			}
		})
	}
}

func dhwSettingPoller(ctx context.Context, wire *zoneWire, family string) *vaillantSemanticPoller {
	bus := protocol.NewBus(wire, protocol.BusConfig{}, 8)
	bus.Run(ctx)
	return &vaillantSemanticPoller{
		reg:    newTestRegistry(registry.DeviceInfo{Address: 0x15, Manufacturer: "Vaillant", DeviceID: family, SerialNumber: "synthetic-controller"}),
		source: 0x31, controller: 0x15, bus: bus, scheduler: engine.NewSemanticReadScheduler(),
		dhw: &vaillantDhwSnapshot{}, dhwStaleTTL: 15 * time.Minute, requestTimeout: time.Second,
	}
}

// dhwSettingDevice is a controller with one hot-water register. A caller
// changes its fields under the lock of the wire.
type dhwSettingDevice struct {
	wantWrite, wantRead, value []byte
	effect                     string
	written                    bool
}

func dhwSettingWire(wantWrite, wantRead, initial []byte, effect string) *zoneWire {
	return (&dhwSettingDevice{wantWrite: wantWrite, wantRead: wantRead, value: initial, effect: effect}).wire()
}

func (d *dhwSettingDevice) wire() *zoneWire {
	return &zoneWire{respond: d.reply}
}

func (d *dhwSettingDevice) reply(frame []byte) []byte {
	switch {
	case bytes.Equal(frame, d.wantWrite):
		d.written = true
		if d.effect == "NACK" {
			return nil
		}
		if d.effect == "matching" {
			d.value = frame[11:]
		}
		return []byte{0}
	case bytes.Equal(frame, d.wantRead):
		register := d.wantRead[9]
		header := []byte{2, 1, register, 0}
		if d.written {
			switch d.effect {
			case "missing":
				return header
			case "other register":
				header[2]++
			case "other register high":
				header[3]++
			case "other group":
				header[1]++
			case "other instance":
				header = []byte{2, 1, 1, register, 0}
			}
		}
		return append(header, d.value...)
	default:
		return nil
	}
}
