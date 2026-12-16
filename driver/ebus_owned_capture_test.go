package driver

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/tree"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/graph"
)

type ownedCaptureRegistry struct {
	*tree.InstanceRegistry
	readers map[string]semdriver.NativeReader
	view    semdriver.ViewSpec
	first   sync.Once
	during  func(context.Context)
}

func (r *ownedCaptureRegistry) ReadMember(node semdriver.NodeRef, spec semdriver.MemberSpec, read semdriver.NativeReader) error {
	local := string(spec.Local)
	r.readers[local] = read
	return r.InstanceRegistry.ReadMember(node, spec, func(ctx context.Context) ([]byte, error) {
		if r.during != nil {
			r.first.Do(func() { r.during(ctx) })
		}
		return read(ctx)
	})
}

func (r *ownedCaptureRegistry) View(view semdriver.ViewSpec) error {
	r.view = view
	return r.InstanceRegistry.View(view)
}

func newOwnedCaptureTree(t *testing.T) *tree.Tree {
	t.Helper()
	catalog, err := graph.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	life := &lentBusTreeLife{}
	life.generation.Store(1)
	generic, err := tree.New(tree.Config{
		Registry: tree.RegistryConfig{Installation: "installation.0123456789abcdef", Bridge: "bridge.synthetic", Incarnation: "synthetic", Lifecycle: life},
		Cuts:     retainedPointTreeCuts{catalog: catalog}, Operations: struct{ tree.OperationPort }{},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(generic.Registry.Close)
	return generic
}

func startOwnedCapture(t *testing.T, generic *tree.Tree, key semdriver.InstanceKey, store *engine.BusObservabilityStore, evidence *engine.IdentificationEvidenceStore) (*instance, *ownedCaptureRegistry) {
	t.Helper()
	raw := newSimulatedTransport()
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{
			Bus: protocol.NewBus(raw, protocol.DefaultBusConfig(), 0), Transport: raw,
			Observability: store, IdentificationEvidence: evidence,
		}, nil
	})
	plans, err := factory.Plan(semdriver.Config{
		Instance: string(key), Enabled: true,
		Transport: json.RawMessage(`{"protocol":"ens","companion_target":8}`),
		Options:   json.RawMessage(`{"startup_source_override":127}`),
	})
	if err != nil || len(plans) != 1 {
		t.Fatalf("plan %s: %v, %v", key, plans, err)
	}
	if err := generic.Registry.Reserve(semdriver.Namespace{Owner: Kind, Key: "ebusreg"}, []semdriver.InstanceKey{key}); err != nil {
		t.Fatal(err)
	}
	bound, err := generic.Registry.Bind("ebusreg", key, 1)
	if err != nil {
		t.Fatal(err)
	}
	registered := &ownedCaptureRegistry{InstanceRegistry: bound, readers: make(map[string]semdriver.NativeReader)}
	built := constructHeld(t, factory, plans[0])
	if err := built.Start(context.Background(), lentBusTreeSession{registry: registered}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if report := built.Stop(context.Background()); !report.Confirmed || report.Err != nil {
			t.Errorf("stop %s: %+v", key, report)
		}
		if writes := raw.Writes(); writes != 0 {
			t.Errorf("%s wrote %d times to the synthetic wire", key, writes)
		}
	})
	return built, registered
}

func captureOwnedBus(t *testing.T, generic *tree.Tree, registered *ownedCaptureRegistry, during func(context.Context)) {
	t.Helper()
	registered.first = sync.Once{}
	ran := false
	registered.during = func(ctx context.Context) {
		ran = true
		during(ctx)
	}
	cut, err := generic.Capture(context.Background(), tree.CutOptions{})
	registered.during = nil
	if err != nil {
		t.Fatal(err)
	}
	if err := cut.Close(); err != nil {
		t.Fatal(err)
	}
	if !ran {
		t.Fatal("tree capture never invoked the registered native readers")
	}
}

