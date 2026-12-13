package driver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/tree"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/graph"
)

// lentBusCaptureSource counts provider evaluations and returns a snapshot that
// names the evaluation that produced it.
type lentBusCaptureSource struct {
	t     *testing.T
	calls atomic.Int32
	fail  atomic.Pointer[error]
	empty atomic.Bool
}

func (s *lentBusCaptureSource) read(ctx context.Context) (*LentBusViewSnapshot, error) {
	call := s.calls.Add(1)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if failure := s.fail.Load(); failure != nil {
		return nil, *failure
	}
	if s.empty.Load() {
		return nil, nil
	}
	return lentBusFixtureSnapshot(s.t, fmt.Sprintf(lentBusCaptureDocument, call, call)), nil
}

const lentBusCaptureDocument = `{
  "bus_summary":{"messages":{"count":3,"capacity":8},"periodicity":{"count":3,"capacity":4},
    "status":{"startup":{"phase":"LIVE_READY","cache_epoch":"%d","live_epoch":"%d"},
      "bus_admission":{"source_selection":{"state":"stable","selected_source":0}}}},
  "bus_messages":{"count":3,"capacity":8,"items":[{"target_address":1}]},
  "bus_periodicity":{"count":3,"capacity":4,"items":[{"sample_count":4}]},
  "bus_identification_evidence":{"count":1,"session_id":"synthetic","items":[{"address":2,"sequence":9}]}
}`

type lentBusTreeRead struct {
	local  string
	result string
	err    error
}

// lentBusTreeRegistry binds one managed instance to a real semantic tree and
// records what each registered native member returned during reads.
type lentBusTreeRegistry struct {
	*tree.InstanceRegistry
	mu      sync.Mutex
	members map[string]semdriver.NativeReader
	reads   []lentBusTreeRead
}

func (r *lentBusTreeRegistry) ReadMember(node semdriver.NodeRef, spec semdriver.MemberSpec, read semdriver.NativeReader) error {
	local := string(spec.Local)
	recording := func(ctx context.Context) ([]byte, error) {
		result, err := read(ctx)
		r.mu.Lock()
		r.reads = append(r.reads, lentBusTreeRead{local: local, result: string(result), err: err})
		r.mu.Unlock()
		return result, err
	}
	r.mu.Lock()
	r.members[local] = recording
	r.mu.Unlock()
	return r.InstanceRegistry.ReadMember(node, spec, recording)
}

func (r *lentBusTreeRegistry) take() []lentBusTreeRead {
	r.mu.Lock()
	defer r.mu.Unlock()
	reads := r.reads
	r.reads = nil
	return reads
}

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

type lentBusTreeHarness struct {
	t        *testing.T
	factory  *Factory
	tree     *tree.Tree
	life     *lentBusTreeLife
	reserved map[semdriver.InstanceKey]bool
}

func newLentBusTreeHarness(t *testing.T) *lentBusTreeHarness {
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
	raw := newSimulatedTransport()
	t.Cleanup(func() { _ = raw.Close() })
	bus := protocol.NewBus(raw, protocol.BusConfig{}, 1)
	devices := registry.NewDeviceRegistry(nil)
	factory := NewLentFactory(func(context.Context) (any, any, any, any, func() int, func() string, error) {
		return devices, bus, raw, nil, nil, nil, nil
	})
	return &lentBusTreeHarness{t: t, factory: factory, tree: generic, life: life, reserved: make(map[semdriver.InstanceKey]bool)}
}

func (h *lentBusTreeHarness) plan(key string, source *lentBusCaptureSource) semdriver.InstancePlan {
	h.t.Helper()
	plan := planInstance(h.t, h.factory, key, 17, time.Second)
	if source != nil {
		if err := h.factory.AttachLentBusView(plan.Instance, source.read); err != nil {
			h.t.Fatal(err)
		}
	}
	return plan
}

func (h *lentBusTreeHarness) start(plan semdriver.InstancePlan, generation uint64) (*instance, *lentBusTreeRegistry) {
	h.t.Helper()
	if !h.reserved[plan.Instance] {
		if err := h.tree.Registry.Reserve(semdriver.Namespace{Owner: Kind, Key: "ebusreg"}, []semdriver.InstanceKey{plan.Instance}); err != nil {
			h.t.Fatal(err)
		}
		h.reserved[plan.Instance] = true
	}
	bound, err := h.tree.Registry.Bind("ebusreg", plan.Instance, generation)
	if err != nil {
		h.t.Fatal(err)
	}
	recorded := &lentBusTreeRegistry{InstanceRegistry: bound, members: make(map[string]semdriver.NativeReader)}
	built := constructHeld(h.t, h.factory, plan)
	if err := h.factory.AwaitAdmission(plan.Instance); err != nil {
		h.t.Fatal(err)
	}
	if err := built.Start(context.Background(), lentBusTreeSession{registry: recorded}); err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = built.Stop(context.Background()) })
	return built, recorded
}

