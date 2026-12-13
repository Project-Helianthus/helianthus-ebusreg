package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type lentBusRequestKey struct{}

type lentBusRequestFixture struct {
	loads   atomic.Int32
	current atomic.Pointer[LentBusViewSnapshot]
}

func (f *lentBusRequestFixture) request() context.Context {
	load := sync.OnceValue(func() *LentBusViewSnapshot {
		f.loads.Add(1)
		return f.current.Load()
	})
	return context.WithValue(context.Background(), lentBusRequestKey{}, load)
}

func (f *lentBusRequestFixture) read(ctx context.Context) (*LentBusViewSnapshot, error) {
	load, ok := ctx.Value(lentBusRequestKey{}).(func() *LentBusViewSnapshot)
	if !ok {
		return f.current.Load(), nil
	}
	return load(), nil
}

func lentBusFixtureSnapshot(t *testing.T, document string) *LentBusViewSnapshot {
	t.Helper()
	source := []byte(document)
	snapshot, err := NewLentBusViewSnapshot(source)
	if err != nil {
		t.Fatal(err)
	}
	clear(source)
	return snapshot
}

func newLentBusFixture(t *testing.T) (*Factory, *simulatedTransport) {
	t.Helper()
	raw := newSimulatedTransport()
	t.Cleanup(func() { _ = raw.Close() })
	bus := protocol.NewBus(raw, protocol.BusConfig{}, 1)
	devices := registry.NewDeviceRegistry(nil)
	return NewLentFactory(func(context.Context) (any, any, any, any, func() int, func() string, error) {
		return devices, bus, raw, nil, nil, nil, nil
	}), raw
}

func startLentBusFixture(t *testing.T, factory *Factory, plan semdriver.InstancePlan) (*instance, *indexedRegistry) {
	t.Helper()
	built := constructHeld(t, factory, plan)
	if err := factory.AwaitAdmission(plan.Instance); err != nil {
		t.Fatal(err)
	}
	session := newIndexedSession(plan.Instance)
	startSteppedPassFixture(t, built, session)
	return built, session.registry.(*indexedRegistry)
}

func TestLentBusViewsShareHostRequestSnapshot(t *testing.T) {
	factory, raw := newLentBusFixture(t)
	host := &lentBusRequestFixture{}
	host.current.Store(lentBusFixtureSnapshot(t, lentBusFullDocument))
	plan := planInstance(t, factory, "first-bus", 17, time.Second)
	if err := factory.AttachLentBusView(plan.Instance, host.read); err != nil {
		t.Fatal(err)
	}
	_, registered := startLentBusFixture(t, factory, plan)
	checkLentBusRootShape(t, registered)
	request := host.request()
	hostSnapshot, err := host.read(request)
	if err != nil || hostSnapshot == nil {
		t.Fatalf("host snapshot: %v, %v", hostSnapshot, err)
	}

	summary := lentBusRead(t, registered, request, "query.bus_summary", nil)
	wantStatus := hostSnapshot.document.Summary.Status
	if !bytes.Contains(summary, []byte(`"reconstructor_prefix_resync_skipped_total":"9"`)) {
		t.Fatalf("summary lost the retained counter: %s", summary)
	}
	host.current.Store(lentBusFixtureSnapshot(t, `{"bus_summary":{"status":{"startup":{"cache_epoch":"33","live_epoch":"34"}}}}`))
	checkLentBusRequestLists(t, registered, request, wantStatus)
	checkLentBusStatusMembers(t, registered, request)
	summary[0] = '!'
	if again := lentBusRead(t, registered, request, "query.bus_summary", nil); !bytes.Contains(again, []byte(`"cache_epoch":"21"`)) {
		t.Fatalf("request lost its detached summary: %s", again)
	}
	if host.loads.Load() != 1 {
		t.Fatalf("shared request captured %d snapshots", host.loads.Load())
	}

	next := host.request()
	if got := lentBusRead(t, registered, next, "bus_observability_startup.cache_epoch", nil); string(got) != `"33"` {
		t.Fatalf("next request cache epoch: %s", got)
	}
	if got := lentBusRead(t, registered, next, "bus_observability_startup.live_epoch", nil); string(got) != `"34"` {
		t.Fatalf("next request live epoch: %s", got)
	}
	if got := lentBusRead(t, registered, next, "bus_observability_status.publisher_cadence_sec", nil); string(got) != "0" {
		t.Fatalf("missing cadence: %s", got)
	}
	if got := lentBusRead(t, registered, next, "bus_observability_status.publisher_cadence_source", nil); string(got) != `""` {
		t.Fatalf("missing cadence source: %s", got)
	}
	for _, local := range []semdriver.MemberID{"query.bus_messages", "query.bus_periodicity", "query.bus_identification_evidence", "bus_admission_source_selection.state"} {
		checkLentBusAbsent(t, registered, next, local)
	}
	if host.loads.Load() != 2 || raw.Writes() != 0 || len(registered.methods) != 0 {
		t.Fatalf("snapshots = %d, transport writes = %d, methods = %d", host.loads.Load(), raw.Writes(), len(registered.methods))
	}
}