func readOwnedCapture[T any](t *testing.T, ctx context.Context, registered *ownedCaptureRegistry, local string, limit int32) T {
	t.Helper()
	read := registered.readers[local]
	if read == nil {
		t.Fatalf("missing registered reader %s", local)
	}
	raw, err := read(ctx)
	if err != nil {
		t.Fatalf("read %s: %v", local, err)
	}
	if limit != 0 {
		for _, field := range registered.view.Records[0].Fields {
			if string(field.Member.Local) == local {
				raw, err = field.Project(raw, semdriver.ViewInputs{"limit": limit})
				if err != nil {
					t.Fatalf("project %s: %v", local, err)
				}
				break
			}
		}
	}
	var value T
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("decode %s: %v", local, err)
	}
	return value
}

func TestOwnedBusCaptureSharesRetainedObservationsInEitherSelectionOrder(t *testing.T) {
	for _, first := range []string{"query.bus_summary", "query.bus_messages"} {
		t.Run(first, func(t *testing.T) {
			cfg := engine.DefaultConfig()
			cfg.TransportConfig.Protocol = engine.TransportENS
			cfg.BroadcastListen = true
			store := engine.NewBusObservabilityStore(cfg)
			at := *store.Snapshot().Summary.LastUpdatedAt
			generic := newOwnedCaptureTree(t)
			built, registered := startOwnedCapture(t, generic, "owned", store, nil)
			for i, secondary := range []byte{4, 5, 4, 5} {
				observeSyntheticTransaction(store, at.Add(time.Duration(i+1)*time.Second), secondary)
			}

			captureOwnedBus(t, generic, registered, func(ctx context.Context) {
				var initial int
				switch first {
				case "query.bus_summary":
					initial = readOwnedCapture[busSummary](t, ctx, registered, first, 0).Messages.Count
				case "query.bus_messages":
					initial = readOwnedCapture[busMessagesList](t, ctx, registered, first, 0).Count
				}
				if initial != 4 {
					t.Fatalf("first field contained %d messages, want 4", initial)
				}
				observeSyntheticTransaction(store, at.Add(5*time.Second), 4)
				state := built.acquired.RetainedView().(interface{ SetDHW(*output.DhwStatus) })
				state.SetDHW(&output.DhwStatus{})
				built.FenceWithdrawal()
				if live := store.Snapshot(); len(live.Messages) != 5 {
					t.Fatalf("synthetic transaction did not reach the live store: %d messages", len(live.Messages))
				}
				checkOwnedCaptureObservations(t, ctx, registered, 4, 1, "BOOT_INIT", true)
			})
			captureOwnedBus(t, generic, registered, func(ctx context.Context) {
				checkOwnedCaptureObservations(t, ctx, registered, 5, 2, "LIVE_WARMUP", false)
			})
		})
	}
}

func checkOwnedCaptureObservations(t *testing.T, ctx context.Context, registered *ownedCaptureRegistry, count, samples int, phase string, admitted bool) {
	t.Helper()
	summary := readOwnedCapture[busSummary](t, ctx, registered, "query.bus_summary", 0)
	messages := readOwnedCapture[busMessagesList](t, ctx, registered, "query.bus_messages", 0)
	limited := readOwnedCapture[busMessagesList](t, ctx, registered, "query.bus_messages", 1)
	periodicity := readOwnedCapture[busPeriodicityList](t, ctx, registered, "query.bus_periodicity", 0)
	series := slices.IndexFunc(periodicity.Items, func(item busPeriodicityEntry) bool { return item.Secondary == 4 })
	if summary.Messages.Count != count || messages.Count != count || len(messages.Items) != count ||
		summary.Messages.Capacity != messages.Capacity || limited.Count != count ||
		len(limited.Items) != 1 || !reflect.DeepEqual(limited.Items[0], messages.Items[count-1]) {
		t.Fatalf("want %d retained messages, got summary=%+v list count=%d items=%d limited count=%d items=%d",
			count, summary.Messages, messages.Count, len(messages.Items), limited.Count, len(limited.Items))
	}
	if summary.Periodicity.Count != 2 || periodicity.Count != 2 || len(periodicity.Items) != 2 ||
		summary.Periodicity.Capacity != periodicity.Capacity || series < 0 || periodicity.Items[series].SampleCount != samples {
		t.Fatalf("want two series and %d samples for the updated family, got summary=%+v list=%+v", samples, summary.Periodicity, periodicity.Items)
	}
	for _, status := range []*busObservabilityStatus{summary.Status, messages.Status, periodicity.Status} {
		if status == nil || status.Startup == nil || status.Startup.Phase != phase || (status.BusAdmission != nil) != admitted ||
			!reflect.DeepEqual(status, summary.Status) {
			t.Fatalf("want startup %s and admission presence %t, got %s", phase, admitted, busQueryJSON(status))
		}
	}
	if got := readOwnedCapture[string](t, ctx, registered, "bus_observability_startup.phase", 0); got != phase {
		t.Fatalf("nested startup = %s, want %s", got, phase)
	}
}

