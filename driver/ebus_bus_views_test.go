package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
)

func TestFactoryBusViewsExposeRecordedOwnedExchanges(t *testing.T) {
	factory := NewFactory()
	built, session := constructSubstrateFixture(t, factory, "recorded", ownedSubstrateDocument, "")
	reply := []byte{1, 0}
	active, _ := newSubstrateFixtureWire(t, func(protocol.Frame) []byte { return reply })
	built.cfg.TransportConfig.Dial = func(context.Context, string, string, time.Duration) (net.Conn, error) {
		return active, nil
	}
	startSteppedPassFixture(t, built, session)
	quiet := startOwnedSubstrateFixture(t, factory, "quiet", ownedSubstrateDocument, "")

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	for _, frame := range []protocol.Frame{
		{Source: 0x71, Target: 0x15, Primary: 7, Secondary: 4},
		{Source: 0x71, Target: 0x08, Primary: 7, Secondary: 4},
		{Source: 0x31, Target: 0x08, Primary: 0xB5, Secondary: 9, Data: []byte{0x0D, 2, 0}},
	} {
		if response, err := built.substrate.Bus.Send(ctx, frame); err != nil || response == nil || !bytes.Equal(response.Data, reply) {
			t.Fatalf("synthetic response = %v, %v", response, err)
		}
	}

	store := built.substrate.Observability
	want := store.Snapshot()
	evidence := built.substrate.IdentificationEvidence.Snapshot()
	if want.Summary.Messages.Count != 3 || len(want.Messages) != 3 || len(evidence.Exchanges) != 2 {
		t.Fatal("owned bus did not retain the three messages and two identification exchanges")
	}
	for i, target := range []byte{0x08, 0x15} {
		ex := evidence.Exchanges[i]
		if ex.Address != target || ex.Sequence != uint64(2-i) || ex.SessionID != evidence.SessionID ||
			ex.SessionID == "" || ex.CapturedAt.IsZero() ||
			!bytes.Equal(ex.Request, []byte{0x71, target, 7, 4, 0}) ||
			!bytes.Equal(ex.Response, []byte{2, 1, 0}) {
			t.Fatalf("identification exchange %d did not preserve the synthetic evidence", i)
		}
	}

	key := string(built.key)
	assertBusDocument(t, "summary", factory.BusSummary, key, want.Summary)
	assertBusDocument(t, "messages", factory.BusMessages, key, want.Messages)
	assertBusDocument(t, "periodicity", factory.BusPeriodicity, key, want.Periodicity)
	assertBusDocument(t, "identification", factory.BusIdentificationEvidence, key, evidence)
	assertBusDocument(t, "quiet messages", factory.BusMessages, string(quiet.key), quiet.substrate.Observability.RecentMessages(0))
	assertBusDocument(t, "quiet identification", factory.BusIdentificationEvidence, string(quiet.key), engine.IdentificationEvidenceSnapshot{})
	if got, err := factory.BusMetrics(key); err != nil || got != store.RenderPrometheus() ||
		!strings.Contains(got, "ebus_observability_recent_messages 3\n") {
		t.Fatalf("metrics did not match the engine output and message count, error = %v", err)
	}
}

func assertBusDocument(t *testing.T, name string, read func(string) ([]byte, error), key string, record any) {
	t.Helper()
	want, err := json.Marshal(record)
	if err != nil {
		t.Fatalf("%s oracle failed to marshal: %v", name, err)
	}
	if got, err := read(key); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("%s did not match the marshaled engine record, error = %v", name, err)
	}
}

func assertBusSpecimenDocuments(t *testing.T, factory *Factory, key string, store *engine.BusObservabilityStore) {
	t.Helper()
	for _, family := range []string{"0704", "0705"} {
		want := store.ProtocolSpecimens(family)
		if len(want) == 0 {
			t.Fatalf("synthetic sequence did not retain specimens for %s", family)
		}
		assertBusDocument(t, family, func(key string) ([]byte, error) {
			return factory.BusProtocolSpecimens(key, family)
		}, key, want)
	}
}