func checkLentBusRootShape(t *testing.T, registered *indexedRegistry) {
	t.Helper()
	legacy := legacyBusQuerySchema(t)
	want := map[string]bool{
		"bus_summary": true, "bus_messages": true, "bus_periodicity": true, "bus_identification_evidence": true,
	}
	for _, field := range registered.view.Records[0].Fields {
		if !want[field.Name] {
			continue
		}
		baseline := legacy["query"][field.Name]
		shape, _ := baseline.Type.viewType(legacy)
		if shape != field.Type {
			t.Errorf("%s type = %+v, want %+v", field.Name, field.Type, shape)
		}
		checkBusQueryArguments(t, field, baseline.Args)
		delete(want, field.Name)
	}
	if len(want) != 0 {
		t.Errorf("missing lent bus roots: %v", want)
	}
}

func checkLentBusRequestLists(t *testing.T, registered *indexedRegistry, request context.Context, wantStatus *busObservabilityStatus) {
	t.Helper()
	for _, limit := range []int32{0, 1, 10} {
		var inputs semdriver.ViewInputs
		if limit != 0 {
			inputs = semdriver.ViewInputs{"limit": limit}
		}
		messages := lentBusDecode[busMessagesList](t, registered, request, "query.bus_messages", inputs)
		periods := lentBusDecode[busPeriodicityList](t, registered, request, "query.bus_periodicity", inputs)
		evidence := lentBusDecode[busIdentificationEvidence](t, registered, request, "query.bus_identification_evidence", inputs)
		if messages.Count != 3 || messages.Capacity != 8 || periods.Count != 3 || periods.Capacity != 4 ||
			evidence.Count != 3 || evidence.SessionID != "synthetic" || evidence.EvidenceClass != "raw" ||
			evidence.Qualification != "none" || evidence.Decoded || evidence.Notice != "synthetic evidence" {
			t.Fatalf("limit %d changed list metadata: %+v %+v %+v", limit, messages, periods, evidence)
		}
		if !reflect.DeepEqual(messages.Status, wantStatus) || !reflect.DeepEqual(periods.Status, wantStatus) {
			t.Fatalf("limit %d changed shared status: %s %s", limit, busQueryJSON(messages.Status), busQueryJSON(periods.Status))
		}
		wantMessages, wantPeriods, wantSequences := []int{1, 2, 3}, []int{4, 5, 6}, []int{7, 9, 8}
		if limit == 1 {
			wantMessages, wantPeriods, wantSequences = []int{3}, []int{6}, []int{9}
		}
		if !reflect.DeepEqual(lentBusItemKeys(messages.Items, func(item busMessage) int { return item.TargetAddress }), wantMessages) ||
			!reflect.DeepEqual(lentBusItemKeys(periods.Items, func(item busPeriodicityEntry) int { return item.SampleCount }), wantPeriods) ||
			!reflect.DeepEqual(lentBusItemKeys(evidence.Items, func(item busIdentificationEvidenceItem) int { return item.Sequence }), wantSequences) {
			t.Fatalf("limit %d changed item selection: %+v %+v %+v", limit, messages.Items, periods.Items, evidence.Items)
		}
	}
	detached := lentBusRead(t, registered, request, "query.bus_identification_evidence", semdriver.ViewInputs{"limit": 1})
	clear(detached)
	evidence := lentBusDecode[busIdentificationEvidence](t, registered, request, "query.bus_identification_evidence", semdriver.ViewInputs{"limit": 1})
	if item := evidence.Items[0]; item.RequestHex != "0102" || item.ResponseHex != "03" || item.Address != 2 {
		t.Fatalf("detached projection changed retained evidence: %+v", item)
	}
}

func lentBusItemKeys[T any](items []T, key func(T) int) []int {
	keys := make([]int, len(items))
	for index, item := range items {
		keys[index] = key(item)
	}
	return keys
}

func checkLentBusStatusMembers(t *testing.T, registered *indexedRegistry, request context.Context) {
	t.Helper()
	for local, want := range map[semdriver.MemberID]string{
		"bus_observability_startup.cache_epoch":             `"21"`,
		"bus_observability_startup.live_epoch":              `"22"`,
		"bus_observability_startup.phase":                   `"LIVE_READY"`,
		"bus_observability_status.publisher_cadence_sec":    "12.5",
		"bus_observability_status.publisher_cadence_source": `"host.config"`,
		"bus_admission_source_selection.state":              `"stable"`,
		"bus_admission_source_selection.selected_source":    "0",
		"bus_admission_source_selection.failed_source":      "12",
		"bus_admission_active_probe.opcode":                 `"synthetic"`,
		"bus_admission_rejected_candidate.reason":           `"occupied"`,
	} {
		if got := lentBusRead(t, registered, request, local, nil); string(got) != want {
			t.Errorf("%s = %s, want %s", local, got, want)
		}
	}
}

