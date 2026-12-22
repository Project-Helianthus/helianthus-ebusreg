package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/tree"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type lentBusTreeSession struct {
	factoryInstallationSession
	registry semdriver.NativeRegistry
}

func (s lentBusTreeSession) Native() semdriver.NativeRegistry { return s.registry }

type lentBusTreeLife struct {
	tree.LifecycleSource
	generation atomic.Uint64
}

func (*lentBusTreeLife) OnFence(func(tree.Fence)) func() { return func() {} }
func (l *lentBusTreeLife) State(tree.InstanceRef) (tree.InstanceState, error) {
	return tree.InstanceState{Name: "running", Generation: l.generation.Load()}, nil
}

func TestFactoryBusQueryFieldsMatchLegacySchema(t *testing.T) {
	left, right := busQueryRegistry(t, "bus-a", owner.Config{}, owner.Substrate{}), busQueryRegistry(t, "bus-b", owner.Config{}, owner.Substrate{})
	legacy := legacyBusQuerySchema(t)
	records := make(map[string]semdriver.ViewRecord)
	for _, record := range left.view.Records {
		if _, duplicate := records[record.Name]; duplicate {
			t.Fatalf("duplicate record %s", record.Name)
		}
		records[record.Name] = record
	}
	seen := map[string]bool{}
	fieldCount := 0
	var check func(string, string)
	check = func(record, field string) {
		t.Helper()
		registered := records["ebusreg_"+record]
		want, ok := legacy[record][field]
		if !ok {
			t.Fatalf("missing legacy field %s.%s", record, field)
		}
		for _, got := range registered.Fields {
			if got.Name != field {
				continue
			}
			fieldCount++
			key := semdriver.MemberKey{Namespace: "ebusreg", Instance: left.instance, Node: semdriver.NodeID(left.root.ID), Local: semdriver.MemberID(record + "." + field)}
			wantType, child := want.Type.viewType(legacy)
			if got.Member != key || got.Type != wantType || got.Unit != "" || left.members[key] == nil {
				t.Fatalf("%s.%s = %+v, want %+v of type %+v", record, field, got, key, wantType)
			}
			checkBusQueryArguments(t, got, want.Args)
			checkBusQueryScope(t, key, left, right)
			if child != "" && !seen[child] {
				seen[child] = true
				if len(records["ebusreg_"+child].Fields) != len(legacy[child]) {
					t.Fatalf("%s field count differs from legacy schema", child)
				}
				for name := range legacy[child] {
					check(child, name)
				}
			}
			return
		}
		t.Fatalf("missing namespace field %s.%s", record, field)
	}
	for _, field := range []string{"bus_summary", "bus_messages", "bus_periodicity", "bus_identification_evidence"} {
		check("query", field)
	}
	if len(seen) != 20 || fieldCount != 120 || len(records) != 54 || len(left.members) != 366 || len(right.members) != 366 {
		t.Fatalf("bus registration: %d bus records, %d bus fields, %d total records and %d/%d readers", len(seen), fieldCount, len(records), len(left.members), len(right.members))
	}
	t.Logf("%d bus records and %d fields match the legacy shapes and both instance scopes", len(seen), fieldCount)
}

func busQueryRegistry(t *testing.T, id semdriver.InstanceKey, cfg owner.Config, substrate owner.Substrate) *indexedRegistry {
	t.Helper()
	registry := newIndexedSession(id).registry.(*indexedRegistry)
	acquired := owner.NewAcquisition(cfg, substrate)
	bus := busViewSource{acquired: acquired, cadence: acquired.Schedule()["refresh_state"]}
	if err := registerFactoryIndex(registry, id, acquired, bus.roots(context.Background())...); err != nil {
		t.Fatal(err)
	}
	return registry
}

type legacyBusType struct {
	Kind, Name string
	OfType     *legacyBusType
}

type legacyBusArgument struct {
	Name string
	Type legacyBusType
}

type legacyBusField struct {
	Name string
	Type legacyBusType
	Args []legacyBusArgument
}

