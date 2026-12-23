package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"reflect"
	"runtime/pprof"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	buserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

const passiveStateOptions = `{"observe_first":true,"passive_state_direct_apply":true,"broadcast_listen":true,"external_write_policy":"record_only"}`
const passiveFixtureTransport = `{"scan_source":49,"protocol":"tcp-plain","network":"unix","address":"synthetic-passive"}`

func TestFactoryPassiveLaneFeedsScheduledReadsAndAppliesExternalWritePolicy(t *testing.T) {
	for _, policy := range []engine.ObserveFirstExternalWritePolicy{
		engine.ObserveFirstExternalWritePolicyRecordOnly,
		engine.ObserveFirstExternalWritePolicyInvalidateOnly,
	} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			testPassiveScheduledPressure(t, policy)
		})
	}
}

func testPassiveScheduledPressure(t *testing.T, policy engine.ObserveFirstExternalWritePolicy) {
	t.Helper()
	ctx := context.Background()
	stream := newPassiveFixtureStream()
	options := bytes.ReplaceAll([]byte(passiveStateOptions), []byte("record_only"), []byte(policy))
	options = append(options[:len(options)-1], `,"startup_source_override":49}`...)
	f := constructPassiveFixture(t, string(options), passiveFixtureTransport, stream)
	f.built.passiveRecoveryHysteresis = time.Second
	f.built.HoldPolling()
	f.built.SetPollTiming(time.Now, func(context.Context, time.Duration) bool { return true })
	startSteppedPassFixture(t, f.built, f.session)
	lane := f.built.passive
	if lane == nil {
		t.Fatal("enabled passive lane did not start")
	}
	witness, err := lane.deduplicator.Subscribe("scheduled-read-witness", engine.DedupSubscriberNonCritical, 64)
	if err != nil {
		t.Fatal(err)
	}
	defer witness.Close()

	if err := f.built.RunRefreshStep(ctx, "discovery"); err != nil {
		t.Fatal(err)
	}
	if err := f.built.RunRefreshStep(ctx, "boiler_fast"); err != nil {
		t.Fatal(err)
	}
	f.assertPressureRequest(t, true)
	f.assertPressure(t, 0)
	cache := f.built.acquired.WatchObserver().(*engine.ShadowCache)
	key := engine.NewB509WatchKey(0x08, 0x0200)
	before := cache.Lookup(key, time.Minute)
	if !before.Found || before.Entry.Source != engine.ShadowWriteSourceActiveConfirmed {
		t.Fatalf("first scheduled read did not write active pressure: %+v", before)
	}
	var active protocol.BusEvent
	select {
	case active = <-f.chain.pressure:
	default:
		t.Fatal("observer chain did not see a successful active pressure read")
	}
	local := lane.deduplicator.LocalAddressSnapshot()
	if !local.Known || local.Address != active.Request.Source {
		t.Fatalf("local address from active bus: %+v, want %02x", local, active.Request.Source)
	}
	stream.exchange(t, active.Request, active.Response.Data)
	copyEvent := waitPassiveExchange(t, witness, active.Request)
	if copyEvent.Disposition != engine.DedupDispositionMatchedActiveCopy {
		t.Fatalf("passive copy disposition = %s, want matched active duplicate", copyEvent.Disposition)
	}

	recoverPassiveDeduplicator(t, stream, lane)
	if got := cache.Lookup(key, time.Minute); got.Entry.LastWriteGeneration != before.Entry.LastWriteGeneration ||
		got.Entry.Source != engine.ShadowWriteSourceActiveConfirmed {
		t.Fatalf("passive copy changed the active pressure entry: %+v", got)
	}

	thirdParty := active.Request
	thirdParty.Source = 0x10
	stream.exchange(t, thirdParty, []byte{0x0d, 0x02, 0x00, 0x80, 0x01})
	read := waitPassiveExchange(t, witness, thirdParty)
	if read.Disposition != engine.DedupDispositionUnmatchedThirdParty ||
		read.Fingerprint.SharedWatchKey == nil || read.Fingerprint.SharedWatchKey.Canonical() != key.Canonical() ||
		read.FamilyPolicy.DirectApplyPolicy != engine.ObserveFirstDirectApplyPolicyStateDefault {
		t.Fatalf("third-party pressure read adjudication: %+v", read)
	}
	waitPassiveEntry(t, cache, key, func(entry engine.ShadowEntryView) bool {
		return entry.Source == engine.ShadowWriteSourcePassive && bytes.Equal(entry.Value, []byte{0x80, 0x01})
	})
	assertPassiveWatchSummary(t, f.built)

	write := thirdParty
	write.Data = []byte{0x0e, 0x02, 0x00, 0x40, 0x01}
	stream.exchange(t, write, []byte{0x0e, 0x02, 0x00, 0x01})
	adjudicated := waitPassiveExchange(t, witness, write)
	if adjudicated.FamilyPolicy.EffectiveExternalWritePolicy != policy {
		t.Fatalf("external write policy = %s, want %s", adjudicated.FamilyPolicy.EffectiveExternalWritePolicy, policy)
	}
	invalidates := policy == engine.ObserveFirstExternalWritePolicyInvalidateOnly
	wantDisposition := engine.DedupDispositionObservabilityOnly
	if invalidates {
		wantDisposition = engine.DedupDispositionUnmatchedThirdParty
	}
	if adjudicated.Disposition != wantDisposition {
		t.Fatalf("external write disposition = %s, want %s", adjudicated.Disposition, wantDisposition)
	}
	if invalidates {
		waitPassiveEntry(t, cache, key, func(entry engine.ShadowEntryView) bool {
			return entry.InvalidationReason == engine.ShadowInvalidationReasonExternalWrite &&
				entry.InvalidationSource == engine.ShadowInvalidationSourcePassive
		})
		summary, err := f.built.factory.WatchSummary(f.built.key)
		if err != nil {
			t.Fatal(err)
		}
		if countPassiveWatchClass(summary.Inventory.StateClasses, "invalidated") != 1 {
			t.Fatalf("watch summary did not report the passive invalidation: %+v", summary)
		}
	}

	if err := f.built.RunRefreshStep(ctx, "boiler_fast"); err != nil {
		t.Fatal(err)
	}
	f.assertPressureRequest(t, invalidates)
	if invalidates {
		f.assertPressure(t, 0)
	} else {
		f.assertPressure(t, 1.5)
	}
}