func TestFactoryBusPeriodicityPreservesRetainedIntervals(t *testing.T) {
	cfg := engine.DefaultConfig()
	cfg.TransportConfig.Protocol = engine.TransportENS
	cfg.BroadcastListen = true
	store := engine.NewBusObservabilityStore(cfg)
	raw := newSimulatedTransport()
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		bus := protocol.NewBus(raw, protocol.DefaultBusConfig(), 0)
		return owner.Substrate{Bus: bus, Transport: raw, Observability: store}, nil
	})
	built, session := constructSubstrateFixture(t, factory, "periodic", "", "")
	startSteppedPassFixture(t, built, session)

	at := time.Now().UTC()
	for i, secondary := range []byte{4, 4, 5} {
		store.OnPassiveClassifiedEvent(engine.PassiveClassifiedEvent{
			Kind: engine.PassiveClassifiedEventTransaction, ObservedAt: at.Add(time.Duration(i) * time.Second),
			HasRequest:  true,
			Request:     protocol.Frame{Source: 0x10, Target: 0x08, Primary: 7, Secondary: secondary},
			HasResponse: true, Response: protocol.Frame{Data: []byte{1, 0}},
		})
	}
	snapshot := store.Snapshot()
	if len(snapshot.Periodicity) != 2 || snapshot.Periodicity[0].SampleCount != 1 ||
		snapshot.Periodicity[0].LastInterval != time.Second {
		t.Fatal("synthetic sequence did not retain the periodic interval")
	}
	assertBusDocument(t, "populated periodicity", factory.BusPeriodicity, "periodic", snapshot.Periodicity)
	assertBusSpecimenDocuments(t, factory, "periodic", store)
}

func TestFactoryBusViewsRejectUnavailableInstances(t *testing.T) {
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{Lent: true}, nil
	})
	constructSubstrateFixture(t, factory, "unstarted", "", "")
	lent, session := constructSubstrateFixture(t, factory, "lent", "", "")
	startSteppedPassFixture(t, lent, session)

	for _, tc := range []struct{ key, reason string }{
		{"unknown", "was not constructed"},
		{"unstarted", "is not running"},
		{"lent", "lent substrate"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			for _, view := range []struct {
				name string
				read func(string) ([]byte, error)
			}{
				{"summary", factory.BusSummary},
				{"messages", factory.BusMessages},
				{"periodicity", factory.BusPeriodicity},
				{"identification", factory.BusIdentificationEvidence},
				{"specimens", func(key string) ([]byte, error) { return factory.BusProtocolSpecimens(key, "") }},
			} {
				if got, err := view.read(tc.key); got != nil || err == nil || !strings.Contains(err.Error(), tc.reason) {
					t.Errorf("%s returned %q, %v, want an error naming %s", view.name, got, err, tc.reason)
				}
			}
			if got, err := factory.BusMetrics(tc.key); got != "" || err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Errorf("metrics returned %q, %v, want an error naming %s", got, err, tc.reason)
			}
		})
	}
}

type busSnapshotDocument struct {
	Summary     engine.BusObservabilitySummary `json:"summary"`
	Messages    []json.RawMessage              `json:"messages"`
	Periodicity []json.RawMessage              `json:"periodicity"`
}

func decodeBusSnapshotDocument(t *testing.T, raw []byte) busSnapshotDocument {
	t.Helper()
	var doc busSnapshotDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("snapshot document did not decode: %v", err)
	}
	return doc
}

func assertCoherentBusSnapshot(t *testing.T, name string, doc busSnapshotDocument) {
	t.Helper()
	if doc.Summary.Messages.Count != len(doc.Messages) || doc.Summary.Periodicity.Count != len(doc.Periodicity) {
		t.Fatalf("%s reported %d messages and %d periodicity entries in the summary, %d and %d in the lists",
			name, doc.Summary.Messages.Count, doc.Summary.Periodicity.Count, len(doc.Messages), len(doc.Periodicity))
	}
}

func startBusSnapshotFixture(t *testing.T, key string) (*Factory, *engine.BusObservabilityStore) {
	t.Helper()
	cfg := engine.DefaultConfig()
	cfg.TransportConfig.Protocol = engine.TransportENS
	cfg.BroadcastListen = true
	store := engine.NewBusObservabilityStore(cfg)
	raw := newSimulatedTransport()
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		bus := protocol.NewBus(raw, protocol.DefaultBusConfig(), 0)
		return owner.Substrate{Bus: bus, Transport: raw, Observability: store}, nil
	})
	built, session := constructSubstrateFixture(t, factory, key, "", "")
	startSteppedPassFixture(t, built, session)
	return factory, store
}

func observeSyntheticTransaction(store *engine.BusObservabilityStore, at time.Time, secondary byte) {
	store.OnPassiveClassifiedEvent(engine.PassiveClassifiedEvent{
		Kind: engine.PassiveClassifiedEventTransaction, ObservedAt: at,
		HasRequest:  true,
		Request:     protocol.Frame{Source: 0x10, Target: 0x08, Primary: 7, Secondary: secondary},
		HasResponse: true, Response: protocol.Frame{Data: []byte{1, 0}},
	})
}