func legacyBusQuerySchema(t *testing.T) map[string]map[string]legacyBusField {
	t.Helper()
	type record struct {
		Name   string
		Fields []legacyBusField
	}
	var fixture struct {
		Response struct {
			Schema struct{ Types []record } `json:"__schema"`
		}
	}
	raw, err := os.ReadFile("vaillant/output/testdata/query_schema_introspection.golden.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	schema := make(map[string]map[string]legacyBusField)
	for _, typ := range fixture.Response.Schema.Types {
		if len(typ.Fields) != 0 {
			schema[typ.Name] = make(map[string]legacyBusField)
		}
		for _, field := range typ.Fields {
			schema[typ.Name][field.Name] = field
		}
	}
	return schema
}

func (typ legacyBusType) viewType(schema map[string]map[string]legacyBusField) (semdriver.ViewType, string) {
	shape := semdriver.ViewType{Nullable: typ.Kind != "NON_NULL"}
	if !shape.Nullable {
		typ = *typ.OfType
	}
	if typ.Kind == "LIST" {
		shape.List = true
		typ = *typ.OfType.OfType
	}
	shape.Name = typ.Name
	if schema[typ.Name] != nil {
		shape.Name, shape.Record = "ebusreg_"+typ.Name, true
		return shape, typ.Name
	}
	return shape, ""
}

func checkBusQueryArguments(t *testing.T, field semdriver.ViewField, args []legacyBusArgument) {
	t.Helper()
	if len(args) == 0 {
		if len(field.Inputs) != 0 || field.Project != nil {
			t.Fatalf("%s unexpectedly declares input: %+v", field.Name, field.Inputs)
		}
		return
	}
	if len(args) != 1 || args[0].Name != "limit" || args[0].Type != (legacyBusType{Kind: "SCALAR", Name: "Int"}) ||
		!slices.Equal(field.Inputs, []semdriver.ViewInput{{Name: "limit", Type: semdriver.ViewInputInt32}}) || field.Project == nil {
		t.Fatalf("%s inputs %v differ from legacy %v", field.Name, field.Inputs, args)
	}
}

func checkBusQueryScope(t *testing.T, key semdriver.MemberKey, left, right *indexedRegistry) {
	t.Helper()
	other := semdriver.MemberKey{Namespace: key.Namespace, Instance: right.instance, Node: semdriver.NodeID(right.root.ID), Local: key.Local}
	if right.members[other] == nil || left.members[other] != nil || indexedAddress(key) == indexedAddress(other) {
		t.Fatalf("unscoped bus readers for %s", key.Local)
	}
	for _, changed := range []semdriver.MemberKey{
		{Namespace: "other", Instance: key.Instance, Node: key.Node, Local: key.Local},
		{Namespace: key.Namespace, Instance: other.Instance, Node: key.Node, Local: key.Local},
		{Namespace: key.Namespace, Instance: key.Instance, Node: other.Node, Local: key.Local},
		{Namespace: key.Namespace, Instance: key.Instance, Node: key.Node, Local: key.Local + ".other"},
	} {
		if left.members[changed] != nil || right.members[changed] != nil {
			t.Fatalf("unexpected reader for mutated member %v", changed)
		}
	}
}

func TestBusQueryLimitProjectsDetachedLists(t *testing.T) {
	const retained = `{"count":3,"items":[{"address":8,"sequence":1},{"address":16,"sequence":3},{"address":21,"sequence":2}]}`
	original := []byte(retained)
	for _, project := range []semdriver.ViewProjector{projectBusMessages, projectBusPeriodicity, projectBusIdentification} {
		if got, err := project(original, nil); err != nil || !bytes.Equal(got, original) {
			t.Fatalf("omitted limit changed the retained list: %s, %v", got, err)
		}
		for _, invalid := range []int32{0, -1} {
			if got, err := project(original, semdriver.ViewInputs{"limit": invalid}); err == nil || got != nil {
				t.Fatalf("limit %d returned %s, %v", invalid, got, err)
			}
		}
	}
	projected, err := projectBusIdentification(original, semdriver.ViewInputs{"limit": 1})
	if err != nil {
		t.Fatal(err)
	}
	var result busIdentificationEvidence
	if err := json.Unmarshal(projected, &result); err != nil {
		t.Fatal(err)
	}
	if result.Count != 3 || len(result.Items) != 1 || result.Items[0].Address != 16 || result.Items[0].Sequence != 3 || string(original) != retained {
		t.Fatalf("latest sequence selection changed the retained record or ordering: %s", projected)
	}
}

func TestFactoryBusQueryPreservesSyntheticRetainedEvidence(t *testing.T) {
	cfg := engine.DefaultConfig()
	cfg.TransportConfig.Protocol = engine.TransportENS
	cfg.BroadcastListen = true
	cfg.ObserveFirstRecentMessageCapacity = 8
	cfg.ObserveFirstPeriodicityCapacity = 4
	store := engine.NewBusObservabilityStore(cfg)
	at := *store.Snapshot().Summary.LastUpdatedAt
	evidenceAt := time.Unix(100, 123).UTC()
	evidence := engine.NewIdentificationEvidenceStore(func() time.Time { return evidenceAt })
	registry := busQueryRegistry(t, "bus", owner.Config{SemanticStateInterval: 7 * time.Minute}, owner.Substrate{Observability: store, IdentificationEvidence: evidence})
	for _, state := range []string{"empty", "populated", "partial_unavailable"} {
		t.Run(state, func(t *testing.T) {
			switch state {
			case "populated":
				fillBusQueryFixture(t, store, evidence, at, &evidenceAt)
			case "partial_unavailable":
				store.OnPassiveClassifiedEvent(engine.PassiveClassifiedEvent{
					Kind: engine.PassiveClassifiedEventDiscontinuity, DiscontinuityReason: engine.PassiveDiscontinuityDisconnected,
					ObservedAt: at.Add(2 * time.Second),
				})
				if err := evidence.OnBusEvent(protocol.BusEvent{
					Kind: protocol.BusEventAttemptComplete, HasRequest: true,
					Request: protocol.Frame{Source: 0x71, Target: 31, Primary: 7, Secondary: 4},
				}); err != nil {
					t.Fatal(err)
				}
			}
			checkBusQueryFixture(t, registry, state, at, evidence.Snapshot().SessionID)
		})
	}
}

func TestFactoryBusQueryServesRetainedStartupAndAdmission(t *testing.T) {
	cfg := engine.DefaultConfig()
	cfg.TransportConfig.Protocol = engine.TransportENS
	store := engine.NewBusObservabilityStore(cfg)
	built, registry := startBusQueryInstance(t, owner.Substrate{Observability: store}, nil)
	factory, id := built.factory, built.key

	state := built.acquired.RetainedView().(interface {
		SetNoSupportedHeatSourcePath(bool) bool
		SetDHWFromCache(*output.DhwStatus)
		SetDHW(*output.DhwStatus)
		StartupUpdatedAt() time.Time
	})
	state.SetDHWFromCache(&output.DhwStatus{})
	state.SetDHW(&output.DhwStatus{})
	state.SetDHW(&output.DhwStatus{})
	state.SetNoSupportedHeatSourcePath(true)
	wantStartup := &busObservabilityStartup{
		Phase: "LIVE_READY", Reason: testBusValue("no_supported_heat_source_path"),
		CacheEpoch: "1", LiveEpoch: "2", LastUpdatedAt: testBusValue(state.StartupUpdatedAt().UTC().Format(time.RFC3339Nano)),
	}
	wantAdmission := &busAdmission{SourceSelection: &busAdmissionSourceSelection{
		State: "active", Reason: testBusValue("explicit_validate_only"), Outcome: testBusValue("not_started"),
		SelectedSource: testBusValue(127), LastSuccessfulSource: testBusValue(127), CompanionTarget: testBusValue(8),
	}}
	summary := readBusQuery[busSummary](t, registry, "bus_summary", nil)
	messages := readBusQuery[busMessagesList](t, registry, "bus_messages", semdriver.ViewInputs{"limit": 1})
	periodicity := readBusQuery[busPeriodicityList](t, registry, "bus_periodicity", nil)
	for root, status := range map[string]*busObservabilityStatus{
		"bus_summary": summary.Status, "bus_messages": messages.Status, "bus_periodicity": periodicity.Status,
	} {
		if status == nil || !reflect.DeepEqual(status.Startup, wantStartup) || !reflect.DeepEqual(status.BusAdmission, wantAdmission) {
			t.Fatalf("%s startup/admission differs: %s", root, busQueryJSON(status))
		}
		if status.PublisherCadenceSec != 60 || status.PublisherCadenceSource != "config.semantic_state_interval" {
			t.Fatalf("%s default cadence differs: %v %s", root, status.PublisherCadenceSec, status.PublisherCadenceSource)
		}
	}

	if err := factory.Admit(id, 119, 124); err != nil {
		t.Fatal(err)
	}
	summary = readBusQuery[busSummary](t, registry, "bus_summary", nil)
	if summary.Status.BusAdmission != nil || !reflect.DeepEqual(summary.Status.Startup, wantStartup) {
		t.Fatalf("host rebind should clear the obsolete native selection and retain startup: %s", busQueryJSON(summary.Status))
	}

	built.FenceWithdrawal()
	summary = readBusQuery[busSummary](t, registry, "bus_summary", nil)
	if summary.Status.BusAdmission != nil || !reflect.DeepEqual(summary.Status.Startup, wantStartup) {
		t.Fatalf("withdrawal should clear admission and retain startup: %s", busQueryJSON(summary.Status))
	}
	if err := factory.Admit(id, 119, 124); err != nil {
		t.Fatal(err)
	}
	summary = readBusQuery[busSummary](t, registry, "bus_summary", nil)
	if summary.Status.BusAdmission != nil {
		t.Fatalf("host rebind restored an obsolete native selection: %s", busQueryJSON(summary.Status.BusAdmission))
	}
	t.Log("three status-bearing roots retain populated startup and admission, report default cadence and clear admission on host rebind and withdrawal")
}

func TestFactoryBusQueryReadsSharedStatusMembers(t *testing.T) {
	cfg := engine.DefaultConfig()
	cfg.TransportConfig.Protocol = engine.TransportENS
	store := engine.NewBusObservabilityStore(cfg)
	registered := busQueryRegistry(t, "bus", owner.Config{SemanticStateInterval: 7 * time.Minute}, owner.Substrate{Observability: store})
	for local, want := range map[semdriver.MemberID]string{
		"bus_observability_startup.phase":                `"BOOT_INIT"`,
		"bus_observability_status.publisher_cadence_sec": `420`,
	} {
		key := semdriver.MemberKey{Namespace: "ebusreg", Instance: registered.instance, Node: semdriver.NodeID(registered.root.ID), Local: local}
		read := registered.members[key]
		if read == nil {
			t.Errorf("missing reader %s", local)
			continue
		}
		if got, err := read(context.Background()); string(got) != want || err != nil {
			t.Errorf("%s read = %s, %v; want %s", local, got, err, want)
		}
	}
}

func TestFactoryBusQueryReadsInjectedStores(t *testing.T) {
	cfg := engine.DefaultConfig()
	cfg.TransportConfig.Protocol = engine.TransportENS
	cfg.BroadcastListen = true
	cfg.ObserveFirstRecentMessageCapacity = 8
	cfg.ObserveFirstPeriodicityCapacity = 4
	store := engine.NewBusObservabilityStore(cfg)
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	at := *store.Snapshot().Summary.LastUpdatedAt
	evidenceAt := time.Unix(100, 123).UTC()
	evidence := engine.NewIdentificationEvidenceStore(func() time.Time { return evidenceAt })
	built, registry := startBusQueryInstance(t, owner.Substrate{Observability: store, IdentificationEvidence: evidence},
		func(factory *Factory, id semdriver.InstanceKey) error { return factory.AwaitAdmission(id) })
	fillBusQueryFixture(t, store, evidence, at, &evidenceAt)
	summary := readBusQuery[busSummary](t, registry, "bus_summary", nil)
	if summary.Status == nil || summary.Status.Startup == nil || summary.Status.BusAdmission != nil {
		t.Fatalf("injected store status = %s", busQueryJSON(summary.Status))
	}
	if err := built.factory.Admit(built.key, 119, 124); err != nil {
		t.Fatal(err)
	}
	summary = readBusQuery[busSummary](t, registry, "bus_summary", nil)
	if summary.Status.BusAdmission != nil {
		t.Fatalf("unexpected driver selection for host admission: %s", busQueryJSON(summary.Status.BusAdmission))
	}
	session := evidence.Snapshot().SessionID
	messages, series, exchanges := wantBusQueryItems(at, session)
	checkBusQueryLists(t, registry, semdriver.ViewInputs{"limit": 1}, summary, messages, series, exchanges, session)
	t.Log("four namespace roots read the injected stores, with admission remaining host-owned")
}

func TestFactoryBusQueryRejectsReadsWithoutStores(t *testing.T) {
	raw := newSimulatedTransport()
	t.Cleanup(func() { _ = raw.Close() })
	bus := protocol.NewBus(raw, protocol.BusConfig{}, 1)
	devices := registry.NewDeviceRegistry(nil)
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{Registry: devices, Bus: bus, Transport: raw}, nil
	})
	built := constructHeld(t, factory, planInstance(t, factory, "no-stores", 17, time.Second))
	session := newIndexedSession(built.key)
	startSteppedPassFixture(t, built, session)
	registered := session.registry.(*indexedRegistry)

	for _, local := range []semdriver.MemberID{
		"query.bus_summary", "query.bus_messages", "query.bus_periodicity", "query.bus_identification_evidence",
		"bus_observability_startup.phase", "bus_identification_evidence.count",
	} {
		key := semdriver.MemberKey{Namespace: "ebusreg", Instance: built.key, Node: semdriver.NodeID(registered.root.ID), Local: local}
		read := registered.members[key]
		if read == nil {
			t.Fatalf("missing reader %s", local)
		}
		if value, err := read(context.Background()); value != nil || err == nil || err.Error() != "no retained record for "+string(local) {
			t.Errorf("%s read = %s, %v; want no retained record", local, value, err)
		}
	}
	if got := readBusQuery[[]output.Zone](t, registered, "zones", nil); len(got) != 0 {
		t.Fatalf("zones = %v, want the empty retained zones view", got)
	}
	if !built.running() || raw.Writes() != 0 {
		t.Fatalf("running = %t, writes = %d; want a running instance with no transport writes", built.running(), raw.Writes())
	}
	t.Log("all four bus roots and two nested readers report unavailable data without transport writes")
}