func (h *lentBusTreeHarness) capture(parent context.Context) *tree.TreeCut {
	h.t.Helper()
	cut, err := h.tree.Capture(parent, tree.CutOptions{})
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = cut.Close() })
	return cut
}

func (r *lentBusTreeRegistry) ref(local string) tree.Ref {
	r.mu.Lock()
	defer r.mu.Unlock()
	path, err := tree.ParseNodePath("/" + string(r.Root().ID))
	if err != nil {
		panic(err)
	}
	segment, err := tree.NativeSegment("ebusreg", semdriver.MemberID(local))
	if err != nil {
		panic(err)
	}
	return tree.Ref((tree.Key{Node: path, Facet: tree.KeywordAttributes, Domain: tree.KeywordNative, Segment: segment}).String())
}

func (r *lentBusTreeRegistry) locals() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	names := make([]string, 0, len(r.members))
	for local := range r.members {
		names = append(names, local)
	}
	sort.Strings(names)
	return names
}

// busMembers returns the registered members that evaluate the lent provider,
// found by reading each one outside any capture and counting evaluations.
func (r *lentBusTreeRegistry) busMembers(t *testing.T, source *lentBusCaptureSource) []string {
	t.Helper()
	var bus []string
	for _, local := range r.locals() {
		before := source.calls.Load()
		_, _ = r.members[local](context.Background())
		switch source.calls.Load() - before {
		case 0:
		case 1:
			bus = append(bus, local)
		default:
			t.Fatalf("%s evaluated the provider more than once in one read", local)
		}
	}
	r.take()
	return bus
}

func lentBusOnly(reads []lentBusTreeRead, bus []string) []lentBusTreeRead {
	member := make(map[string]bool, len(bus))
	for _, local := range bus {
		member[local] = true
	}
	var kept []lentBusTreeRead
	for _, read := range reads {
		if member[read.local] {
			kept = append(kept, read)
		}
	}
	return kept
}

func lentBusReadLocals(reads []lentBusTreeRead) []string {
	locals := make([]string, len(reads))
	for index, read := range reads {
		locals[index] = read.local
	}
	sort.Strings(locals)
	return locals
}

func equalStrings(left, right []string) bool {
	return strings.Join(left, "\x00") == strings.Join(right, "\x00")
}

func TestLentBusCaptureEvaluatesProviderOncePerCapture(t *testing.T) {
	h := newLentBusTreeHarness(t)
	source := &lentBusCaptureSource{t: t}
	_, registered := h.start(h.plan("capture-bus", source), 1)

	bus := registered.busMembers(t, source)
	if len(bus) < 14 {
		t.Fatalf("registered production view exposes %d provider-backed members: %v", len(bus), bus)
	}
	for _, local := range []string{"query.bus_summary", "query.bus_messages", "query.bus_periodicity", "query.bus_identification_evidence", "bus_observability_startup.cache_epoch", "bus_admission_source_selection.state"} {
		if !strings.Contains(strings.Join(bus, " "), local) {
			t.Fatalf("%s is not provider-backed: %v", local, bus)
		}
	}
	if got := source.calls.Load(); int(got) != len(bus) {
		t.Fatalf("explicit reads evaluated the provider %d times for %d members", got, len(bus))
	}

	parent := context.Background()
	for capture := int32(1); capture <= 2; capture++ {
		before := source.calls.Load()
		cut := h.capture(parent)
		if got := source.calls.Load() - before; got != 1 {
			t.Fatalf("capture %d evaluated the provider %d times, want 1", capture, got)
		}
		epoch := strconv.Itoa(int(before) + 1)
		reads := lentBusOnly(registered.take(), bus)
		seen := make(map[string]bool)
		for _, read := range reads {
			if read.err != nil && !strings.HasPrefix(read.err.Error(), "ambiguous retained record for ") && !strings.HasPrefix(read.err.Error(), "no retained record for ") {
				t.Fatalf("capture %d: %s: %v", capture, read.local, read.err)
			}
			seen[read.local] = true
			switch read.local {
			case "query.bus_summary":
				if !strings.Contains(read.result, `"cache_epoch":"`+epoch+`"`) {
					t.Fatalf("capture %d summary did not use evaluation %s: %s", capture, epoch, read.result)
				}
			case "bus_observability_startup.cache_epoch", "bus_observability_startup.live_epoch":
				if read.result != `"`+epoch+`"` {
					t.Fatalf("capture %d %s = %s, want evaluation %s", capture, read.local, read.result, epoch)
				}
			}
		}
		for _, local := range bus {
			if !seen[local] {
				t.Fatalf("capture %d did not project %s", capture, local)
			}
		}

		before = source.calls.Load()
		for index, local := range []string{"query.bus_summary", "bus_observability_startup.cache_epoch", "query.bus_messages"} {
			value, err := cut.Read(parent, registered.ref(local), tree.ReadOptions{})
			if err != nil || value.Status == tree.StatusUnavailable {
				t.Fatalf("explicit read of %s: %+v, %v", local, value, err)
			}
			if got := source.calls.Load() - before; int(got) != index+1 {
				t.Fatalf("explicit read %d after capture left %d provider evaluations", index+1, got)
			}
		}
		registered.take()
	}
}

