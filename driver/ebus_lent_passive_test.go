package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestLentPassiveUsesHostEventsForScheduledReads(t *testing.T) {
	for _, withEfficiency := range []bool{true, false} {
		name := "without efficiency registration"
		if withEfficiency {
			name = "with efficiency registration"
		}
		t.Run(name, func(t *testing.T) {
			testLentPassiveScheduledRead(t, withEfficiency)
		})
	}
}

func testLentPassiveScheduledRead(t *testing.T, withEfficiency bool) {
	t.Helper()
	ctx := context.Background()
	f, raw := constructLentPassiveFixture(t, passiveStateOptions)
	var busEvent func(any) error
	var symbol func(any)
	attach := func(bus func(any) error, passive func(any)) func() {
		busEvent, symbol = bus, passive
		return f.chain.attach(protocol.BusObserverFunc(func(event protocol.BusEvent) error {
			return bus(event)
		}))
	}
	if err := f.built.factory.AttachLentPassive(f.built.key, attach); err != nil {
		t.Fatal(err)
	}
	readDocs, applyDocs := &lentEfficiencyDocuments{}, &lentEfficiencyDocuments{}
	efficiencyKey := f.built.key
	if !withEfficiency {
		efficiencyKey = "other-instance"
	}
	if err := f.built.factory.AttachLentWatchEfficiency(efficiencyKey, readDocs.append, applyDocs.append); err != nil {
		t.Fatal(err)
	}
	if f.chain.attaches.Load() != 0 {
		t.Fatal("host attached during registration")
	}
	f.built.HoldPolling()
	f.built.SetPollTiming(time.Now, func(context.Context, time.Duration) bool { return true })
	startSteppedPassFixture(t, f.built, f.session)
	lane := f.built.passive
	if lane == nil || f.chain.attaches.Load() != 1 || f.dials.Load() != 0 {
		t.Fatalf("start: lane=%v attaches=%d dials=%d", lane != nil, f.chain.attaches.Load(), f.dials.Load())
	}
	witness, err := lane.deduplicator.Subscribe("lent-host-witness", engine.DedupSubscriberNonCritical, 64)
	if err != nil {
		t.Fatal(err)
	}
	defer witness.Close()
	for _, step := range []string{"discovery", "boiler_fast"} {
		if err := f.built.RunRefreshStep(ctx, step); err != nil {
			t.Fatal(err)
		}
	}
	f.assertPressureRequest(t, true)
	cache := f.built.acquired.WatchObserver().(*engine.ShadowCache)
	key := engine.NewB509WatchKey(0x08, 0x0200)
	before := cache.Lookup(key, time.Minute)
	if !before.Found || before.Entry.Source != engine.ShadowWriteSourceActiveConfirmed {
		t.Fatalf("initial scheduled read: %+v", before)
	}
	var active protocol.BusEvent
	select {
	case active = <-f.chain.pressure:
	default:
		t.Fatal("host did not observe the active pressure read")
	}
	if local := lane.deduplicator.LocalAddressSnapshot(); !local.Known || local.Address != active.Request.Source {
		t.Fatalf("deduplicator local address = %+v, want %02x", local, active.Request.Source)
	}
	emitLentExchange(symbol, active.Request, active.Response.Data)
	if event := waitPassiveExchange(t, witness, active.Request); event.Disposition != engine.DedupDispositionMatchedActiveCopy {
		t.Fatalf("active copy disposition = %s", event.Disposition)
	}
	budgets := lane.deduplicator.Budgets()
	broadcast := protocol.Frame{Source: 0x10, Target: 0xfe, Primary: 0x07, Secondary: 0x00, Data: []byte{1}}
	for range budgets.RecoveryEventThreshold {
		emitLentExchange(symbol, broadcast, nil)
	}
	time.Sleep(budgets.RecoveryHysteresis)
	emitLentExchange(symbol, broadcast, nil)
	if got := cache.Lookup(key, time.Minute); got.Entry.LastWriteGeneration != before.Entry.LastWriteGeneration ||
		got.Entry.Source != engine.ShadowWriteSourceActiveConfirmed {
		t.Fatalf("active copy changed the cache: %+v", got)
	}

	readDocs.drain()
	if docs := applyDocs.drain(); len(docs) != 0 {
		t.Fatalf("direct-apply documents before third-party read: %s", docs)
	}
	thirdParty := active.Request
	thirdParty.Source = broadcast.Source
	emitLentExchange(symbol, thirdParty, []byte{0x0d, 0x02, 0x00, 0x80, 0x01})
	if event := waitPassiveExchange(t, witness, thirdParty); event.Disposition != engine.DedupDispositionUnmatchedThirdParty {
		t.Fatalf("third-party read disposition = %s", event.Disposition)
	}
	waitPassiveEntry(t, cache, key, func(entry engine.ShadowEntryView) bool {
		return entry.Source == engine.ShadowWriteSourcePassive && bytes.Equal(entry.Value, []byte{0x80, 0x01})
	})
	if err := f.built.RunRefreshStep(ctx, "boiler_fast"); err != nil {
		t.Fatal(err)
	}
	f.assertPressureRequest(t, false)
	f.assertPressure(t, 1.5)

	f.stop(t)
	tap := lane.reconstructor.Snapshot().TapStatus
	if f.chain.attaches.Load() != 1 || f.chain.detaches.Load() != 1 || raw.closed.Load() ||
		tap.Connected || tap.EndpointState != engine.PassiveEndpointStateClosed {
		t.Fatalf("stop: attaches=%d detaches=%d host closed=%t tap=%+v",
			f.chain.attaches.Load(), f.chain.detaches.Load(), raw.closed.Load(), tap)
	}
	events := witness.Events()
	for range len(events) {
		<-events
	}
	select {
	case _, open := <-events:
		if open {
			t.Fatal("passive subscription delivered an event after draining at Stop")
		}
	default:
		t.Fatal("passive subscription remained open after Stop")
	}
	assertPassiveWorkersStopped(t)
	if err := busEvent(protocol.BusEvent{Kind: protocol.BusEventObserverFault}); err != nil {
		t.Fatal(err)
	}
	emitLentExchange(symbol, thirdParty, nil)
	reads, applies := readDocs.drain(), applyDocs.drain()
	if withEfficiency {
		assertLentEfficiencyDocuments(t, key, reads, applies)
	} else if len(reads) != 0 || len(applies) != 0 {
		t.Fatalf("unregistered instance reported %d reads and %d direct applies", len(reads), len(applies))
	}
}