func TestOwnedBusCaptureKeepsSourcesAndInstancesIndependent(t *testing.T) {
	cfg := engine.DefaultConfig()
	cfg.TransportConfig.Protocol = engine.TransportENS
	cfg.BroadcastListen = true
	store, otherStore := engine.NewBusObservabilityStore(cfg), engine.NewBusObservabilityStore(cfg)
	at := *store.Snapshot().Summary.LastUpdatedAt
	evidence, otherEvidence := newOwnedCaptureEvidence(), newOwnedCaptureEvidence()
	generic := newOwnedCaptureTree(t)
	_, registered := startOwnedCapture(t, generic, "both", store, evidence)
	_, obsOnly := startOwnedCapture(t, generic, "observability", otherStore, nil)
	_, idOnly := startOwnedCapture(t, generic, "identification", nil, otherEvidence)
	addOwnedCaptureEvidence(t, otherEvidence, 16)

	partialReads := 0
	obsOnly.during = func(ctx context.Context) {
		partialReads++
		checkOwnedCaptureAbsent(t, ctx, obsOnly, "query.bus_identification_evidence", "bus_identification_evidence.count")
		if other := readOwnedCapture[busMessagesList](t, ctx, obsOnly, "query.bus_messages", 0); other.Count != 0 || other.Items == nil {
			t.Fatalf("observability-only instance lost its empty list or shared another instance: %+v", other)
		}
	}
	idOnly.during = func(ctx context.Context) {
		partialReads++
		checkOwnedCaptureAbsent(t, ctx, idOnly, "query.bus_summary", "query.bus_messages", "query.bus_periodicity", "bus_observability_startup.phase")
		other := readOwnedCapture[busIdentificationEvidence](t, ctx, idOnly, "query.bus_identification_evidence", 0)
		if other.Count != 1 || len(other.Items) != 1 || other.Items[0].Address != 16 {
			t.Fatalf("identification-only instance shared another instance or lost its evidence: %+v", other)
		}
	}

	captureOwnedBus(t, generic, registered, func(ctx context.Context) {
		empty := readOwnedCapture[busMessagesList](t, ctx, registered, "query.bus_messages", 0)
		if empty.Count != 0 || empty.Items == nil {
			t.Fatalf("want empty retained list, got %+v", empty)
		}
		observeSyntheticTransaction(store, at.Add(time.Second), 4)
		addOwnedCaptureEvidence(t, evidence, 21)
		first := readOwnedCapture[busIdentificationEvidence](t, ctx, registered, "query.bus_identification_evidence", 0)
		addOwnedCaptureEvidence(t, evidence, 8)
		if live := evidence.Snapshot(); len(live.Exchanges) != 2 {
			t.Fatalf("second event did not reach identification store: %d exchanges", len(live.Exchanges))
		}
		limited := readOwnedCapture[busIdentificationEvidence](t, ctx, registered, "query.bus_identification_evidence", 1)
		if first.Count != 1 || len(first.Items) != 1 || first.Items[0].Address != 21 || !reflect.DeepEqual(first, limited) {
			t.Fatalf("identification should contain the first exchange in both reads: %+v / %+v", first, limited)
		}
		if count := readOwnedCapture[int](t, ctx, registered, "bus_identification_evidence.count", 0); count != 1 {
			t.Fatalf("nested identification count = %d, want 1", count)
		}
		if summary := readOwnedCapture[busSummary](t, ctx, registered, "query.bus_summary", 0); summary.Messages.Count != 0 {
			t.Fatalf("identification changes affected the held summary: %+v", summary.Messages)
		}
	})
	if partialReads != 2 {
		t.Fatalf("capture exercised %d partial instances, want 2", partialReads)
	}

	captureOwnedBus(t, generic, registered, func(ctx context.Context) {
		latest := readOwnedCapture[busIdentificationEvidence](t, ctx, registered, "query.bus_identification_evidence", 1)
		if latest.Count != 2 || len(latest.Items) != 1 || latest.Items[0].Address != 8 || latest.Items[0].Sequence != 2 {
			t.Fatalf("fresh capture lost latest identification evidence: %+v", latest)
		}
		observeSyntheticTransaction(store, at.Add(2*time.Second), 4)
		if live := store.Snapshot(); len(live.Messages) != 2 {
			t.Fatalf("second transaction did not reach the live store: %d messages", len(live.Messages))
		}
		summary := readOwnedCapture[busSummary](t, ctx, registered, "query.bus_summary", 0)
		if summary.Messages.Count != 2 {
			t.Fatalf("identification pinned observability early: %+v", summary.Messages)
		}
	})
}