func TestLentBusCaptureSharesAbsentAndErrorResults(t *testing.T) {
	h := newLentBusTreeHarness(t)
	source := &lentBusCaptureSource{t: t}
	_, registered := h.start(h.plan("failing-bus", source), 1)
	bus := registered.busMembers(t, source)
	parent := context.Background()

	source.empty.Store(true)
	before := source.calls.Load()
	h.capture(parent)
	if got := source.calls.Load() - before; got != 1 {
		t.Fatalf("absent snapshot evaluated the provider %d times", got)
	}
	reads := lentBusOnly(registered.take(), bus)
	if !equalStrings(lentBusReadLocals(reads), bus) {
		t.Fatalf("absent capture projected %v, want %v", lentBusReadLocals(reads), bus)
	}
	for _, read := range reads {
		if read.err == nil || read.err.Error() != "no retained record for "+read.local {
			t.Fatalf("absent %s: %q, %v", read.local, read.result, read.err)
		}
	}

	failure := errors.New("retained snapshot failed")
	source.empty.Store(false)
	source.fail.Store(&failure)
	before = source.calls.Load()
	h.capture(parent)
	if got := source.calls.Load() - before; got != 1 {
		t.Fatalf("failing provider evaluated %d times in one capture", got)
	}
	reads = lentBusOnly(registered.take(), bus)
	if !equalStrings(lentBusReadLocals(reads), bus) {
		t.Fatalf("failing capture projected %v, want %v", lentBusReadLocals(reads), bus)
	}
	for _, read := range reads {
		if !errors.Is(read.err, failure) || read.result != "" {
			t.Fatalf("failing %s: %q, %v", read.local, read.result, read.err)
		}
	}

	source.fail.Store(nil)
	before = source.calls.Load()
	h.capture(parent)
	if got := source.calls.Load() - before; got != 1 {
		t.Fatalf("recovered provider evaluated %d times", got)
	}
	for _, read := range lentBusOnly(registered.take(), bus) {
		if read.local == "query.bus_summary" && read.err != nil {
			t.Fatalf("a failed capture was retained by the next one: %v", read.err)
		}
	}
}

func TestLentBusCaptureCancellationBeforeEvaluation(t *testing.T) {
	h := newLentBusTreeHarness(t)
	source := &lentBusCaptureSource{t: t}
	_, registered := h.start(h.plan("canceled-bus", source), 1)
	bus := registered.busMembers(t, source)

	parent, cancel := context.WithCancel(context.Background())
	cancel()
	before := source.calls.Load()
	cut, err := h.tree.Capture(parent, tree.CutOptions{})
	if err == nil {
		t.Cleanup(func() { _ = cut.Close() })
	}
	if got := source.calls.Load() - before; got != 0 {
		t.Fatalf("a canceled capture evaluated the provider %d times", got)
	}
	for _, read := range lentBusOnly(registered.take(), bus) {
		if read.err != nil && !errors.Is(read.err, context.Canceled) {
			t.Fatalf("canceled %s: %v", read.local, read.err)
		}
	}

	live, liveCancel := context.WithCancel(context.Background())
	liveCancel()
	for _, local := range bus {
		if _, err := registered.members[local](live); err == nil {
			t.Fatalf("explicit read of %s ignored a canceled context", local)
		}
	}
}