func TestFactoryPassiveLaneSkipsDisabledUnsupported(t *testing.T) {
	for _, tc := range []struct {
		name, options, endpoint string
	}{
		{"observe-first off", `{"passive_state_direct_apply":true,"broadcast_listen":true}`, passiveFixtureTransport},
		{"no lane flag", `{"observe_first":true,"broadcast_listen":true}`, passiveFixtureTransport},
		{"broadcast off", `{"observe_first":true,"passive_state_direct_apply":true}`, passiveFixtureTransport},
		{"unsupported", passiveStateOptions, `{"protocol":"ebusd-tcp","network":"unix","address":"synthetic-passive"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := constructPassiveFixture(t, tc.options, tc.endpoint, nil)
			f.built.HoldPolling()
			startSteppedPassFixture(t, f.built, f.session)
			if f.built.passive != nil || f.chain.attaches.Load() != 0 || f.dials.Load() != 0 {
				t.Fatalf("disabled passive lane: lane=%v attaches=%d dials=%d", f.built.passive != nil, f.chain.attaches.Load(), f.dials.Load())
			}
			f.stop(t)
			assertPassiveWorkersStopped(t)
		})
	}
}

func TestFactoryPassiveLaneStartsBeforeOwnerPollingAndStops(t *testing.T) {
	for _, tc := range []struct {
		name, options  string
		awaitAdmission bool
	}{
		{"automatic state", `{"observe_first":true,"broadcast_listen":true,"passive_state_direct_apply":true,"startup_source_override":49}`, false},
		{"admitted write", `{"observe_first":true,"broadcast_listen":true,"external_write_policy":"invalidate_only"}`, true},
		{"automatic config", `{"observe_first":true,"broadcast_listen":true,"passive_config_direct_apply":true,"startup_source_override":49}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := newPassiveFixtureStream()
			f := constructPassiveFixture(t, tc.options, passiveFixtureTransport, stream)
			if tc.awaitAdmission {
				if err := f.built.factory.AwaitAdmission(f.built.key); err != nil {
					t.Fatal(err)
				}
			}
			startSteppedPassFixture(t, f.built, f.session)
			lane := f.built.passive
			if lane == nil || f.chain.attaches.Load() != 1 || f.dials.Load() != 0 {
				t.Fatalf("passive startup: lane=%v attaches=%d dials=%d", lane != nil, f.chain.attaches.Load(), f.dials.Load())
			}
			if tc.awaitAdmission {
				select {
				case <-f.wire.requested:
					t.Fatal("owner polled before admission")
				default:
				}
				if err := f.built.factory.Admit(f.built.key, 0x31, 0); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case <-f.wire.requested:
			case <-time.After(5 * time.Second):
				t.Fatal("owner did not begin polling")
			}
			if f.chain.unobserved.Load() != 0 {
				t.Fatal("owner started polling before the passive observer attached")
			}
			f.stop(t)
			f.stop(t)
			if f.chain.detaches.Load() != 1 || stream.closes.Load() != 1 ||
				lane.reconstructor.Snapshot().TapStatus.EndpointState != engine.PassiveEndpointStateClosed {
				t.Fatalf("passive shutdown: detaches=%d closes=%d tap=%+v", f.chain.detaches.Load(), stream.closes.Load(), lane.reconstructor.Snapshot().TapStatus)
			}
			if witness, err := lane.deduplicator.Subscribe("stopped-lane-witness", engine.DedupSubscriberNonCritical, 1); err == nil {
				witness.Close()
				t.Fatal("deduplicator remained open after Stop")
			}
			assertPassiveWorkersStopped(t)
		})
	}
}

