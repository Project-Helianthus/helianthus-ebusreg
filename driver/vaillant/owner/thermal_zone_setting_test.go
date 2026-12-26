package owner

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/input"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

const zoneTestSource, zoneTestTarget, selectedZone = 0x31, 0x15, 2

// The cases of one session differ only in what the controller does and in what
// happens to the write witness and the setup context. The neighbour reply
// verifies nothing and withdraws the route, so it is the last case of its
// session.
func TestThermalZoneSettingSessionConfirmsSelectedReadback(t *testing.T) {
	type zoneCase struct {
		name        string
		wrongZone   bool
		unchanged   bool
		expireSetup bool
		expired     bool
		clearBit    bool
		want        operation.Outcome
	}
	for _, shared := range [][]zoneCase{
		{
			{name: "unchanged same-zone readback", unchanged: true, want: operation.OutcomeConflict},
			{name: "expired witness renewed", expired: true, want: operation.OutcomeApplied},
			{name: "same zone", want: operation.OutcomeApplied},
			{name: "setup expires after readback commit", expireSetup: true, want: operation.OutcomeApplied},
			{name: "neighbour reply", wrongZone: true, want: operation.OutcomeIndeterminate},
		},
		{
			{name: "expired witness, attribute bit clear", expired: true, clearBit: true, want: operation.OutcomeApplied},
		},
	} {
		fixtureCtx, cancelFixture := context.WithCancel(context.Background())
		t.Cleanup(cancelFixture)
		wire := &zoneWire{value: math.Float32bits(20)}
		bus := protocol.NewBus(wire, protocol.BusConfig{}, 8)
		bus.Run(fixtureCtx)
		identity := registry.DeviceInfo{Address: zoneTestTarget, Manufacturer: "Vaillant", DeviceID: "controller-700", SerialNumber: "synthetic-controller"}
		publisher := &diagnosticThermalPublisher{t: t, base: &heat.Publisher{}}
		var clock writeWitnessClock
		poller := &vaillantSemanticPoller{
			reg: newTestRegistry(identity), controller: zoneTestTarget, source: zoneTestSource,
			nowFn: clock.Now,
			bus:   bus, scheduler: engine.NewSemanticReadScheduler(), requestTimeout: time.Second, dhwStaleTTL: 15 * time.Minute,
			thermalGraph: publisher, zones: map[byte]*vaillantZoneSnapshot{
				selectedZone: {Instance: selectedZone, Present: true}, selectedZone + 1: {Instance: selectedZone + 1, Present: true},
			},
		}
		factory := &zoneTestFactory{poller: poller, started: make(chan semdriver.Session, 1)}
		host, err := runtime.OpenHost(fixtureCtx, life.Installation{
			Key: "thermal.synthetic", Bridge: "thermal.bridge", StateDir: t.TempDir(),
			Instances: []life.InstanceConfig{{Driver: "ebusreg", Instance: "synthetic", Enabled: true}},
		}, runtime.HostOptions{}, factory)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { releaseTestHost(host) })
		if err := host.Start(fixtureCtx); err != nil {
			t.Fatal(err)
		}
		if err := host.WaitInitial(fixtureCtx); err != nil {
			t.Fatal(err)
		}
		var session semdriver.Session
		select {
		case session = <-factory.started:
		default:
			status, _ := host.Snapshot(life.Ref{Driver: "ebusreg", Instance: "synthetic"})
			t.Fatalf("thermal acquisition did not publish through the session: %+v, frames %x", status, wire.sentFrames())
		}
		resetPublishedValue := false
		for _, tc := range shared {
			t.Run(tc.name, func(t *testing.T) {
				wire.mu.Lock()
				wire.value, wire.writes = math.Float32bits(20), nil
				wire.wrongZone, wire.unchanged, wire.clearBit = tc.wrongZone, tc.unchanged, tc.clearBit
				wire.mu.Unlock()
				publisher.afterCommit = nil
				if resetPublishedValue {
					// Restore the initial reading in the host as well as on the wire.
					if _, ok := poller.readB524ValueLive(fixtureCtx, localZones.opcode, localZones.group, selectedZone, zoneTargetTemp); !ok {
						t.Fatal("could not restore the initial zone temperature")
					}
					if published, err := poller.publishThermalGraph(); err != nil || !published {
						t.Fatalf("restore initial zone temperature: published=%t error=%v", published, err)
					}
				}
				setupCtx, cancelSetup := context.WithCancel(fixtureCtx)
				defer cancelSetup()
				cut, err := session.SemanticInput().Capture(setupCtx, semdriver.Filter{})
				if err != nil || len(cut.SettingRoutes) != 1 || len(cut.Snapshots) == 0 {
					t.Fatalf("capture routes=%+v snapshots=%d error=%v", cut.SettingRoutes, len(cut.Snapshots), err)
				}
				route := cut.SettingRoutes[0]
				var snap semreg.Snapshot
				for _, candidate := range cut.Snapshots {
					if len(candidate.Capabilities) != 0 {
						snap = candidate
					}
				}
				if len(snap.Capabilities) != 1 || snap.Capabilities[0].InstanceID != route.Route.CapabilityInstance ||
					route.Limits == nil || route.Limits.Step == nil || route.Route.BindingID == "" {
					t.Fatalf("zone route and capability do not match: %+v %+v", route, snap.Capabilities)
				}
				quantity := semreg.Quantity{Unit: "unit.kelvin", Number: semreg.Decimal{Coefficient: "29465", Exponent10: -2}}
				request := semdriver.OperationRequest{
					AssetID: snap.AssetID, BindingID: route.Route.BindingID, CapabilityInstanceID: route.Route.CapabilityInstance,
					Operation: route.Operation, Timeout: 5 * time.Second,
					ExpectedSemanticRevision: snap.Revisions.Semantic, ExpectedCapabilityRevision: snap.Revisions.Capabilities,
					ExpectedCapabilityInstanceRevision: snap.Capabilities[0].Revision, ExpectedDriverGeneration: route.Route.DriverGeneration,
					ExpectedSourceEpochID: route.Route.SourceEpochID, Preconditions: []operation.Precondition{},
					Arguments: []semreg.TypedField{{ID: route.For.Key.FactID, Value: semreg.Value{Kind: semreg.ValueQuantity, Quantity: &quantity}}},
				}
				stale := request
				stale.ExpectedDriverGeneration = "999"
				refused, err := session.ScopedOperations().Invoke(setupCtx, stale)
				if err != nil || refused.Delivery != operation.DeliveryNotSent || len(wire.sentWrites()) != 0 {
					t.Fatalf("stale dispatch = %+v, %v, writes %x", refused, err, wire.sentWrites())
				}
				nativeOnly := request
				nativeOnly.Operation.ID = "ebusreg.operation.zone_holiday_setpoint"
				refused, err = session.ScopedOperations().Invoke(setupCtx, nativeOnly)
				if err != nil || refused.Delivery != operation.DeliveryNotSent || len(wire.sentWrites()) != 0 {
					t.Fatalf("native-only operation dispatch = %+v, %v, writes %x", refused, err, wire.sentWrites())
				}
				if tc.expireSetup {
					// Schedule setup expiry after the real commit, before receipt capture.
					publisher.afterCommit = cancelSetup
				}
				if tc.expired {
					clock.observeExpiredWitness(poller, zoneTestTarget,
						input.B524Selector{Opcode: 2, Group: 3, Instance: selectedZone, Register: 0x22, Operation: input.OperationRead},
						binary.LittleEndian.AppendUint32([]byte{2, 3, 0x22, 0}, math.Float32bits(20)))
				}
				before := len(wire.sentFrames())
				// The request supplies its own timeout. Setup can be canceled during the
				// committed readback while the operation continues on the fixture context.
				result, err := session.ScopedOperations().Invoke(fixtureCtx, request)
				if tc.expireSetup && setupCtx.Err() != context.Canceled {
					t.Fatal("readback did not reach the committed publication")
				}
				if err != nil || result.KernelOutcome != tc.want {
					t.Fatalf("zone dispatch = %+v, %v. exchanges %x", result, err, wire.sentFrames())
				}
				if tc.want == operation.OutcomeApplied {
					if result.ReadbackRelation != operation.ReadbackConfirms {
						t.Fatalf("applied zone did not confirm its committed effect: %+v", result)
					}
					after, err := session.SemanticInput().Capture(fixtureCtx, semdriver.Filter{Assets: []semreg.AssetID{request.AssetID}})
					if err != nil || len(after.SettingRoutes) != 1 || after.SettingRoutes[0].Route != route.Route {
						t.Fatalf("readback changed or duplicated the live setting route: %+v, %v", after.SettingRoutes, err)
					}
				}
				checkZoneSettingFrames(t, wire.sentFrames()[before:], tc.expired)
				resetPublishedValue = tc.want == operation.OutcomeApplied
			})
		}
	}
}