func TestFactoryBusSnapshotStaysCoherentAcrossAnInterveningObservation(t *testing.T) {
	factory, store := startBusSnapshotFixture(t, "snapshot")

	empty, err := factory.BusSnapshot("snapshot")
	if err != nil {
		t.Fatalf("empty snapshot failed: %v", err)
	}
	assertCoherentBusSnapshot(t, "empty snapshot", decodeBusSnapshotDocument(t, empty))
	if bytes.Contains(empty, []byte(`"messages":`+"[")) || bytes.Contains(empty, []byte(`"periodicity":`+"[")) {
		t.Fatalf("empty lists must follow the engine encoding, got %s", empty)
	}

	at := time.Now().UTC()
	for i, secondary := range []byte{4, 4} {
		observeSyntheticTransaction(store, at.Add(time.Duration(i)*time.Second), secondary)
	}
	first, err := factory.BusSnapshot("snapshot")
	if err != nil {
		t.Fatalf("first snapshot failed: %v", err)
	}
	captured := append([]byte(nil), first...)
	firstDoc := decodeBusSnapshotDocument(t, first)
	assertCoherentBusSnapshot(t, "first snapshot", firstDoc)
	if firstDoc.Summary.Messages.Count != 2 || firstDoc.Summary.Periodicity.Count != 1 {
		t.Fatalf("first snapshot counts = %d messages, %d periodicity, want 2 and 1",
			firstDoc.Summary.Messages.Count, firstDoc.Summary.Periodicity.Count)
	}

	observeSyntheticTransaction(store, at.Add(2*time.Second), 5)
	if !bytes.Equal(first, captured) {
		t.Fatal("an observation changed a document that was already returned")
	}
	second, err := factory.BusSnapshot("snapshot")
	if err != nil {
		t.Fatalf("second snapshot failed: %v", err)
	}
	secondDoc := decodeBusSnapshotDocument(t, second)
	assertCoherentBusSnapshot(t, "second snapshot", secondDoc)
	if secondDoc.Summary.Messages.Count != 3 || secondDoc.Summary.Periodicity.Count != 2 {
		t.Fatalf("second snapshot counts = %d messages, %d periodicity, want 3 and 2",
			secondDoc.Summary.Messages.Count, secondDoc.Summary.Periodicity.Count)
	}

	messages, err := factory.BusMessages("snapshot")
	if err != nil {
		t.Fatal(err)
	}
	periodicity, err := factory.BusPeriodicity("snapshot")
	if err != nil {
		t.Fatal(err)
	}
	summary, err := factory.BusSummary("snapshot")
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(second, &fields); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string][]byte{"summary": summary, "messages": messages, "periodicity": periodicity} {
		if !bytes.Equal(fields[name], want) {
			t.Errorf("snapshot field %q = %s, want the individual reader's %s", name, fields[name], want)
		}
	}
	if len(fields) != 3 {
		t.Errorf("snapshot has %d top-level fields, want summary, messages and periodicity", len(fields))
	}
	assertBusDocument(t, "snapshot", factory.BusSnapshot, "snapshot", store.Snapshot())
}

func TestFactoryBusSnapshotIsCoherentWhileObservationsArrive(t *testing.T) {
	factory, store := startBusSnapshotFixture(t, "racing")

	done := make(chan struct{})
	go func() {
		defer close(done)
		at := time.Now().UTC()
		for i := 0; i < 200; i++ {
			observeSyntheticTransaction(store, at.Add(time.Duration(i)*time.Millisecond), byte(i%7)+1)
		}
	}()
	for running := true; running; {
		select {
		case <-done:
			running = false
		default:
		}
		raw, err := factory.BusSnapshot("racing")
		if err != nil {
			t.Fatal(err)
		}
		assertCoherentBusSnapshot(t, "racing snapshot", decodeBusSnapshotDocument(t, raw))
	}
}

func TestFactoryBusSnapshotRejectsUnavailableInstances(t *testing.T) {
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{Lent: true}, nil
	})
	constructSubstrateFixture(t, factory, "unstarted", "", "")
	lent, session := constructSubstrateFixture(t, factory, "lent", "", "")
	startSteppedPassFixture(t, lent, session)

	for _, tc := range []struct{ key, reason string }{
		{"unknown", "was not constructed"},
		{"unstarted", "is not running"},
		{"lent", "lent substrate"},
	} {
		got, err := factory.BusSnapshot(tc.key)
		_, summaryErr := factory.BusSummary(tc.key)
		if got != nil || err == nil || !strings.Contains(err.Error(), tc.reason) || summaryErr == nil || err.Error() != summaryErr.Error() {
			t.Errorf("%s snapshot returned %q, %v, want the summary error naming %s", tc.key, got, err, tc.reason)
		}
	}
}
