package driver

import (
	"bytes"
	"context"
	"errors"
	"expvar"
	"fmt"
	"net"
	"runtime/pprof"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/router"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/system"
)

type broadcastEnergySink struct {
	steppedHostSink
	broadcasts chan router.BroadcastEvent
	energy     chan *output.EnergyTotals
}

func (sink *broadcastEnergySink) ApplyBroadcast(event router.BroadcastEvent) {
	sink.broadcasts <- event
}

func (sink *broadcastEnergySink) PublishEnergyUpdate(totals *output.EnergyTotals) {
	sink.energy <- totals
}

func TestOwnedPassiveBroadcastReachesEnergyStoreAndSink(t *testing.T) {
	for _, tc := range []struct{ name, options string }{
		{"standalone broadcast", `{"broadcast_listen":true}`},
		{"shared observe-first lane", passiveStateOptions},
	} {
		t.Run(tc.name, func(t *testing.T) { testOwnedPassiveBroadcast(t, tc.options) })
	}
}

func testOwnedPassiveBroadcast(t *testing.T, options string) {
	t.Helper()
	built, session := constructSubstrateFixture(t, NewFactory(), "broadcast", passiveFixtureTransport, options)
	active, activePeer := net.Pipe()
	passive, passivePeer := net.Pipe()
	for _, conn := range []net.Conn{active, activePeer, passive, passivePeer} {
		t.Cleanup(func() { _ = conn.Close() })
	}
	var dials atomic.Int32
	built.cfg.TransportConfig.Dial = func(context.Context, string, string, time.Duration) (net.Conn, error) {
		switch dials.Add(1) {
		case 1:
			return active, nil
		case 2:
			return passive, nil
		default:
			return nil, errors.New("unexpected extra passive connection")
		}
	}
	sink := &broadcastEnergySink{broadcasts: make(chan router.BroadcastEvent, 4), energy: make(chan *output.EnergyTotals, 4)}
	if err := built.factory.AttachHostSink(built.key, sink); err != nil {
		t.Fatal(err)
	}
	startSteppedPassFixture(t, built, session)
	if built.passive == nil || dials.Load() != 2 || (built.passive.deduplicator != nil) != built.cfg.ObserveFirstEnabled {
		t.Fatalf("passive lane = %v, dials = %d, want one active and one passive connection", built.passive, dials.Load())
	}
	waitSubstrate(t, "passive stream ready", func() bool { return built.substrate.PassiveState() == "warming_up" })
	built.substrate.Router.SetPlanes([]router.Plane{broadcastTestPlane()})
	view := built.acquired.RetainedView()
	view.(interface{ SetEnergyClock(func() time.Time) }).SetEnergyClock(func() time.Time {
		return time.Date(2026, 2, 26, 12, 0, 0, 0, time.UTC)
	})
	broadcast := substrateEnergyBroadcast()
	unicast := broadcast
	unicast.Target = 0x08
	if err := passivePeer.SetWriteDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := passivePeer.Write(append(broadcastTestWire(unicast, []byte{1, 2}), broadcastTestWire(broadcast, nil)...)); err != nil {
		t.Fatalf("write passive frames: %v", err)
	}
	select {
	case energy := <-sink.energy:
		assertBroadcastEnergy(t, energy)
	case <-time.After(2 * time.Second):
		t.Fatalf("sink did not receive the energy update: broadcasts=%d queued=%d", len(sink.broadcasts), len(built.substrate.Router.Events()))
	}
	assertBroadcastEnergy(t, view.EnergyTotals())
	select {
	case event := <-sink.broadcasts:
		if event.Frame.Target != protocol.AddressBroadcast || !bytes.Equal(event.Frame.Data, broadcast.Data) {
			t.Fatalf("unexpected routed frame: %+v", event.Frame)
		}
	default:
		t.Fatal("sink did not receive the decoded broadcast")
	}
	assertSubstrateStop(t, built)
	if len(sink.broadcasts) != 0 || len(sink.energy) != 0 || dials.Load() != 2 {
		t.Fatal("the instance routed extra frames or opened another passive connection")
	}
	assertPassiveWorkersStopped(t)
	assertBroadcastWorkerStopped(t)
}