func TestLentPassiveFactoryRegistrationAndDisabledLane(t *testing.T) {
	attach := func(func(any) error, func(any)) func() {
		t.Error("registered host attached without a passive lane")
		return func() {}
	}
	callback := func([]byte) {}
	for _, register := range []bool{false, true} {
		name, options := "without registration", passiveStateOptions
		if register {
			name, options = "registered with observe-first disabled", `{"broadcast_listen":true}`
		}
		t.Run(name, func(t *testing.T) {
			f, _ := constructLentPassiveFixture(t, options)
			factory, key := f.built.factory, f.built.key
			if factory.AttachLentPassive(key, nil) == nil || factory.AttachLentWatchEfficiency(key, nil, callback) == nil ||
				factory.AttachLentWatchEfficiency(key, callback, nil) == nil {
				t.Fatal("nil registration succeeded")
			}
			if register {
				if err := factory.AttachLentPassive(key, attach); err != nil {
					t.Fatal(err)
				}
				if err := factory.AttachLentWatchEfficiency(key, callback, callback); err != nil {
					t.Fatal(err)
				}
				if factory.AttachLentPassive(key, attach) == nil || factory.AttachLentWatchEfficiency(key, callback, callback) == nil {
					t.Fatal("duplicate registration succeeded")
				}
			}
			startSteppedPassFixture(t, f.built, f.session)
			substrate := f.built.substrate
			if f.built.passive != nil || f.dials.Load() != 0 ||
				(substrate.PassiveTransport != nil) != register || (substrate.AttachActiveObserver != nil) != register {
				t.Fatalf("inactive lane: present=%t dials=%d stream=%t observer=%t", f.built.passive != nil,
					f.dials.Load(), substrate.PassiveTransport != nil, substrate.AttachActiveObserver != nil)
			}
			if factory.AttachLentPassive(key, attach) == nil || factory.AttachLentWatchEfficiency(key, callback, callback) == nil {
				t.Fatal("registration on a started instance succeeded")
			}
			f.stop(t)
			if register {
				assertLentStreamClosed(t, substrate.PassiveTransport)
			}
			assertPassiveWorkersStopped(t)
		})
	}
}

func assertLentStreamClosed(t *testing.T, stream transport.RawTransport) {
	t.Helper()
	done := make(chan error, 1)
	t.Cleanup(func() { _ = stream.Close() })
	go func() {
		_, err := stream.(transport.StreamEventReader).ReadEvent()
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("stopped passive stream returned an event")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("passive stream remained open after Stop")
	}
}