func TestLentBusViewsRemainScopedAcrossWithdrawalAndRestart(t *testing.T) {
	factory, raw := newLentBusFixture(t)
	left := &lentBusRequestFixture{}
	left.current.Store(lentBusFixtureSnapshot(t, lentBusFullDocument))
	right := lentBusFixtureSnapshot(t, `{"bus_summary":{"status":{"startup":{"cache_epoch":"45","live_epoch":"46"}}}}`)
	leftPlan := planInstance(t, factory, "left-bus", 17, time.Second)
	rightPlan := planInstance(t, factory, "right-bus", 17, time.Second)
	rightProvider := func(context.Context) (*LentBusViewSnapshot, error) { return right, nil }
	if err := factory.AttachLentBusView(leftPlan.Instance, left.read); err != nil {
		t.Fatal(err)
	}
	if err := factory.AttachLentBusView(rightPlan.Instance, rightProvider); err != nil {
		t.Fatal(err)
	}
	built, first := startLentBusFixture(t, factory, leftPlan)
	_, second := startLentBusFixture(t, factory, rightPlan)
	key := semdriver.MemberKey{Namespace: "ebusreg", Instance: first.instance, Node: semdriver.NodeID(first.root.ID), Local: "query.bus_summary"}
	checkBusQueryScope(t, key, first, second)
	if err := factory.AttachLentBusView(leftPlan.Instance, rightProvider); err == nil {
		t.Fatal("late attachment changed a running instance")
	}
	request := left.request()
	checkLentBusStatusMembers(t, first, request)
	if err := factory.Withdraw(leftPlan.Instance); err != nil {
		t.Fatal(err)
	}
	left.current.Store(lentBusFixtureSnapshot(t, `{"bus_summary":{"status":{"startup":{"cache_epoch":"50","live_epoch":"51"}}}}`))
	checkLentBusStatusMembers(t, first, request)
	checkLentBusAbsent(t, first, left.request(), "bus_admission_source_selection.state")
	if got := lentBusRead(t, second, request, "bus_observability_startup.cache_epoch", nil); string(got) != `"45"` {
		t.Fatalf("second instance used the first instance's snapshot: %s", got)
	}

	if report := built.Stop(context.Background()); !report.Confirmed || report.Err != nil {
		t.Fatalf("stop: %+v", report)
	}
	_, restarted := startLentBusFixture(t, factory, leftPlan)
	checkLentBusAbsent(t, first, request, "query.bus_summary")
	if got := lentBusRead(t, restarted, left.request(), "bus_observability_startup.live_epoch", nil); string(got) != `"51"` {
		t.Fatalf("restarted instance did not read the new snapshot: %s", got)
	}
	if raw.closed() || raw.Writes() != 0 {
		t.Fatal("driver used or closed the lent transport")
	}
}

func TestLentBusViewsPropagateProviderErrorsAndAcceptEmptyLists(t *testing.T) {
	factory, _ := newLentBusFixture(t)
	plan := planInstance(t, factory, "partial-bus", 17, time.Second)
	wantErr := errors.New("retained snapshot failed")
	host := &lentBusRequestFixture{}
	if err := factory.AttachLentBusView(plan.Instance, func(ctx context.Context) (*LentBusViewSnapshot, error) {
		if err := ctx.Err(); err != nil {
			return nil, wantErr
		}
		return host.read(ctx)
	}); err != nil {
		t.Fatal(err)
	}
	_, registered := startLentBusFixture(t, factory, plan)
	checkLentBusAbsent(t, registered, host.request(), "query.bus_summary")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	read := lentBusNativeReader(t, registered, "query.bus_summary")
	if value, err := read(ctx); value != nil || !errors.Is(err, wantErr) {
		t.Fatalf("provider error = %s, %v", value, err)
	}
	host.current.Store(lentBusFixtureSnapshot(t, `{"bus_identification_evidence":{"evidence_class":"raw"}}`))
	got := lentBusDecode[busIdentificationEvidence](t, registered, host.request(), "query.bus_identification_evidence", semdriver.ViewInputs{"limit": 1})
	if got.Items == nil || len(got.Items) != 0 || got.Count != 0 {
		t.Fatalf("empty identification list: %+v", got)
	}
}