func broadcastTestPlane() router.Plane {
	device := registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant"}
	plane := system.NewProvider().CreatePlanes(device)[0].(router.Plane)
	return singleBroadcastSubscription{Plane: plane, BroadcastDecoder: plane.(router.BroadcastDecoder)}
}

type singleBroadcastSubscription struct {
	router.Plane
	router.BroadcastDecoder
}

func (plane singleBroadcastSubscription) Subscriptions() []router.Subscription {
	return plane.Plane.Subscriptions()[:1]
}

func broadcastTestWire(frame protocol.Frame, response []byte) []byte {
	body := append([]byte{frame.Source, frame.Target, frame.Primary, frame.Secondary, byte(len(frame.Data))}, frame.Data...)
	wire := append([]byte{protocol.SymbolSyn}, protocol.EscapeBytes(append(body, protocol.CRC(body)))...)
	if response != nil {
		segment := append([]byte{byte(len(response))}, response...)
		wire = append(wire, protocol.SymbolAck)
		wire = append(wire, protocol.EscapeBytes(append(segment, protocol.CRC(segment)))...)
		wire = append(wire, protocol.SymbolAck)
	}
	return append(wire, protocol.SymbolSyn)
}

func assertBroadcastEnergy(t *testing.T, energy *output.EnergyTotals) {
	t.Helper()
	if energy == nil || energy.Gas.Climate.Today != 12.5 || energy.Gas.Climate.TodayMeta.Provenance != output.EnergyProvenanceBroadcast {
		t.Fatalf("energy totals = %+v, want 12.5 kWh of broadcast heating energy", energy)
	}
}