func checkZoneSettingFrames(t *testing.T, got [][]byte, expired bool) {
	t.Helper()
	read := []byte{zoneTestSource, zoneTestTarget, 0xb5, 0x24, 6, 2, 0, 3, selectedZone, 0x22, 0}
	write := []byte{zoneTestSource, zoneTestTarget, 0xb5, 0x24, 10, 2, 1, 3, selectedZone, 0x22, 0, 0, 0, 0xac, 0x41}
	want := [][]byte{write, read}
	if expired {
		want = [][]byte{read, write, read}
	}
	if !slices.EqualFunc(got, want, bytes.Equal) {
		t.Fatalf("setting frames = %x, want %x", got, want)
	}
}

type writeWitnessClock struct {
	offset atomic.Int64
}

func (c *writeWitnessClock) Now() time.Time {
	return time.Now().Add(time.Duration(c.offset.Load()))
}

func (c *writeWitnessClock) observeExpiredWitness(p *vaillantSemanticPoller, target byte, selector input.B524Selector, reply []byte) {
	c.offset.Store(int64(-5 * time.Minute))
	defer c.offset.Store(0)
	p.observeControllerWriteAccess(protocol.Frame{Source: p.source, Target: target}, selector, p.nativeDeviceWitness(target), reply)
}

type zoneTestFactory struct {
	poller      *vaillantSemanticPoller
	started     chan semdriver.Session
	acquire     func(context.Context)
	wrapSession func(semdriver.Session) semdriver.Session
}