func TestLentPassiveDetachDisarmsBothCallbacks(t *testing.T) {
	var bus func(any) error
	var symbol func(any)
	observed, delivered, detaches := 0, 0, 0
	wantErr := errors.New("synthetic observer error")
	registration := lentObservation{attach: func(event func(any) error, passive func(any)) func() {
		bus, symbol = event, passive
		return func() {
			detaches++
			_ = bus(protocol.BusEvent{})
			symbol(transport.StreamEvent{})
		}
	}}
	detach := registration.attachObserver(protocol.BusObserverFunc(func(protocol.BusEvent) error {
		observed++
		return wantErr
	}), func(transport.StreamEvent) { delivered++ })
	if err := bus("wrong event type"); err != nil {
		t.Fatal(err)
	}
	symbol("wrong symbol type")
	if err := bus(protocol.BusEvent{}); err != wantErr {
		t.Fatalf("bus event error = %v, want %v", err, wantErr)
	}
	symbol(transport.StreamEvent{})
	detach()
	_ = bus(protocol.BusEvent{})
	symbol(transport.StreamEvent{})
	if observed != 1 || delivered != 1 || detaches != 1 {
		t.Fatalf("observed=%d delivered=%d detaches=%d", observed, delivered, detaches)
	}
}

func TestLentWatchEfficiencyPreservesObserverOutsideLentRegistration(t *testing.T) {
	for _, lent := range []bool{false, true} {
		factory := NewFactory()
		callback := func([]byte) { t.Error("unexpected lent watch-efficiency callback") }
		if err := factory.AttachLentWatchEfficiency("registered", callback, callback); err != nil {
			t.Fatal(err)
		}
		key := semdriver.InstanceKey("registered")
		if lent {
			key = "unregistered"
		}
		raw := &engine.BusObservabilityStore{}
		cfg := owner.Config{WatchEfficiencyObserver: raw}
		substrate := owner.Substrate{Lent: lent}
		if closeStream := factory.startLentObservation(key, &cfg, &substrate); closeStream != nil || cfg.WatchEfficiencyObserver != raw {
			t.Fatalf("lent=%t: original watch-efficiency observer was not preserved", lent)
		}
	}
}

func TestLentWatchEfficiencyDocumentsPreserveRecordAndKeyFields(t *testing.T) {
	key := engine.NewB509WatchKey(0x08, 0x0200)
	otherKey := engine.NewB516WatchKey(0x15, 1, 2, 3)
	now := time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC)
	ttl := 4 * time.Second
	readDocs, applyDocs := &lentEfficiencyDocuments{}, &lentEfficiencyDocuments{}
	observer := lentWatchEfficiency{read: readDocs.append, directApply: applyDocs.append}
	for _, keys := range [][2]engine.WatchKey{
		{key, otherKey},
		{otherKey, key},
		{nil, otherKey},
		{key, nil},
		{nil, nil},
	} {
		eventKey, descriptorKey := keys[0], keys[1]
		descriptor := engine.WatchDescriptor{Key: descriptorKey, DecoderID: "synthetic", FreshnessTTL: &ttl}
		hasDescriptor := eventKey != nil && descriptorKey != nil
		read := engine.WatchEfficiencyReadEvent{
			Key: eventKey, Descriptor: descriptor, HasDescriptor: hasDescriptor, ObservedAt: now, MaxAge: ttl,
			Stats: engine.SemanticReadExecutionStats{ActiveFetchAttempted: true, ActiveFetchSucceeded: true, ActiveFetchDuration: time.Second},
		}
		apply := engine.WatchEfficiencyDirectApplyEvent{
			Key: eventKey, Descriptor: descriptor, HasDescriptor: hasDescriptor, ObservedAt: now, CandidateEvaluated: true, Accepted: true,
		}
		observer.ObserveWatchRead(read)
		observer.ObserveWatchDirectApply(apply)
		assertLentDocumentRecord(t, readDocs.drain(), read, eventKey, descriptorKey)
		assertLentDocumentRecord(t, applyDocs.drain(), apply, eventKey, descriptorKey)
	}
}

type lentFixtureWire struct {
	*steppedPassWire
	closed atomic.Bool
}

func (w *lentFixtureWire) Close() error {
	w.closed.Store(true)
	return nil
}