func startBusQueryInstance(t *testing.T, substrate owner.Substrate, setup func(*Factory, semdriver.InstanceKey) error) (*instance, *indexedRegistry) {
	t.Helper()
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return substrate, nil
	})
	plans, err := factory.Plan(semdriver.Config{
		Instance: "bus", Enabled: true,
		Transport: json.RawMessage(`{"protocol":"ens","companion_target":8}`),
		Options:   json.RawMessage(`{"startup_source_override":127}`),
	})
	if err != nil || len(plans) != 1 {
		t.Fatalf("plan instance: %v, %v", plans, err)
	}
	built := constructHeld(t, factory, plans[0])
	if setup != nil {
		if err := setup(factory, built.key); err != nil {
			t.Fatal(err)
		}
	}
	session := newIndexedSession(built.key)
	startSteppedPassFixture(t, built, session)
	return built, session.registry.(*indexedRegistry)
}

func testBusValue[T any](value T) *T {
	return &value
}

func TestBusQueryAdmissionSeparatesPendingAndFailedCandidates(t *testing.T) {
	tests := []struct {
		state, reason, outcome, probe string
		source, companion             byte
		selected, failed              *int
	}{
		{"pending", "active_probe_pending", "not_started", "active_probe_pending", 127, 8, testBusValue(127), nil},
		{"pending", "active_probe_pending", "not_started", "active_probe_pending", 0, 5, testBusValue(0), nil},
		{"degraded", "active_probe_failed", "operator_action_required", "active_probe_failed", 119, 124, nil, testBusValue(119)},
		{"degraded", "active_probe_failed", "operator_action_required", "active_probe_failed", 0, 5, nil, testBusValue(0)},
		{"degraded", "source_selection_failed", "operator_action_required", "", 0, 0, nil, nil},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%s/%02x", tt.reason, tt.source), func(t *testing.T) {
			built := &instance{cancel: func() {}}
			built.retainAdmissionTransition(nil, tt.state, StartupSourceSelection{Source: tt.source, Companion: tt.companion}, tt.reason)
			source := busViewSource{admission: built.busAdmissionSnapshot}
			want := &busAdmissionSourceSelection{
				State: tt.state, Reason: testBusValue(tt.reason), Outcome: testBusValue(tt.outcome),
				SelectedSource: tt.selected, FailedSource: tt.failed,
			}
			if tt.companion != 0 {
				want.CompanionTarget = testBusValue(int(tt.companion))
			}
			if tt.probe != "" {
				want.ActiveProbe = &busAdmissionActiveProbe{Target: want.CompanionTarget, Status: testBusValue(tt.probe)}
			}
			if got := source.admissionStatus(); !reflect.DeepEqual(got, &busAdmission{SourceSelection: want}) {
				t.Fatalf("admission = %s, want %s", busQueryJSON(got), busQueryJSON(want))
			}
		})
	}
}