func TestFactoryOwnedPassiveLaneDialsOnceAndReleasesConnection(t *testing.T) {
	f := constructPassiveFixture(t, passiveStateOptions, passiveFixtureTransport, nil)
	active, peer := net.Pipe()
	t.Cleanup(func() { _ = peer.Close() })
	t.Cleanup(func() { _ = active.Close() })
	f.built.cfg.TransportConfig.Dial = func(_ context.Context, network, address string, _ time.Duration) (net.Conn, error) {
		f.dials.Add(1)
		if network != "unix" || address != "synthetic-passive" {
			return nil, errors.New("wrong passive endpoint")
		}
		return active, nil
	}
	f.built.HoldPolling()
	f.built.listenWarmup = testListenWarmup
	startSteppedPassFixture(t, f.built, f.session)
	if f.built.passive == nil || f.dials.Load() != 1 {
		t.Fatalf("owned passive startup: lane=%v dials=%d", f.built.passive != nil, f.dials.Load())
	}
	if err := peer.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	f.stop(t)
	if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("passive connection after Stop: %v, want EOF", err)
	}
	assertPassiveWorkersStopped(t)
}

func TestFactoryPassiveLaneStartFailureRollsBackAttachment(t *testing.T) {
	f := constructPassiveFixture(t, passiveStateOptions, passiveFixtureTransport, nil)
	f.built.HoldPolling()
	err := f.built.Start(context.Background(), f.session)
	if !errors.Is(err, errPassiveFixtureDial) {
		t.Fatalf("Start = %v, want passive dial error", err)
	}
	if f.built.running() || f.built.passive != nil || f.chain.detaches.Load() != 1 || f.dials.Load() != 1 {
		t.Fatalf("failed Start left state: running=%v lane=%v detaches=%d dials=%d", f.built.running(), f.built.passive != nil, f.chain.detaches.Load(), f.dials.Load())
	}
	select {
	case <-f.wire.requested:
		t.Fatal("owner polled after passive startup failed")
	default:
	}
	f.stop(t)
	assertPassiveWorkersStopped(t)
}

type passiveFixture struct {
	built   *instance
	session *indexedSession
	wire    *steppedPassWire
	chain   *passiveFixtureObserver
	dials   atomic.Int32
}

var errPassiveFixtureDial = errors.New("synthetic passive dial failed")

func constructPassiveFixture(t *testing.T, options, endpoint string, stream transport.RawTransport) *passiveFixture {
	t.Helper()
	wire := &steppedPassWire{requested: make(chan struct{})}
	chain := &passiveFixtureObserver{wire: wire, pressure: make(chan protocol.BusEvent, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	bus := protocol.NewBus(wire, protocol.BusConfig{Observer: chain}, 0)
	bus.Run(ctx)
	devices := registry.NewDeviceRegistry(nil)
	devices.Register(registry.DeviceInfo{Address: 0x08, DeviceID: "BAI"})
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{
			Registry: devices, Bus: bus, Transport: wire,
			PassiveTransport: stream, AttachActiveObserver: chain.attach,
		}, nil
	})
	plans, err := factory.Plan(semdriver.Config{
		Instance: "passive", Enabled: true, Transport: json.RawMessage(endpoint), Options: optionsWithoutStartupScan(t, json.RawMessage(options)),
	})
	if err != nil || len(plans) != 1 {
		t.Fatalf("plan passive fixture: %v, %v", plans, err)
	}
	built, err := factory.Construct(ctx, plans[0])
	if err != nil {
		t.Fatal(err)
	}
	f := &passiveFixture{built: built.(*instance), session: newIndexedSession(plans[0].Instance), wire: wire, chain: chain}
	f.built.cfg.TransportConfig.Dial = func(context.Context, string, string, time.Duration) (net.Conn, error) {
		f.dials.Add(1)
		return nil, errPassiveFixtureDial
	}
	return f
}