func constructLentPassiveFixture(t *testing.T, options string) (*passiveFixture, *lentFixtureWire) {
	t.Helper()
	wire := &steppedPassWire{requested: make(chan struct{})}
	raw := &lentFixtureWire{steppedPassWire: wire}
	chain := &passiveFixtureObserver{wire: wire, pressure: make(chan protocol.BusEvent, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	bus := protocol.NewBus(raw, protocol.BusConfig{Observer: chain}, 0)
	bus.Run(ctx)
	devices := registry.NewDeviceRegistry(nil)
	devices.Register(registry.DeviceInfo{Address: 0x08, DeviceID: "BAI"})
	factory := NewLentFactory(func(context.Context) (any, any, any, any, func() int, func() string, error) {
		return devices, bus, raw, nil, nil, nil, nil
	})
	plans, err := factory.Plan(semdriver.Config{
		Instance: "lent-passive", Enabled: true, Transport: json.RawMessage(passiveFixtureTransport), Options: json.RawMessage(options),
	})
	if err != nil || len(plans) != 1 {
		t.Fatalf("plan lent passive fixture: %v, %v", plans, err)
	}
	built := constructHeld(t, factory, plans[0])
	f := &passiveFixture{built: built, session: newIndexedSession(built.key), wire: wire, chain: chain}
	built.cfg.TransportConfig.Dial = func(context.Context, string, string, time.Duration) (net.Conn, error) {
		f.dials.Add(1)
		return nil, errPassiveFixtureDial
	}
	return f, raw
}

func emitLentExchange(symbol func(any), request protocol.Frame, response []byte) {
	send := func(value byte, escaped bool) {
		symbol(transport.StreamEvent{Kind: transport.StreamEventByte, Byte: value, WasEscaped: escaped})
	}
	framed := func(payload []byte) {
		for _, value := range append(payload, protocol.CRC(payload)) {
			send(value, value == protocol.SymbolEscape || value == protocol.SymbolSyn)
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

type lentEfficiencyDocuments struct {
	mu   sync.Mutex
	docs [][]byte
}

func (d *lentEfficiencyDocuments) append(doc []byte) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.docs = append(d.docs, doc)
}

func (d *lentEfficiencyDocuments) drain() [][]byte {
	d.mu.Lock()
	defer d.mu.Unlock()
	docs := d.docs
	d.docs = nil
	return docs
}

type lentEfficiencyDocument struct {
	Key        lentWatchKey
	Descriptor struct{ Key lentWatchKey }
	Stats      engine.SemanticReadExecutionStats
	ObservedAt time.Time

	CandidateEvaluated, Accepted bool
}

func assertLentEfficiencyDocuments(t *testing.T, key engine.WatchKey, reads, applies [][]byte) {
	t.Helper()
	pressureDocuments := func(docs [][]byte) []lentEfficiencyDocument {
		var matches []lentEfficiencyDocument
		want := lentWatchKey{Canonical: key.Canonical(), Family: key.Family()}
		for _, doc := range docs {
			var event lentEfficiencyDocument
			if err := json.Unmarshal(doc, &event); err != nil {
				t.Fatalf("invalid efficiency document %s: %v", doc, err)
			}
			if event.Key.Canonical != want.Canonical {
				continue
			}
			if event.Key != want || event.Descriptor.Key != want || event.ObservedAt.IsZero() {
				t.Fatalf("pressure efficiency document has wrong keys or metadata: %s", doc)
			}
			matches = append(matches, event)
		}
		return matches
	}
	readEvents, applyEvents := pressureDocuments(reads), pressureDocuments(applies)
	if len(readEvents) != 1 || readEvents[0].Stats != (engine.SemanticReadExecutionStats{ServedFromShadow: true, ServedFromPassiveShadow: true}) {
		t.Fatalf("want one pressure read served from passive shadow, got %+v", readEvents)
	}
	if len(applyEvents) != 1 || !applyEvents[0].Accepted || !applyEvents[0].CandidateEvaluated {
		t.Fatalf("want one accepted passive pressure apply, got %+v", applyEvents)
	}
}

func assertLentDocumentRecord(t *testing.T, docs [][]byte, event any, key, descriptorKey engine.WatchKey) {
	t.Helper()
	if len(docs) != 1 {
		t.Fatalf("want one document per event, got %d", len(docs))
	}
	toMap := func(doc []byte) map[string]any {
		var value map[string]any
		if err := json.Unmarshal(doc, &value); err != nil {
			t.Fatalf("invalid document %s: %v", doc, err)
		}
		return value
	}
	keyRecord := func(key engine.WatchKey) any {
		if key == nil {
			return nil
		}
		return map[string]any{"Canonical": key.Canonical(), "Family": string(key.Family())}
	}
	native, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	want := toMap(native)
	want["Key"] = keyRecord(key)
	want["Descriptor"].(map[string]any)["Key"] = keyRecord(descriptorKey)
	if got := toMap(docs[0]); !reflect.DeepEqual(got, want) {
		t.Fatalf("document = %s, want %+v", docs[0], want)
	}
}