func TestBusQueryAdmissionReportsOnlyObservedProbeResults(t *testing.T) {
	for _, tt := range []struct {
		method  StartupSourceMethod
		source  byte
		outcome string
	}{
		{StartupSourceWarmup, 0, "active_probe_passed"},
		{StartupSourceExplicitValidateOnly, 127, "not_started"},
		{StartupSourceEbusdTCPFallback, 240, "not_started"},
	} {
		t.Run(string(tt.method), func(t *testing.T) {
			acquired := owner.NewAcquisition(owner.Config{}, owner.Substrate{})
			built := &instance{acquired: acquired, cancel: func() {}}
			decision := StartupSourceSelection{Source: tt.source, Companion: 5, Method: tt.method}
			built.prepareStartupAdmission(acquired, startupSourceHooks{}, decision)
			reason := string(tt.method)
			var probe *busAdmissionActiveProbe
			if tt.method == StartupSourceWarmup {
				built.resolveStartupAdmission(decision, true)
				reason = "active_probe_passed"
				probe = &busAdmissionActiveProbe{Target: testBusValue(5), Status: testBusValue(reason)}
			}
			source := busViewSource{admission: built.busAdmissionSnapshot}
			want := &busAdmissionSourceSelection{
				State: "active", Reason: testBusValue(reason), Outcome: testBusValue(tt.outcome),
				SelectedSource: testBusValue(int(tt.source)), LastSuccessfulSource: testBusValue(int(tt.source)),
				CompanionTarget: testBusValue(5), ActiveProbe: probe,
			}
			if got := source.admissionStatus(); !reflect.DeepEqual(got, &busAdmission{SourceSelection: want}) {
				t.Fatalf("admission = %s, want %s", busQueryJSON(got), busQueryJSON(want))
			}
		})
	}
}