func lentBusNativeReader(t *testing.T, registered *indexedRegistry, local semdriver.MemberID) semdriver.NativeReader {
	t.Helper()
	key := semdriver.MemberKey{Namespace: "ebusreg", Instance: registered.instance, Node: semdriver.NodeID(registered.root.ID), Local: local}
	read := registered.members[key]
	if read == nil {
		t.Fatalf("missing native member %v", key)
	}
	return read
}

func checkLentBusAbsent(t *testing.T, registered *indexedRegistry, ctx context.Context, local semdriver.MemberID) {
	t.Helper()
	if got, err := lentBusNativeReader(t, registered, local)(ctx); got != nil || err == nil || err.Error() != "no retained record for "+string(local) {
		t.Fatalf("%s = %s, %v; want no retained record", local, got, err)
	}
}

func lentBusRead(t *testing.T, registered *indexedRegistry, ctx context.Context, local semdriver.MemberID, inputs semdriver.ViewInputs) []byte {
	t.Helper()
	retained, err := lentBusNativeReader(t, registered, local)(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if inputs != nil {
		for _, field := range registered.view.Records[0].Fields {
			if field.Member.Local == local {
				result, err := field.Project(retained, inputs)
				if err != nil {
					t.Fatal(err)
				}
				return result
			}
		}
		t.Fatalf("missing projector for %s", local)
	}
	return retained
}

func lentBusDecode[T any](t *testing.T, registered *indexedRegistry, ctx context.Context, local semdriver.MemberID, inputs semdriver.ViewInputs) T {
	t.Helper()
	var value T
	if err := json.Unmarshal(lentBusRead(t, registered, ctx, local, inputs), &value); err != nil {
		t.Fatal(err)
	}
	return value
}

const lentBusFullDocument = `{
  "bus_summary": {
    "messages":{"count":3,"capacity":8}, "periodicity":{"count":3,"capacity":4},
    "counters":{"series_budget_overflow_total":"5","periodicity_budget_overflow_total":"6"},
    "reconstructor_invalid_src_class_skipped_total":"8","reconstructor_prefix_resync_skipped_total":"9",
    "status":{
      "transport_class":"synthetic", "publisher_cadence_sec":12.5, "publisher_cadence_source":"host.config",
      "startup":{"phase":"LIVE_READY","cache_epoch":"21","live_epoch":"22","reason":"synthetic"},
      "bus_admission":{"source_selection":{"state":"stable","mode":"synthetic","outcome":"retained",
        "selected_source":0,"failed_source":12,"companion_target":7,"last_successful_source":6,
        "retryable":true,"automatic_retry_scheduled":true,"next_action":"synthetic",
        "active_probe":{"target":7,"opcode":"synthetic","status":"finished"},
        "rejected_candidates":[{"source":12,"reason":"occupied","occupancy_state":"present","evidence_provenance":"retained"}]}}
    }
  },
  "bus_messages":{"count":3,"capacity":8,"items":[{"target_address":1},{"target_address":2},{"target_address":3}]},
  "bus_periodicity":{"count":3,"capacity":4,"items":[{"sample_count":4},{"sample_count":5},{"sample_count":6}]},
  "bus_identification_evidence":{"count":3,"session_id":"synthetic","evidence_class":"raw","qualification":"none",
    "notice":"synthetic evidence","items":[
      {"address":1,"sequence":7},{"address":2,"sequence":9,"request_hex":"0102","response_hex":"03"},{"address":3,"sequence":8}]}
}`

func TestLentBusViewsReadOutsideCaptureStayLiveUntilRunEnds(t *testing.T) {
	factory, _ := newLentBusFixture(t)
	var calls atomic.Int32
	snapshots := []*LentBusViewSnapshot{
		lentBusFixtureSnapshot(t, `{"bus_summary":{"status":{"startup":{"cache_epoch":"1"}}}}`),
		lentBusFixtureSnapshot(t, `{"bus_summary":{"status":{"startup":{"cache_epoch":"2"}}}}`),
	}
	plan := planInstance(t, factory, "live-bus", 17, time.Second)
	if err := factory.AttachLentBusView(plan.Instance, func(context.Context) (*LentBusViewSnapshot, error) {
		return snapshots[calls.Add(1)-1], nil
	}); err != nil {
		t.Fatal(err)
	}
	built, registered := startLentBusFixture(t, factory, plan)
	for _, want := range []string{`"1"`, `"2"`} {
		if got := lentBusRead(t, registered, context.Background(), "bus_observability_startup.cache_epoch", nil); string(got) != want {
			t.Fatalf("explicit read = %s, want %s", got, want)
		}
	}
	if report := built.Stop(context.Background()); !report.Confirmed || report.Err != nil {
		t.Fatalf("stop: %+v", report)
	}
	checkLentBusAbsent(t, registered, context.Background(), "bus_observability_startup.cache_epoch")
	if calls.Load() != 2 {
		t.Fatalf("provider evaluated %d times, want 2", calls.Load())
	}
}