func (f *zoneTestFactory) Descriptor() semdriver.Descriptor {
	return semdriver.Descriptor{Kinds: []semdriver.DriverKind{"ebusreg"}}
}

func (f *zoneTestFactory) Plan(config semdriver.Config) ([]semdriver.InstancePlan, error) {
	return []semdriver.InstancePlan{{Driver: "ebusreg", Instance: semdriver.InstanceKey(config.Instance)}}, nil
}

func (f *zoneTestFactory) Construct(context.Context, semdriver.InstancePlan) (semdriver.Instance, error) {
	return f, nil
}

func (f *zoneTestFactory) Start(ctx context.Context, session semdriver.Session) error {
	if f.wrapSession != nil {
		session = f.wrapSession(session)
	}
	f.poller.installationCtx, f.poller.installationSession = context.WithoutCancel(ctx), session
	if f.acquire != nil {
		f.acquire(ctx)
	} else {
		f.poller.readB524ValueLive(ctx, localZones.opcode, localZones.group, selectedZone, zoneTargetTemp)
	}
	published, err := f.poller.publishThermalGraph()
	if err != nil {
		return err
	}
	if !published {
		return errors.New("publish thermal acquisition")
	}
	f.started <- session
	return nil
}

func (f *zoneTestFactory) FenceWithdrawal() {}