func fillBusQueryFixture(t *testing.T, store *engine.BusObservabilityStore, evidence *engine.IdentificationEvidenceStore, at time.Time, evidenceAt *time.Time) {
	t.Helper()
	for _, secondary := range []byte{4, 5} {
		for n := 1; n <= 2; n++ {
			observed := at.Add(time.Duration(n) * time.Second)
			store.OnPassiveClassifiedEvent(engine.PassiveClassifiedEvent{
				Kind: engine.PassiveClassifiedEventTransaction, FrameType: protocol.FrameTypeInitiatorTarget,
				ObservedAt: observed, HasRequest: true, HasResponse: true,
				Request:  protocol.Frame{Source: 0x10, Target: 0x08, Primary: 7, Secondary: secondary, Data: []byte{1}},
				Response: protocol.Frame{Source: 0x08, Target: 0x10, Data: []byte{2}},
				Timing: engine.PassiveTimingMarkers{RequestStart: observed.Add(-50 * time.Millisecond), RequestEnd: observed.Add(-25 * time.Millisecond),
					ResponseStart: observed.Add(-20 * time.Millisecond), ResponseEnd: observed.Add(-5 * time.Millisecond), Terminal: observed},
			})
		}
	}
	for _, target := range []byte{21, 8} {
		*evidenceAt = evidenceAt.Add(time.Second)
		if err := evidence.OnBusEvent(protocol.BusEvent{
			Kind: protocol.BusEventAttemptComplete, Outcome: protocol.BusOutcomeSuccess, HasRequest: true, HasResponse: true,
			Request:  protocol.Frame{Source: 0x71, Target: target, Primary: 7, Secondary: 4},
			Response: protocol.Frame{Data: []byte{1, 0}},
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func checkBusQueryFixture(t *testing.T, registry *indexedRegistry, state string, at time.Time, session string) {
	t.Helper()
	wantMessages := []busMessage{}
	wantSeries := []busPeriodicityEntry{}
	wantEvidence := []busIdentificationEvidenceItem{}
	if state != "empty" {
		wantMessages, wantSeries, wantEvidence = wantBusQueryItems(at, session)
	}
	summary := readBusQuery[busSummary](t, registry, "bus_summary", nil)
	if summary.Messages != (busBoundedListSummary{Count: len(wantMessages), Capacity: 8}) ||
		summary.Periodicity != (busBoundedListSummary{Count: len(wantSeries), Capacity: 4}) ||
		summary.Counters != (busObservabilityCounters{SeriesBudgetOverflowTotal: "0", PeriodicityBudgetOverflowTotal: "0"}) ||
		summary.ReconstructorInvalidSrcClassSkippedTotal != "0" || summary.ReconstructorPrefixResyncSkippedTotal != "0" {
		t.Fatalf("summary bounds or counters differ: %+v", summary)
	}
	if summary.LastUpdatedAt == nil || (state != "empty" && *summary.LastUpdatedAt != at.Add(2*time.Second).UTC().Format(time.RFC3339Nano)) {
		t.Fatalf("summary lost the observation timestamp: %+v", summary.LastUpdatedAt)
	}
	status := summary.Status
	if status == nil || !status.Capability.ActiveSupported || status.PublisherCadenceSec != 420 ||
		status.PublisherCadenceSource != "config.semantic_state_interval" {
		t.Fatalf("unexpected summary status: %+v", status)
	}
	if state == "partial_unavailable" && (status.Capability.PassiveAvailable || status.Capability.PassiveState != "unavailable" ||
		status.Capability.PassiveReason == nil || *status.Capability.PassiveReason != "socket_loss") {
		t.Fatalf("disconnect status differs: %+v", status.Capability)
	}
	for _, args := range []semdriver.ViewInputs{nil, {"limit": 1}, {"limit": 10}} {
		checkBusQueryLists(t, registry, args, summary, wantMessages, wantSeries, wantEvidence, session)
	}
	t.Logf("retained counts %d/%d/%d with omitted limit, 1 and 10", len(wantMessages), len(wantSeries), len(wantEvidence))
}

func wantBusQueryItems(at time.Time, session string) ([]busMessage, []busPeriodicityEntry, []busIdentificationEvidenceItem) {
	first := at.Add(time.Second).UTC().Format(time.RFC3339Nano)
	last := at.Add(2 * time.Second).UTC().Format(time.RFC3339Nano)
	interval := "1s"
	messages := make([]busMessage, 0, 4)
	series := make([]busPeriodicityEntry, 0, 2)
	for _, secondary := range []int{4, 5} {
		family := fmt.Sprintf("070%d", secondary)
		for _, stamp := range []*string{&first, &last} {
			messages = append(messages, busMessage{Family: family, FrameType: "initiator_target", ObservedAt: stamp, Outcome: "success",
				RequestLen: 7, ResponseLen: 3, Scope: "passive", SourceAddress: 16, TargetAddress: 8})
		}
		series = append(series, busPeriodicityEntry{SourceBucket: "0x10", TargetBucket: "0x08", Primary: 7, Secondary: secondary,
			Family: family, State: "warming_up", LastSeen: &last, SampleCount: 1,
			LastInterval: &interval, MeanInterval: &interval, MinInterval: &interval, MaxInterval: &interval})
	}
	evidence := []busIdentificationEvidenceItem{
		{Address: 8, Sequence: 2, SessionID: session, CapturedAt: "1970-01-01T00:01:42.000000123Z", RequestHex: "7108070400", ResponseHex: "020100"},
		{Address: 21, Sequence: 1, SessionID: session, CapturedAt: "1970-01-01T00:01:41.000000123Z", RequestHex: "7115070400", ResponseHex: "020100"},
	}
	return messages, series, evidence
}

func checkBusQueryLists(t *testing.T, registry *indexedRegistry, args semdriver.ViewInputs, summary busSummary, messages []busMessage, series []busPeriodicityEntry, evidence []busIdentificationEvidenceItem, session string) {
	t.Helper()
	gotMessages := readBusQuery[busMessagesList](t, registry, "bus_messages", args)
	gotSeries := readBusQuery[busPeriodicityList](t, registry, "bus_periodicity", args)
	gotEvidence := readBusQuery[busIdentificationEvidence](t, registry, "bus_identification_evidence", args)
	if gotMessages.Count != len(messages) || gotSeries.Count != len(series) || gotEvidence.Count != len(evidence) ||
		gotMessages.Capacity != 8 || gotSeries.Capacity != 4 {
		t.Fatalf("retained counts or capacity changed with inputs %v: %d/%d, %d/%d, %d", args,
			gotMessages.Count, gotMessages.Capacity, gotSeries.Count, gotSeries.Capacity, gotEvidence.Count)
	}
	for _, status := range []*busObservabilityStatus{gotMessages.Status, gotSeries.Status} {
		if status != nil && summary.Status != nil {
			status.Warmup.ElapsedSeconds = summary.Status.Warmup.ElapsedSeconds
		}
		if !reflect.DeepEqual(status, summary.Status) {
			t.Fatalf("list status differs from summary: %+v / %+v", status, summary.Status)
		}
	}
	if args["limit"] == 1 && len(messages) != 0 {
		messages, series, evidence = messages[3:], series[1:], evidence[:1]
	}
	if !reflect.DeepEqual(gotMessages.Items, messages) || !reflect.DeepEqual(gotSeries.Items, series) || !reflect.DeepEqual(gotEvidence.Items, evidence) {
		t.Fatalf("items differ with inputs %v: messages %s, series %s, evidence %s", args,
			busQueryJSON(gotMessages.Items), busQueryJSON(gotSeries.Items), busQueryJSON(gotEvidence.Items))
	}
	const notice = "Raw bytes of the directed 07 04 identification exchange as seen by the gateway bus observer. " +
		"request_hex is QQ ZZ PB SB NN [data]; response_hex is NN [data]; CRC and ACK bytes are not retained. " +
		"Nothing is decoded, normalised or qualified."
	if gotEvidence.SessionID != session || gotEvidence.Decoded || gotEvidence.EvidenceClass != "raw" ||
		gotEvidence.Qualification != "none" || gotEvidence.Notice != notice {
		t.Fatalf("identification meaning or session differs: %+v", gotEvidence)
	}
}

func readBusQuery[T any](t *testing.T, registry *indexedRegistry, name string, args semdriver.ViewInputs) T {
	t.Helper()
	for _, field := range registry.view.Records[0].Fields {
		if field.Name != name {
			continue
		}
		retained, err := registry.members[field.Member](context.Background())
		if err == nil && field.Project != nil {
			retained, err = field.Project(retained, args)
		}
		if err != nil {
			t.Fatal(err)
		}
		var value T
		if err := json.Unmarshal(retained, &value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	t.Fatalf("missing bus root field %s", name)
	panic("unreachable")
}

func busQueryJSON(value any) []byte {
	encoded, _ := json.Marshal(value)
	return encoded
}