func TestLentBusCaptureIsolatedAcrossInstancesAndConcurrentCaptures(t *testing.T) {
	h := newLentBusTreeHarness(t)
	left := &lentBusCaptureSource{t: t}
	right := &lentBusCaptureSource{t: t}
	right.calls.Store(100)
	_, leftRegistry := h.start(h.plan("left-bus", left), 1)
	_, rightRegistry := h.start(h.plan("right-bus", right), 1)
	leftBus := leftRegistry.busMembers(t, left)
	rightBus := rightRegistry.busMembers(t, right)
	if !equalStrings(leftBus, rightBus) {
		t.Fatalf("instances registered different provider-backed members")
	}

	leftBefore, rightBefore := left.calls.Load(), right.calls.Load()
	h.capture(context.Background())
	if left.calls.Load()-leftBefore != 1 || right.calls.Load()-rightBefore != 1 {
		t.Fatalf("one capture evaluated left %d and right %d times", left.calls.Load()-leftBefore, right.calls.Load()-rightBefore)
	}
	for name, check := range map[string]struct {
		reads []lentBusTreeRead
		epoch string
	}{
		"left":  {lentBusOnly(leftRegistry.take(), leftBus), strconv.Itoa(int(leftBefore) + 1)},
		"right": {lentBusOnly(rightRegistry.take(), rightBus), strconv.Itoa(int(rightBefore) + 1)},
	} {
		if len(check.reads) != len(leftBus) {
			t.Fatalf("%s instance projected %d members, want %d", name, len(check.reads), len(leftBus))
		}
		for _, read := range check.reads {
			if read.local == "bus_observability_startup.cache_epoch" && read.result != `"`+check.epoch+`"` {
				t.Fatalf("%s instance read %s, want evaluation %s", name, read.result, check.epoch)
			}
		}
	}

	const captures = 6
	leftBefore, rightBefore = left.calls.Load(), right.calls.Load()
	var wait sync.WaitGroup
	for i := 0; i < captures; i++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			cut, err := h.tree.Capture(context.Background(), tree.CutOptions{})
			if err != nil {
				t.Error(err)
				return
			}
			_ = cut.Close()
		}()
	}
	wait.Wait()
	if got := left.calls.Load() - leftBefore; got != captures {
		t.Fatalf("%d concurrent captures evaluated left %d times", captures, got)
	}
	if got := right.calls.Load() - rightBefore; got != captures {
		t.Fatalf("%d concurrent captures evaluated right %d times", captures, got)
	}
}

func TestLentBusCaptureStopsAtWithdrawalAndRestartsWithOwnScope(t *testing.T) {
	h := newLentBusTreeHarness(t)
	source := &lentBusCaptureSource{t: t}
	plan := h.plan("restart-bus", source)
	built, first := h.start(plan, 1)
	bus := first.busMembers(t, source)

	if report := built.Stop(context.Background()); !report.Confirmed || report.Err != nil {
		t.Fatalf("stop: %+v", report)
	}
	before := source.calls.Load()
	for _, local := range bus {
		if _, err := first.members[local](context.Background()); err == nil {
			t.Fatalf("%s read after the run ended", local)
		}
	}
	if source.calls.Load() != before {
		t.Fatal("the provider was called after the run ended")
	}

	first.take()
	h.tree.Registry.Fence(tree.Fence{Instance: tree.InstanceRef{Driver: Kind, Instance: plan.Instance}, Generation: 1})
	h.life.generation.Store(2)
	_, second := h.start(plan, 2)
	before = source.calls.Load()
	h.capture(context.Background())
	if got := source.calls.Load() - before; got != 1 {
		t.Fatalf("restarted instance evaluated the provider %d times in one capture", got)
	}
	reads := lentBusOnly(second.take(), bus)
	if !equalStrings(lentBusReadLocals(reads), bus) {
		t.Fatalf("restarted capture projected %v, want %v", lentBusReadLocals(reads), bus)
	}
	for _, read := range reads {
		if read.local == "query.bus_summary" && !bytes.Contains([]byte(read.result), []byte(`"cache_epoch":"`+strconv.Itoa(int(before)+1)+`"`)) {
			t.Fatalf("restarted summary did not use the new evaluation: %s", read.result)
		}
	}
	if len(lentBusOnly(first.take(), bus)) != 0 {
		t.Fatal("the withdrawn registration was read by the new capture")
	}
}