func TestOwnedPassiveBroadcastSkipsDisabledUnsupportedAndLent(t *testing.T) {
	for _, tc := range []struct {
		name, endpoint, options string
		lent                    bool
	}{
		{"disabled", passiveFixtureTransport, `{"broadcast_listen":false}`, false},
		{"unsupported", ownedSubstrateDocument, `{"broadcast_listen":true}`, false},
		{"lent", passiveFixtureTransport, `{"broadcast_listen":true}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			built, session := constructSubstrateFixture(t, NewFactory(), "broadcast", tc.endpoint, tc.options)
			var dials atomic.Int32
			built.cfg.TransportConfig.Dial = func(context.Context, string, string, time.Duration) (net.Conn, error) {
				dials.Add(1)
				return nil, errors.New("unexpected passive dial")
			}
			eventRouter := router.NewBusEventRouter(nil)
			built.open = func(context.Context, owner.Config) (owner.Substrate, error) {
				return owner.Substrate{Lent: tc.lent, Router: eventRouter}, nil
			}
			startSteppedPassFixture(t, built, session)
			if built.passive != nil || dials.Load() != 0 {
				t.Fatalf("ineligible broadcast path started: lane=%v dials=%d", built.passive != nil, dials.Load())
			}
			assertSubstrateStop(t, built)
			assertBroadcastWorkerStopped(t)
		})
	}
}

func TestOwnedPassiveBroadcastOverflowResubscribesAndRecoversOnEvent(t *testing.T) {
	stream := newPassiveFixtureStream()
	eventRouter := fullBroadcastRouter(t)
	metrics := ownedBroadcastMetrics()
	faultsBefore := broadcastMetricCount(metrics.faults, "router_overflow")
	resubscribesBefore := metrics.resubscribes.Value()
	startOwnedBroadcastFixture(t, stream, eventRouter)
	frame := substrateEnergyBroadcast()
	stream.exchange(t, frame, nil)
	waitSubstrate(t, "router overflow and resubscription", func() bool {
		return metrics.state.Value() == "degraded" && metrics.resubscribes.Value() == resubscribesBefore+1 &&
			broadcastMetricCount(metrics.faults, "router_overflow") == faultsBefore+1
	})
	for len(eventRouter.Events()) > 0 {
		<-eventRouter.Events()
	}
	stream.exchange(t, frame, nil)
	waitSubstrate(t, "post-resubscription recovery", func() bool { return metrics.state.Value() == "healthy" })
	select {
	case event := <-eventRouter.Events():
		if !bytes.Equal(event.Frame.Data, frame.Data) {
			t.Fatalf("post-resubscription frame = %+v", event.Frame)
		}
	default:
		t.Fatal("no broadcast routed after resubscription")
	}
}

func TestOwnedPassiveBroadcastHealthAcrossInstances(t *testing.T) {
	metrics := ownedBroadcastMetrics()
	const terminalTransition = "healthy->degraded:resubscribe_failed"
	terminalBefore := broadcastMetricCount(metrics.transitions, terminalTransition)
	failed := startOwnedBroadcastFixture(t, newPassiveFixtureStream(), router.NewBusEventRouter(nil))
	if err := failed.reconstructor.Close(); err != nil {
		t.Fatal(err)
	}
	waitSubstrate(t, "terminal resubscription failure", func() bool {
		return metrics.state.Value() == "degraded" &&
			broadcastMetricCount(metrics.transitions, terminalTransition) == terminalBefore+1
	})

	peerStream := newPassiveFixtureStream()
	peerRouter := fullBroadcastRouter(t)
	queue := peerRouter.Events()
	<-queue
	startOwnedBroadcastFixture(t, peerStream, peerRouter)
	frame := substrateEnergyBroadcast()
	peerStream.exchange(t, frame, nil)
	waitSubstrate(t, "peer routes a broadcast", func() bool { return len(queue) == cap(queue) })
	if got := metrics.state.Value(); got != "degraded" {
		t.Fatalf("peer startup changed aggregate health to %q, want degraded", got)
	}

	resubscribesBefore := metrics.resubscribes.Value()
	peerStream.exchange(t, frame, nil)
	waitSubstrate(t, "peer overflow and resubscription", func() bool {
		return metrics.resubscribes.Value() == resubscribesBefore+1
	})
	failed.detach()
	if got := metrics.state.Value(); got != "degraded" {
		t.Fatalf("stopping the failed instance changed aggregate health to %q while the peer was degraded", got)
	}
	for len(queue) > 0 {
		<-queue
	}
	peerStream.exchange(t, frame, nil)
	waitSubstrate(t, "peer recovery after the failed instance stops", func() bool {
		return metrics.state.Value() == "healthy"
	})
}

func startOwnedBroadcastFixture(t *testing.T, stream *passiveFixtureStream, eventRouter *router.BusEventRouter) *passiveLane {
	t.Helper()
	lane, err := startOwnedBroadcastRouting(context.Background(), owner.Config{BroadcastListen: true}, owner.Substrate{
		Router: eventRouter, PassiveTransport: stream,
	}, nil)
	if err != nil || lane == nil {
		t.Fatalf("start routing: lane=%v err=%v", lane, err)
	}
	t.Cleanup(func() {
		lane.detach()
		if err := lane.reconstructor.Close(); err != nil {
			t.Error(err)
		}
	})
	return lane
}

func fullBroadcastRouter(t *testing.T) *router.BusEventRouter {
	t.Helper()
	eventRouter := router.NewBusEventRouter(nil)
	eventRouter.SetPlanes([]router.Plane{broadcastTestPlane()})
	for range cap(eventRouter.Events()) {
		if errs := eventRouter.HandleBroadcast(substrateEnergyBroadcast()); len(errs) != 0 {
			t.Fatalf("fill router queue: %v", errs)
		}
	}
	if cap(eventRouter.Events()) == 0 || len(eventRouter.Events()) != cap(eventRouter.Events()) {
		t.Fatal("fixture did not fill the router queue")
	}
	return eventRouter
}

func TestBroadcastSupervisorRecoversAfterLatestFaultFreeWindow(t *testing.T) {
	const window = 100 * time.Millisecond
	supervisor := newTestBroadcastSupervisor(nil, window)
	t.Cleanup(supervisor.stopRecovery)
	if supervisor.handleRouterFault([]error{errors.New("synthetic decode error")}) || supervisor.recovery != nil {
		t.Fatal("a non-overflow router error triggered recovery")
	}
	overflow := fmt.Errorf("router: %w", router.ErrBroadcastEventOverflow)
	if !supervisor.handleRouterFault([]error{overflow}) {
		t.Fatal("overflow was ignored")
	}
	first := supervisor.recovery
	if !supervisor.handleRouterFault([]error{overflow}) || supervisor.recovery == first || first.Stop() {
		t.Fatal("the second overflow did not replace the first recovery timer")
	}
	_, subscription := startBroadcastSupervisorFixture(t, newPassiveFixtureStream())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		supervisor.consume(ctx, subscription)
	}()
	t.Cleanup(func() { cancel(); <-done })
	waitSubstrate(t, "recovery after the fault-free window", func() bool {
		return supervisor.metrics.state.Value() == "healthy" &&
			broadcastMetricCount(supervisor.metrics.transitions, "degraded->healthy:fault_free_window") == 1
	})
}

func TestBroadcastSupervisorResubscribeFailureStaysDegraded(t *testing.T) {
	stream := newPassiveFixtureStream()
	reconstructor, initial := startBroadcastSupervisorFixture(t, stream)
	supervisor := newTestBroadcastSupervisor(fullBroadcastRouter(t), 20*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	sent := make(chan struct{})
	go func() {
		defer close(done)
		supervisor.run(ctx, initial, func() (*engine.PassiveClassifiedSubscription, error) {
			select {
			case <-sent:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			_ = reconstructor.Close()
			return reconstructor.Subscribe("terminal-fixture", engine.PassiveSubscriberCritical, 0)
		})
	}()
	t.Cleanup(func() { cancel(); <-done })
	stream.exchange(t, substrateEnergyBroadcast(), nil)
	close(sent)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("supervisor did not exit after resubscription failed")
	}
	if supervisor.metrics.state.Value() != "degraded" || supervisor.recovery != nil || supervisor.metrics.resubscribes.Value() != 0 ||
		broadcastMetricCount(supervisor.metrics.faults, "router_overflow") != 1 {
		t.Fatal("terminal resubscription failure did not leave the supervisor degraded")
	}
}

func newTestBroadcastSupervisor(eventRouter *router.BusEventRouter, window time.Duration) *broadcastSupervisor {
	return &broadcastSupervisor{
		router: eventRouter, recoveryWindow: window,
		metrics: &broadcastSupervisorMetrics{
			state: new(expvar.String), transitions: new(expvar.Map), faults: new(expvar.Map), resubscribes: new(expvar.Int),
			degraded: make(map[*broadcastSupervisor]struct{}),
		},
	}
}

func startBroadcastSupervisorFixture(t *testing.T, stream *passiveFixtureStream) (*engine.PassiveTransactionReconstructor, *engine.PassiveClassifiedSubscription) {
	t.Helper()
	cfg := engine.DefaultConfig()
	cfg.PassiveTransport = stream
	reconstructor, err := engine.StartPassiveTransactionReconstructor(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reconstructor.Close() })
	subscription, err := reconstructor.Subscribe("supervisor-fixture", engine.PassiveSubscriberCritical, 0)
	if err != nil {
		t.Fatal(err)
	}
	return reconstructor, subscription
}

func broadcastMetricCount(metric *expvar.Map, name string) int64 {
	if value, ok := metric.Get(name).(*expvar.Int); ok {
		return value.Value()
	}
	return 0
}

func assertBroadcastWorkerStopped(t *testing.T) {
	t.Helper()
	var stacks bytes.Buffer
	if err := pprof.Lookup("goroutine").WriteTo(&stacks, 2); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(stacks.Bytes(), []byte("driver.(*broadcastSupervisor).run(")) {
		t.Fatal("the broadcast supervisor remained after Stop")
	}
}