func newOwnedCaptureEvidence() *engine.IdentificationEvidenceStore {
	return engine.NewIdentificationEvidenceStore(func() time.Time { return time.Unix(100, 0).UTC() })
}

func addOwnedCaptureEvidence(t *testing.T, evidence *engine.IdentificationEvidenceStore, target byte) {
	t.Helper()
	if err := evidence.OnBusEvent(protocol.BusEvent{
		Kind: protocol.BusEventAttemptComplete, Outcome: protocol.BusOutcomeSuccess, HasRequest: true, HasResponse: true,
		Request: protocol.Frame{Source: 0x71, Target: target, Primary: 7, Secondary: 4}, Response: protocol.Frame{Data: []byte{1, 0}},
	}); err != nil {
		t.Fatal(err)
	}
}

func checkOwnedCaptureAbsent(t *testing.T, ctx context.Context, registered *ownedCaptureRegistry, locals ...string) {
	t.Helper()
	for _, local := range locals {
		if raw, err := registered.readers[local](ctx); raw != nil || err == nil || err.Error() != "no retained record for "+local {
			t.Errorf("%s = %s, %v, want unavailable data", local, raw, err)
		}
	}
}

func TestOwnedBusCaptureRespectsCancellationAndStop(t *testing.T) {
	cfg := engine.DefaultConfig()
	cfg.TransportConfig.Protocol = engine.TransportENS
	generic := newOwnedCaptureTree(t)
	built, registered := startOwnedCapture(t, generic, "stopped", engine.NewBusObservabilityStore(cfg), newOwnedCaptureEvidence())

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, local := range []string{"query.bus_summary", "query.bus_identification_evidence"} {
		if raw, err := registered.readers[local](canceled); raw != nil || !errors.Is(err, context.Canceled) {
			t.Errorf("%s with canceled context = %s, %v", local, raw, err)
		}
	}

	captureOwnedBus(t, generic, registered, func(ctx context.Context) {
		readOwnedCapture[busSummary](t, ctx, registered, "query.bus_summary", 0)
		readOwnedCapture[busIdentificationEvidence](t, ctx, registered, "query.bus_identification_evidence", 0)
		if report := built.Stop(context.Background()); !report.Confirmed || report.Err != nil {
			t.Fatalf("stop: %+v", report)
		}
		checkOwnedCaptureAbsent(t, ctx, registered, "query.bus_summary", "query.bus_messages", "query.bus_periodicity", "query.bus_identification_evidence")
	})
	checkOwnedCaptureAbsent(t, context.Background(), registered, "query.bus_summary", "query.bus_identification_evidence")
}