func (f *zoneTestFactory) Stop(context.Context) semdriver.CloseReport {
	return semdriver.CloseReport{Confirmed: true}
}

// zoneWire replays byte-level target responses to one B524 selector.
type zoneWire struct {
	mu        sync.Mutex
	received  []byte
	request   []byte
	frames    [][]byte
	writes    [][]byte
	value     uint32
	wrongZone bool
	unchanged bool
	clearBit  bool
	respond   func([]byte) []byte
}

func (w *zoneWire) BytesAreUnescaped() bool      { return true }
func (w *zoneWire) ArbitrationSendsSource() bool { return true }
func (w *zoneWire) Close() error                 { return nil }

func (w *zoneWire) StartArbitration(source byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.request = []byte{source}
	return nil
}

func (w *zoneWire) ReadByte() (byte, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.received) == 0 {
		return 0, io.EOF
	}
	b := w.received[0]
	w.received = w.received[1:]
	return b, nil
}

func (w *zoneWire) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, b := range data {
		w.received = append(w.received, b)
		if len(w.request) == 0 {
			continue
		}
		w.request = append(w.request, b)
		if len(w.request) < 5 || len(w.request) != 6+int(w.request[4]) {
			continue
		}
		frame := w.request[:len(w.request)-1]
		w.frames = append(w.frames, frame)
		w.request = nil
		if reply := w.reply(frame); reply != nil {
			wire := append([]byte{byte(len(reply))}, reply...)
			w.received = append(w.received, protocol.SymbolAck)
			w.received = append(w.received, wire...)
			w.received = append(w.received, protocol.CRC(wire))
		} else {
			w.received = append(w.received, protocol.SymbolNack)
		}
	}
	return len(data), nil
}

func (w *zoneWire) reply(frame []byte) []byte {
	if w.respond != nil {
		return w.respond(frame)
	}
	const group, register = 3, 0x22
	if !bytes.HasPrefix(frame, []byte{zoneTestSource, zoneTestTarget, 0xb5, 0x24}) {
		return nil
	}
	switch body := frame[5:]; {
	case bytes.Equal(body, []byte{0x01, group, selectedZone, register, 0}):
		reply := []byte{group, register, 0}
		for _, span := range []float32{15, 25, 0.5} {
			reply = binary.LittleEndian.AppendUint32(reply, math.Float32bits(span))
		}
		return reply
	case bytes.Equal(body, []byte{0x02, 0x00, group, selectedZone, register, 0}):
		reply := []byte{2, group, register, 0}
		if w.clearBit {
			reply[0] = 0
		}
		if w.wrongZone && len(w.writes) > 0 {
			reply = []byte{0, selectedZone + 1, group, register, 0}
		}
		return binary.LittleEndian.AppendUint32(reply, w.value)
	case len(body) == 10 && bytes.Equal(body[:6], []byte{0x02, 0x01, group, selectedZone, register, 0}):
		w.writes = append(w.writes, frame)
		if !w.unchanged {
			w.value = binary.LittleEndian.Uint32(body[6:])
		}
		return []byte{0}
	default:
		return nil
	}
}

func (w *zoneWire) sentWrites() [][]byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.writes)
}

func (w *zoneWire) sentFrames() [][]byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.frames)
}

type diagnosticThermalPublisher struct {
	t           *testing.T
	base        *heat.Publisher
	afterCommit func()
}

func (p *diagnosticThermalPublisher) Publish(ctx context.Context, session semdriver.Session, statement heat.Statement) error {
	err := p.base.Publish(ctx, session, statement)
	if err != nil {
		p.t.Logf("thermal publish: %v", err)
	} else if p.afterCommit != nil {
		p.afterCommit()
	}
	return err
}