func (f *passiveFixture) stop(t *testing.T) {
	t.Helper()
	if report := f.built.Stop(context.Background()); !report.Confirmed || report.Err != nil {
		t.Fatalf("stop: %+v", report)
	}
}

func (f *passiveFixture) assertPressureRequest(t *testing.T, want bool) {
	t.Helper()
	count := 0
	for _, request := range f.wire.drainRequests() {
		if request == "b509:0d0200" {
			count++
		}
	}
	if (count > 0) != want {
		t.Fatalf("scheduled pressure requests = %d, want bus request: %v", count, want)
	}
}

func (f *passiveFixture) assertPressure(t *testing.T, want float64) {
	t.Helper()
	boiler := f.built.acquired.RetainedView().BoilerStatus()
	if boiler == nil || boiler.State.WaterPressureBar == nil || *boiler.State.WaterPressureBar != want {
		t.Fatalf("retained boiler = %+v, want pressure %v", boiler, want)
	}
}

func recoverPassiveDeduplicator(t *testing.T, stream *passiveFixtureStream, lane *passiveLane) {
	t.Helper()
	budgets := lane.deduplicator.Budgets()
	broadcast := protocol.Frame{Source: 0x10, Target: 0xfe, Primary: 0x07, Secondary: 0x00, Data: []byte{1}}
	for range budgets.RecoveryEventThreshold {
		stream.exchange(t, broadcast, nil)
	}
	time.Sleep(budgets.RecoveryHysteresis)
	stream.exchange(t, broadcast, nil)
}

type passiveFixtureObserver struct {
	wire       *steppedPassWire
	pressure   chan protocol.BusEvent
	mu         sync.RWMutex
	next       protocol.BusObserver
	attaches   atomic.Int32
	detaches   atomic.Int32
	unobserved atomic.Int32
}

func (o *passiveFixtureObserver) attach(observer protocol.BusObserver) func() {
	o.mu.Lock()
	o.next = observer
	o.attaches.Add(1)
	o.mu.Unlock()
	return func() {
		o.mu.Lock()
		o.next = nil
		o.detaches.Add(1)
		o.mu.Unlock()
	}
}

func (o *passiveFixtureObserver) OnBusEvent(event protocol.BusEvent) error {
	o.mu.RLock()
	if o.next != nil {
		_ = o.next.OnBusEvent(event)
	} else if event.Kind == protocol.BusEventRequestComplete && o.detaches.Load() == 0 {
		o.unobserved.Add(1)
	}
	o.mu.RUnlock()
	if event.Kind == protocol.BusEventAttemptComplete && event.Outcome == protocol.BusOutcomeSuccess &&
		event.HasRequest && event.HasResponse && event.Request.Primary == 0xb5 &&
		event.Request.Secondary == 0x09 && bytes.Equal(event.Request.Data, []byte{0x0d, 0x02, 0x00}) {
		select {
		case o.pressure <- event:
		default:
		}
	}
	return o.wire.observe(event)
}

type passiveFixtureStream struct {
	symbols chan transport.StreamEvent
	closed  chan struct{}
	closes  atomic.Int32
}

func newPassiveFixtureStream() *passiveFixtureStream {
	return &passiveFixtureStream{symbols: make(chan transport.StreamEvent), closed: make(chan struct{})}
}

func (s *passiveFixtureStream) ReadEvent() (transport.StreamEvent, error) {
	select {
	case event := <-s.symbols:
		return event, nil
	case <-s.closed:
		return transport.StreamEvent{}, buserrors.ErrTransportClosed
	}
}

func (s *passiveFixtureStream) ReadByte() (byte, error) {
	event, err := s.ReadEvent()
	return event.Byte, err
}

func (*passiveFixtureStream) Write([]byte) (int, error) {
	return 0, errors.New("passive stream is read-only")
}

func (s *passiveFixtureStream) Close() error {
	if s.closes.Add(1) == 1 {
		close(s.closed)
	}
	return nil
}

func (s *passiveFixtureStream) exchange(t *testing.T, request protocol.Frame, response []byte) {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	send := func(symbol byte, escaped bool) {
		select {
		case s.symbols <- transport.StreamEvent{Kind: transport.StreamEventByte, Byte: symbol, WasEscaped: escaped}:
		case <-timer.C:
			t.Fatal("passive stream stopped reading synthetic symbols")
		case <-s.closed:
			t.Fatal("passive stream closed during synthetic exchange")
		}
	}
	framed := func(payload []byte) {
		for _, symbol := range append(payload, protocol.CRC(payload)) {
			send(symbol, symbol == protocol.SymbolEscape || symbol == protocol.SymbolSyn)
		}
	}
	send(protocol.SymbolSyn, false)
	framed(append([]byte{request.Source, request.Target, request.Primary, request.Secondary, byte(len(request.Data))}, request.Data...))
	if response != nil {
		send(protocol.SymbolAck, false)
		framed(append([]byte{byte(len(response))}, response...))
		send(protocol.SymbolAck, false)
	}
	send(protocol.SymbolSyn, false)
}

func waitPassiveExchange(t *testing.T, witness *engine.AdjudicatedPassiveSubscription, request protocol.Frame) engine.AdjudicatedPassiveEvent {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		select {
		case event, open := <-witness.Events():
			if !open {
				t.Fatal("passive witness closed before synthetic exchange")
			}
			if event.Event.HasRequest && event.Event.Request.Source == request.Source &&
				event.Event.Request.Target == request.Target && event.Event.Request.Primary == request.Primary &&
				event.Event.Request.Secondary == request.Secondary && bytes.Equal(event.Event.Request.Data, request.Data) {
				return event
			}
		case <-timer.C:
			t.Fatalf("no adjudication for synthetic request %+v", request)
		}
	}
}

func waitPassiveEntry(t *testing.T, cache *engine.ShadowCache, key engine.WatchKey, matches func(engine.ShadowEntryView) bool) {
	t.Helper()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		lookup := cache.Lookup(key, time.Minute)
		if lookup.Found && matches(lookup.Entry) {
			return
		}
		select {
		case <-timer.C:
			t.Fatalf("cache entry %s did not reach expected state: %+v", key.Canonical(), lookup)
		case <-ticker.C:
		}
	}
}

func assertPassiveWatchSummary(t *testing.T, built *instance) {
	t.Helper()
	summary, err := built.factory.WatchSummary(built.key)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(summary, built.acquired.WatchSummary()) || summary.Inventory.TotalEntries == 0 ||
		summary.ActivationCounts.ActiveKeys == 0 || countPassiveWatchClass(summary.DirectApplyEligibilityClasses, "state_eligible") == 0 {
		t.Fatalf("passive watch entries, active keys or eligibility class missing: %+v", summary)
	}
}

func countPassiveWatchClass(classes []engine.WatchSummaryClassCount, name string) int {
	for _, class := range classes {
		if class.Class == name {
			return class.Count
		}
	}
	return 0
}

func assertPassiveWorkersStopped(t *testing.T) {
	t.Helper()
	names := []string{
		"engine.(*PassiveBusTap).run(",
		"engine.(*ActivePassiveDeduplicator).runPassiveLoop(",
		"engine.(*ActivePassiveDeduplicator).runExpiryLoop(",
		"owner.(*vaillantSemanticPoller).attachPassiveShadowProducer.func",
	}
	// A worker can still appear in the profile while returning from its deferred Done.
	deadline := time.Now().Add(2 * time.Second)
	var stacks bytes.Buffer
	for {
		stacks.Reset()
		if err := pprof.Lookup("goroutine").WriteTo(&stacks, 2); err != nil {
			t.Fatal(err)
		}
		var remaining []string
		for _, name := range names {
			if bytes.Contains(stacks.Bytes(), []byte(name)) {
				remaining = append(remaining, name)
			}
		}
		if len(remaining) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("passive workers remained after Stop: %v", remaining)
		}
		time.Sleep(time.Millisecond)
	}
}
