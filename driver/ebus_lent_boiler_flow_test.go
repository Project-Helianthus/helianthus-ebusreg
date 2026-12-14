package driver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestLentBoilerFlowFollowsAdmission(t *testing.T) {
	built, wire, clock := newLentBoilerFlowFixture(t)
	assertAdmissionBlocksDiscovery(t, built, nil)
	if requests := wire.drainRequests(); len(requests) != 0 {
		t.Fatalf("suspended instance read the bus: %v", requests)
	}

	first := &lentFlowHandle{"source:synthetic-boiler", "epoch:first", "1"}
	hub := &lentFlowHub{current: first}
	firstDoc := lentFlowQualification(first, "binding:first", 0x31)
	wire.replyMode.Store(1)
	admitLentFlow(t, built, hub, 0x31, firstDoc)
	assertSteppedRefresh(t, built.RunRefreshStep, "discovery")
	wire.drainRequests()

	assertLentFlowRead(t, built, wire)
	assertLentFlowAbsent(t, built, hub)

	clock.Add(int64(time.Hour))
	wire.replyMode.Store(2)
	assertLentFlowRead(t, built, wire)
	assertLentFlowFact(t, built, hub, first, "binding:first", 50, "32315")

	clock.Add(int64(10 * time.Second))
	assertSteppedRefresh(t, built.RunRefreshStep, "boiler_medium")
	if got := lentFlowReadCount(wire.drainRequests()); got != 0 {
		t.Fatalf("freshness assessment read flow %d times", got)
	}
	assertLentFlowAbsent(t, built, hub)

	clock.Add(int64(time.Hour))
	assertLentFlowRead(t, built, wire)
	assertLentFlowFact(t, built, hub, first, "binding:first", 50, "32315")
	before := len(hub.batches)
	hub.beginErr = errors.New("synthetic transaction failure")
	if err := built.factory.Withdraw(built.key); !errors.Is(err, hub.beginErr) {
		t.Fatalf("withdrawal error = %v, want hub error", err)
	}
	if status := built.acquired.RetainedView().BoilerStatus(); status == nil || status.State.FlowTemperatureC != nil {
		t.Fatalf("withdrawal failure left a typed flow: %+v", status)
	}
	hub.beginErr = nil
	if err := built.factory.Withdraw(built.key); err != nil {
		t.Fatal(err)
	}
	assertLentFlowAbsent(t, built, hub)
	if len(hub.batches) != before+1 || !reflect.DeepEqual(hub.batches[before].FactWithdrawals, []semreg.CandidateID{"candidate:boiler-flow:binding:first"}) {
		t.Fatalf("withdrawal batches = %+v", hub.batches[before:])
	}
	if status := built.acquired.RetainedView().BoilerStatus(); status == nil || status.State.WaterPressureBar == nil {
		t.Fatalf("withdrawal cleared an unrelated boiler field: %+v", status)
	}

	second := &lentFlowHandle{first.source, "epoch:second", "2"}
	hub.current = second
	if err := built.factory.AdmitLentBoilerFlow(built.key, 0x31, 0x15, second, firstDoc, hub.declare, hub.begin, hub.readAdmitted, hub.snapshot); err == nil {
		t.Fatal("successor accepted the predecessor qualification")
	}
	admitLentFlow(t, built, hub, 0x31, lentFlowQualification(second, "binding:second", 0x31))
	before = len(hub.batches)
	assertSteppedRefresh(t, built.RunRefreshStep, "boiler_fast")
	if got := lentFlowReadCount(wire.drainRequests()); got != 0 {
		t.Fatalf("expected the scheduler cache to supply the old bytes, got %d new reads", got)
	}
	assertLentFlowAbsent(t, built, hub)
	if len(hub.batches) != before {
		t.Fatalf("successor published without a new observation: %+v", hub.batches[before:])
	}

	clock.Add(int64(time.Hour))
	wire.replyMode.Store(3)
	assertLentFlowRead(t, built, wire)
	assertLentFlowFact(t, built, hub, second, "binding:second", 25, "29815")
	if err := hub.onControl(lentFlowFence(hub.state.AssetID, first)); err != nil {
		t.Fatal(err)
	}
	assertLentFlowFact(t, built, hub, second, "binding:second", 25, "29815")
	hub.current = nil
	hub.state.Facts = nil
	if err := hub.onControl(lentFlowFence(hub.state.AssetID, second)); err != nil {
		t.Fatal(err)
	}
	assertLentFlowAbsent(t, built, hub)
	built.FenceWithdrawal()
	assertLentFlowAbsent(t, built, hub)
}

func lentFlowFence(asset semreg.AssetID, handle *lentFlowHandle) semreg.Snapshot {
	return semreg.Snapshot{AssetID: asset, Cursors: []semreg.PublicationCursor{{
		SourceID: handle.source, SourceEpochID: handle.epoch, DriverGeneration: handle.generation, Fenced: true,
	}}}
}

func TestLentBoilerFlowRejectsWrongAdmissionIdentity(t *testing.T) {
	built, _, _ := newLentBoilerFlowFixture(t)
	handle := &lentFlowHandle{"source:synthetic-boiler", "epoch:first", "1"}
	hub := &lentFlowHub{current: handle}
	for _, field := range []struct {
		name  string
		value any
	}{
		{"Source", "source:other-boiler"},
		{"Epoch", "epoch:other"},
		{"Generation", "2"},
		{"Initiator", 0x33},
	} {
		t.Run(field.name, func(t *testing.T) {
			qualification := map[string]any{}
			if err := json.Unmarshal([]byte(lentFlowQualification(handle, "binding:first", 0x31)), &qualification); err != nil {
				t.Fatal(err)
			}
			qualification["Identity"].(map[string]any)[field.name] = field.value
			doc, err := json.Marshal(qualification)
			if err != nil {
				t.Fatal(err)
			}
			if err := built.factory.AdmitLentBoilerFlow(built.key, 0x31, 0x15, handle, string(doc), hub.declare, hub.begin, hub.readAdmitted, hub.snapshot); err == nil {
				t.Fatal("accepted a qualification under different publication authority")
			}
		})
	}
	assertAdmissionBlocksDiscovery(t, built, nil)
}

func newLentBoilerFlowFixture(t *testing.T) (*instance, *lentFlowWire, *atomic.Int64) {
	t.Helper()
	wire := &lentFlowWire{steppedPassWire: steppedPassWire{requested: make(chan struct{})}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	bus := protocol.NewBus(wire, protocol.BusConfig{Observer: protocol.BusObserverFunc(wire.observe)}, 0)
	bus.Run(ctx)
	devices := registry.NewDeviceRegistry(nil)
	devices.Register(registry.DeviceInfo{Address: 0x08, DeviceID: "BAI"})
	factory := NewLentFactory(func(context.Context) (any, any, any, any, func() int, func() string, error) {
		return devices, bus, wire, nil, nil, nil, nil
	})
	built := constructHeld(t, factory, planInstance(t, factory, "lent-flow", 0x31, time.Second))
	built.HoldPolling()
	clock := new(atomic.Int64)
	start := time.Date(2040, time.January, 1, 0, 0, 0, 0, time.UTC)
	built.SetPollTiming(func() time.Time { return start.Add(time.Duration(clock.Load())) }, func(context.Context, time.Duration) bool { return true })
	awaitFactoryAdmission(t, built)
	startSteppedPassFixture(t, built, newIndexedSession(built.key))
	return built, wire, clock
}

func admitLentFlow(t *testing.T, built *instance, hub *lentFlowHub, source byte, qualification string) {
	t.Helper()
	if err := built.factory.AdmitLentBoilerFlow(built.key, source, 0x15, hub.current, qualification, hub.declare, hub.begin, hub.readAdmitted, hub.snapshot); err != nil {
		t.Fatal(err)
	}
}

func assertLentFlowRead(t *testing.T, built *instance, wire *lentFlowWire) {
	t.Helper()
	assertSteppedRefresh(t, built.RunRefreshStep, "boiler_fast")
	if requests := wire.drainRequests(); lentFlowReadCount(requests) != 1 {
		t.Fatalf("expected one qualifying read among %v", requests)
	}
}

func lentFlowReadCount(requests []string) int {
	count := 0
	for _, request := range requests {
		if request == "b509:0d1800" {
			count++
		}
	}
	return count
}

func assertLentFlowAbsent(t *testing.T, built *instance, hub *lentFlowHub) {
	t.Helper()
	if len(hub.state.Facts) != 0 {
		t.Fatalf("flow facts still published: %+v", hub.state.Facts)
	}
	if status := built.acquired.RetainedView().BoilerStatus(); status != nil && status.State.FlowTemperatureC != nil {
		t.Fatalf("flow still present in typed boiler status: %v", *status.State.FlowTemperatureC)
	}
}

func assertLentFlowFact(t *testing.T, built *instance, hub *lentFlowHub, handle *lentFlowHandle, binding semreg.NativeBindingID, celsius float64, kelvin string) {
	t.Helper()
	if len(hub.state.Facts) != 1 || len(hub.state.Facts[0].Candidates) != 1 {
		t.Fatalf("expected one flow fact, got %+v", hub.state.Facts)
	}
	fact := hub.state.Facts[0].Candidates[0]
	if fact.Value == nil || fact.Value.Quantity == nil || fact.Value.Quantity.Unit != "unit.kelvin" ||
		fact.Value.Quantity.Number != (semreg.Decimal{Coefficient: kelvin, Exponent10: -2}) ||
		fact.SourceEpochID == nil || *fact.SourceEpochID != handle.epoch ||
		fact.DriverGeneration == nil || *fact.DriverGeneration != handle.generation ||
		fact.BindingID == nil || *fact.BindingID != binding || fact.Origin.SourceID == nil || *fact.Origin.SourceID != handle.source ||
		len(fact.Evidence) != 1 || fact.Evidence[0].Digest.Validate() != nil {
		t.Fatalf("unexpected flow fact: %+v", fact)
	}
	provider, mcp, err := built.SteppedPublicViews()
	if err != nil {
		t.Fatal(err)
	}
	graphStatus, graphOK := provider["BoilerStatus"].(*output.BoilerStatus)
	mcpStatus, mcpOK := mcp["BoilerStatus"].(*output.MCPBoilerStatus)
	if !graphOK || graphStatus == nil || graphStatus.State.FlowTemperatureC == nil || *graphStatus.State.FlowTemperatureC != celsius ||
		!mcpOK || mcpStatus == nil || mcpStatus.State.FlowTemperatureC == nil || *mcpStatus.State.FlowTemperatureC != celsius {
		t.Fatalf("GraphQL boiler status %+v and MCP status %+v, expected %g C", graphStatus, mcpStatus, celsius)
	}
}

type lentFlowWire struct {
	steppedPassWire
	replyMode atomic.Int32
}

func (w *lentFlowWire) Write(symbols []byte) (int, error) {
	alreadyReplied, echoEnd := w.replied, len(w.pending)+len(symbols)
	n, err := w.steppedPassWire.Write(symbols)
	if err != nil || alreadyReplied || !w.replied || len(w.command) != 9 || !bytes.Equal(w.command[2:8], []byte{0xb5, 9, 3, 0x0d, 0x18, 0}) {
		return n, err
	}
	reply := []byte{5, 0x0d, 0x18, 0, 0x20, 3}
	switch w.replyMode.Load() {
	case 1:
		reply[3] = 1
	case 3:
		reply[4], reply[5] = 0x90, 1
	}
	w.pending = append(w.pending[:echoEnd], protocol.SymbolAck)
	for _, b := range append(reply, protocol.CRC(reply)) {
		if b == protocol.SymbolEscape || b == protocol.SymbolSyn {
			w.pending = append(w.pending, protocol.SymbolEscape, b-protocol.SymbolEscape)
		} else {
			w.pending = append(w.pending, b)
		}
	}
	return n, err
}

type lentFlowHandle struct {
	source     semreg.SourceID
	epoch      semreg.SourceEpochID
	generation semreg.Uint64
}

func (h *lentFlowHandle) Source() semreg.SourceID     { return h.source }
func (h *lentFlowHandle) Epoch() semreg.SourceEpochID { return h.epoch }
func (h *lentFlowHandle) GenerationID() semreg.Uint64 { return h.generation }

func lentFlowQualification(handle *lentFlowHandle, binding semreg.NativeBindingID, source byte) string {
	basis := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte("synthetic flow qualification")))
	return fmt.Sprintf(`{
		"Identity": {
			"Asset":"asset:synthetic-boiler", "Source":%q, "Epoch":%q, "Generation":%q, "Binding":%q,
			"Service":"service:synthetic-boiler", "Product":"synthetic-boiler-family", "Profile":"boiler.synthetic",
			"Revision":"1", "Codec":"DATA2c", "ResponseForm":"operation_selector",
			"Initiator":%d, "Target":8, "PB":181, "SB":9, "Operation":13, "Selector":[24,0]
		},
		"Qualified":true,
		"Basis":[{"owner":"test.synthetic","kind":"identity.witness","digest":%q,"contract":"semreg.kernel.v1","access":"authorized","redaction":"metadata_only"}],
		"Policy":{"policy_id":"policy:synthetic-boiler","version":"1.0.0","fresh_for_ns":"10000000000","retain_for_ns":"20000000000","max_wall_uncertainty_ns":"0"}
	}`, handle.source, handle.epoch, handle.generation, binding, source, basis)
}

type lentFlowHub struct {
	current   *lentFlowHandle
	state     semreg.Snapshot
	batches   []semreg.PublicationBatch
	onControl func(semreg.Snapshot) error
	beginErr  error
}

func (h *lentFlowHub) declare(asset semreg.AssetID, source semreg.SourceID, validators []semreg.PackValidator, control func(semreg.Snapshot) error) error {
	if asset != "asset:synthetic-boiler" || source != "source:synthetic-boiler" || len(validators) != 1 || control == nil {
		return fmt.Errorf("invalid declaration for %s on %s", asset, source)
	}
	if h.onControl == nil {
		h.onControl = control
	}
	return nil
}

func (h *lentFlowHub) begin(handle any, asset semreg.AssetID) (any, error) {
	if h.beginErr != nil {
		return nil, h.beginErr
	}
	if handle != h.current || asset != "asset:synthetic-boiler" {
		return nil, fmt.Errorf("unadmitted transaction for %s", asset)
	}
	return &lentFlowTx{hub: h}, nil
}

func (*lentFlowHub) readAdmitted(semreg.AssetID) bool { return true }

func (h *lentFlowHub) snapshot(semreg.AssetID) (semreg.Snapshot, error) { return h.state, nil }

type lentFlowTx struct {
	hub   *lentFlowHub
	batch semreg.PublicationBatch
}

func (tx *lentFlowTx) Current() (semreg.Snapshot, bool) {
	return tx.hub.state, len(tx.hub.batches) != 0
}

func (tx *lentFlowTx) NextSequence() semreg.Uint64 {
	return semreg.Uint64(strconv.Itoa(len(tx.hub.batches) + 1))
}

func (*lentFlowTx) SourceRetirements() []semreg.SourceEpochID { return []semreg.SourceEpochID{} }

func (tx *lentFlowTx) Apply(batch semreg.PublicationBatch, _ semreg.MonotonicPoint) error {
	if err := batch.Validate(); err != nil {
		return err
	}
	handle := tx.hub.current
	if batch.SourceID != handle.source || batch.SourceEpochID != handle.epoch || batch.DriverGeneration != handle.generation {
		return fmt.Errorf("batch does not belong to admitted handle")
	}
	tx.batch = batch
	return nil
}

func (tx *lentFlowTx) Commit() error {
	batch := tx.batch
	tx.hub.batches = append(tx.hub.batches, batch)
	state := &tx.hub.state
	state.AssetID = batch.AssetID
	state.Revisions.Semantic = batch.Sequence
	state.Sources = append(state.Sources, batch.SourceUpserts...)
	state.Bindings = append(state.Bindings, batch.BindingUpserts...)
	if len(batch.FactUpserts) != 0 {
		state.Facts = []semreg.FactEnvelope{{Candidates: batch.FactUpserts}}
	}
	if len(batch.FactWithdrawals) != 0 {
		state.Facts = nil
	}
	return nil
}

func (*lentFlowTx) Abort() {}

// A lent instance keeps its admission contract: a hub that rejects the withdrawal of the earlier fact
// does not stop the replacement addresses from being admitted.
func TestLentAdmitBindsReplacementWhileTheHubRejectsTheWithdrawal(t *testing.T) {
	built, wire, clock := newLentBoilerFlowFixture(t)
	first := &lentFlowHandle{"source:synthetic-boiler", "epoch:first", "1"}
	hub := &lentFlowHub{current: first}
	wire.replyMode.Store(1)
	admitLentFlow(t, built, hub, 0x31, lentFlowQualification(first, "binding:first", 0x31))
	assertSteppedRefresh(t, built.RunRefreshStep, "discovery")
	wire.drainRequests()
	clock.Add(int64(time.Hour))
	wire.replyMode.Store(2)
	assertLentFlowRead(t, built, wire)
	assertLentFlowFact(t, built, hub, first, "binding:first", 50, "32315")
	earlier := built.acquired.BoilerThermalAdmission()

	hub.beginErr = errors.New("hub unavailable")
	if err := built.factory.Admit(built.key, 0x33, 0x36); err != nil {
		t.Fatalf("lent admit with a rejected withdrawal = %v, want the replacement admitted", err)
	}
	if now := built.acquired.BoilerThermalAdmission(); now == nil || now == earlier || now.Err() != nil || earlier.Err() == nil {
		t.Fatal("the replacement admission was not installed in place of the earlier one")
	}
	if built.admissionState != "active" {
		t.Fatalf("admission state = %q", built.admissionState)
	}
	hub.beginErr = nil
}

// A lent instance has no owned-flow slot, so the stop keeps the single withdrawal attempt it always made:
// a hub that refuses only the first one leaves the close unconfirmed with that error, and is not asked
// again to settle it.
func TestLentStopKeepsItsSingleWithdrawalAttempt(t *testing.T) {
	// The lent fixture of the lent tests, except that its cleanup does not judge the stop the test makes.
	wire := &lentFlowWire{steppedPassWire: steppedPassWire{requested: make(chan struct{})}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	bus := protocol.NewBus(wire, protocol.BusConfig{Observer: protocol.BusObserverFunc(wire.observe)}, 0)
	bus.Run(ctx)
	devices := registry.NewDeviceRegistry(nil)
	devices.Register(registry.DeviceInfo{Address: 0x08, DeviceID: "BAI"})
	lent := NewLentFactory(func(context.Context) (any, any, any, any, func() int, func() string, error) {
		return devices, bus, wire, nil, nil, nil, nil
	})
	built := constructHeld(t, lent, planInstance(t, lent, "lent-flow", 0x31, time.Second))
	built.HoldPolling()
	clock := new(atomic.Int64)
	start := time.Date(2040, time.January, 1, 0, 0, 0, 0, time.UTC)
	built.SetPollTiming(func() time.Time { return start.Add(time.Duration(clock.Load())) }, func(context.Context, time.Duration) bool { return true })
	awaitFactoryAdmission(t, built)
	if err := built.Start(context.Background(), newIndexedSession(built.key)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { built.Stop(context.Background()) })
	first := &lentFlowHandle{"source:synthetic-boiler", "epoch:first", "1"}
	hub := &lentFlowHub{current: first}
	wire.replyMode.Store(1)
	// The hub counts its transactions from the moment it is armed and refuses only the first one.
	refused := errors.New("hub refused the first withdrawal")
	var armed atomic.Bool
	var attempts atomic.Int32
	begin := func(handle any, asset semreg.AssetID) (any, error) {
		if armed.Load() && attempts.Add(1) == 1 {
			return nil, refused
		}
		return hub.begin(handle, asset)
	}
	if err := built.factory.AdmitLentBoilerFlow(built.key, 0x31, 0x15, first, lentFlowQualification(first, "binding:first", 0x31),
		hub.declare, begin, hub.readAdmitted, hub.snapshot); err != nil {
		t.Fatal(err)
	}
	assertSteppedRefresh(t, built.RunRefreshStep, "discovery")
	wire.drainRequests()
	clock.Add(int64(time.Hour))
	wire.replyMode.Store(2)
	assertLentFlowRead(t, built, wire)
	assertLentFlowFact(t, built, hub, first, "binding:first", 50, "32315")
	if built.ownedFlow.bound() {
		t.Fatal("a lent instance has an owned-flow binding")
	}

	armed.Store(true)
	report := built.Stop(context.Background())
	if got := attempts.Load(); got != 1 {
		t.Fatalf("the stop asked the lent hub %d times to withdraw, want its single attempt", got)
	}
	if report.Confirmed || !errors.Is(report.Err, refused) {
		t.Fatalf("Stop = %+v, want the unconfirmed close with the refused withdrawal", report)
	}
	if len(hub.state.Facts) != 1 {
		t.Fatalf("the refused withdrawal removed the fact: %+v", hub.state.Facts)
	}
}

// ownedFlowGate holds the host's Begin: entered receives one value per call that reached it and release
// lets all of them, current and later, continue.
type ownedFlowGate struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (g *ownedFlowGate) open() { g.once.Do(func() { close(g.release) }) }

func (h *ownedFlowHost) armBeginGate() *ownedFlowGate {
	h.gate = &ownedFlowGate{entered: make(chan struct{}, 16), release: make(chan struct{})}
	return h.gate
}

// within fails the test when f does not return: the public fence must not wait for the host.
func within(t *testing.T, what string, f func()) {
	t.Helper()
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		f()
	}()
	select {
	case <-returned:
	case <-time.After(30 * time.Second):
		t.Fatalf("%s did not return while the host's hub was blocked", what)
	}
}

func receiveWithin[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(30 * time.Second):
		t.Fatalf("%s did not happen", what)
		panic("unreachable")
	}
}

// The public fence is immediate and local: it returns, with the admission already suspended, while the
// host's Begin is still blocked. The withdrawal of the published fact is a hub call; it completes on the
// cleanup worker once the hub is released, exactly once for repeated fences, and a Stop that overlaps it
// waits for it.
func TestOwnedBoilerFlowFenceReturnsWhileTheHubIsBlocked(t *testing.T) {
	x := newOwnedFlowStoppedFixture(t, "fence-blocked")
	built, host := x.run.built, x.host
	batches := len(host.hub.batches)
	gate := host.armBeginGate()
	t.Cleanup(gate.open)

	within(t, "FenceWithdrawal", built.FenceWithdrawal)
	receiveWithin(t, gate.entered, "the cleanup worker reaching the hub")
	// The hub is blocked inside Begin now; the local fence is already complete.
	built.mu.Lock()
	state := built.admissionState
	built.mu.Unlock()
	if state != "" {
		t.Fatalf("admission state %q after the fence returned", state)
	}
	assertAdmissionBlocksDiscovery(t, built, nil)
	if len(host.hub.state.Facts) != 1 || len(host.hub.batches) != batches {
		t.Fatalf("the withdrawal completed while the hub was blocked: %+v", host.hub.batches[batches:])
	}
	// Repeated fences of the same admission neither wait for the hub nor queue another withdrawal.
	within(t, "repeated FenceWithdrawal", built.FenceWithdrawal)
	within(t, "repeated FenceWithdrawal", built.FenceWithdrawal)

	stopped := make(chan semdriver.CloseReport, 1)
	go func() { stopped <- built.Stop(context.Background()) }()
	receiveWithin(t, built.run.stopping, "Stop beginning")
	select {
	case report := <-stopped:
		t.Fatalf("Stop finished while the withdrawal was blocked in the hub: %+v", report)
	default:
	}

	gate.open()
	if report := receiveWithin(t, stopped, "Stop finishing"); !report.Confirmed || report.Err != nil {
		t.Fatalf("Stop = %+v", report)
	}
	if len(gate.entered) != 0 {
		t.Fatalf("repeated fences made %d more hub calls", len(gate.entered))
	}
	if len(host.hub.batches) != batches+1 || !equalCandidates(host.hub.batches[batches].FactWithdrawals, "candidate:boiler-flow:binding:first") {
		t.Fatalf("the released cleanup did not withdraw the fact exactly once: %+v", host.hub.batches[batches:])
	}
	x.assertSettled(t)
}

// An admission that is itself blocked in the hub, withdrawing the earlier fact, does not hold the
// instance lock: the fence returns and suspends. The fence's queued cleanup belongs to the admission it
// ended and never reaches the one the blocked admission binds afterwards.
func TestOwnedBoilerFlowFenceDoesNotWaitBehindAnAdmissionInTheHub(t *testing.T) {
	x := newOwnedFlowStoppedFixture(t, "fence-behind-admit")
	built, host, wire, clock := x.run.built, x.host, x.factory.wire(0), x.factory.clock
	batches := len(host.hub.batches)
	gate := host.armBeginGate()
	t.Cleanup(gate.open)

	admitted := make(chan error, 1)
	go func() { admitted <- built.factory.Admit(built.key, 0x33, 0x36) }()
	receiveWithin(t, gate.entered, "the admission reaching the hub")
	within(t, "FenceWithdrawal", built.FenceWithdrawal)
	built.mu.Lock()
	state := built.admissionState
	built.mu.Unlock()
	if state != "" {
		t.Fatalf("admission state %q after the fence returned", state)
	}
	assertAdmissionBlocksDiscovery(t, built, nil)

	gate.open()
	if err := receiveWithin(t, admitted, "the admission finishing"); err != nil {
		t.Fatalf("Admit = %v", err)
	}
	built.waitFenceCleanups()
	if len(host.hub.batches) != batches+1 || !equalCandidates(host.hub.batches[batches].FactWithdrawals, "candidate:boiler-flow:binding:first") {
		t.Fatalf("the earlier fact was not withdrawn exactly once: %+v", host.hub.batches[batches:])
	}
	assertLentFlowAbsent(t, built, host.hub)

	second := ownedFlowHandle("epoch:second", "2")
	host.hub.current = second
	if err := host.bind(x.flow, 0x33, 0x36, second, lentFlowQualification(second, "binding:second", 0x33)); err != nil {
		t.Fatal(err)
	}
	assertSteppedRefresh(t, built.RunRefreshStep, "discovery")
	wire.drainRequests()
	clock.Add(int64(time.Hour))
	assertLentFlowRead(t, built, wire)
	assertLentFlowFact(t, built, host.hub, second, "binding:second", 50, "32315")
	live := built.ownedFlow.hub.Load()
	batches = len(host.hub.batches)
	// The predecessor admission's cleanup, run late, reaches nothing of the successor.
	built.withdrawFenced(built.acquired, x.admission)
	if len(host.hub.batches) != batches || built.ownedFlow.hub.Load() != live || live.retired.Load() {
		t.Fatalf("the predecessor's cleanup reached the successor: %+v", host.hub.batches[batches:])
	}
	assertLentFlowFact(t, built, host.hub, second, "binding:second", 50, "32315")
}

// A withdrawal the hub rejects at a fence keeps the fact and the callbacks, a repeated fence is no
// retry timer of its own, and the start's Withdraw, after the hub recovered, removes the fact.
func TestOwnedBoilerFlowFenceRejectionStaysRetryable(t *testing.T) {
	x := newOwnedFlowStoppedFixture(t, "fence-rejected")
	built, host := x.run.built, x.host
	hubDown := errors.New("hub rejected the withdrawal")
	host.hub.beginErr = hubDown
	batches := len(host.hub.batches)

	built.FenceWithdrawal()
	built.waitFenceCleanups()
	if x.live.retired.Load() || built.ownedFlow.hub.Load() != x.live || len(host.hub.state.Facts) != 1 || len(host.hub.batches) != batches {
		t.Fatal("a rejected fence withdrawal lost the fact or its callbacks")
	}
	if report := built.Stop(context.Background()); report.Confirmed || !errors.Is(report.Err, hubDown) {
		t.Fatalf("Stop = %+v, want the rejected withdrawal reported", report)
	}
	host.hub.beginErr = nil
	if err := x.flow.Withdraw(); err != nil {
		t.Fatalf("retry after the hub recovered = %v", err)
	}
	if len(host.hub.batches) != batches+1 || !equalCandidates(host.hub.batches[batches].FactWithdrawals, "candidate:boiler-flow:binding:first") {
		t.Fatalf("the retry did not withdraw the fact: %+v", host.hub.batches[batches:])
	}
	x.assertSettled(t)
}

// stagedFlowTx holds the host's Apply or Commit (host.stage) until the stage gate is released. A Commit
// that was held lands in the hub and then returns the error the host was armed with, which is the
// outcome of a commit whose result the owner cannot tell.
type stagedFlowTx struct {
	*lentFlowTx
	host      *ownedFlowHost
	commitErr error
}

func (tx *stagedFlowTx) Apply(batch semreg.PublicationBatch, mono semreg.MonotonicPoint) error {
	if tx.host.stage == "apply" {
		tx.host.stageGate.entered <- struct{}{}
		<-tx.host.stageGate.release
	}
	return tx.lentFlowTx.Apply(batch, mono)
}

func (tx *stagedFlowTx) Commit() error {
	if tx.host.stage == "commit" {
		tx.host.stageGate.entered <- struct{}{}
		<-tx.host.stageGate.release
	}
	return errors.Join(tx.lentFlowTx.Commit(), tx.commitErr)
}

// A fresh reading that waits inside the host's Begin, Apply or Commit when the owner is fenced commits
// no upsert once the host is released and presents no Celsius value, and the instance fence returns at
// once. A Commit that was entered cannot be recalled: it lands and reports an error the owner cannot
// judge, so the candidate stays known and the serialized cleanup withdraws it.
func TestOwnedBoilerFlowFenceStopsAFreshReadingInTheHost(t *testing.T) {
	for _, c := range []struct {
		stage      string
		commitErr  error
		wantBatch  int
		wantFactAt bool
	}{{"begin", nil, 0, false}, {"apply", nil, 0, false}, {"commit", errors.New("ambiguous commit"), 2, true}} {
		t.Run(c.stage, func(t *testing.T) {
			factory := newOwnedFlowFactory(t)
			run := factory.start("fence-fresh-" + c.stage)
			built, wire := run.built, factory.wire(0)
			handle := ownedFlowHandle("epoch:first", "1")
			host := newOwnedFlowHost(handle)
			assertSteppedRefresh(t, built.RunRefreshStep, "discovery")
			wire.drainRequests()
			flow := openOwnedFlow(t, run)
			wire.replyMode.Store(2)
			if err := host.bind(flow, 0x31, 0, handle, lentFlowQualification(handle, "binding:first", 0x31)); err != nil {
				t.Fatal(err)
			}
			var gate *ownedFlowGate
			if c.stage == "begin" {
				gate = host.armBeginGate()
			} else {
				host.stage, host.commitErr = c.stage, c.commitErr
				gate = &ownedFlowGate{entered: make(chan struct{}, 16), release: make(chan struct{})}
				host.stageGate = gate
			}
			t.Cleanup(gate.open)
			stepped := make(chan error, 1)
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), steppedRefreshWatchdog)
				defer cancel()
				stepped <- built.RunRefreshStep(ctx, "boiler_fast")
			}()
			receiveWithin(t, gate.entered, "the reading reaching the host")
			within(t, "FenceWithdrawal", built.FenceWithdrawal)
			gate.open()
			_ = receiveWithin(t, stepped, "the reading finishing")
			built.waitFenceCleanups()
			if got := len(host.hub.batches); got != c.wantBatch {
				t.Fatalf("host committed %d batches, want %d: %+v", got, c.wantBatch, host.hub.batches)
			}
			if c.wantBatch != 0 && !equalCandidates(host.hub.batches[1].FactWithdrawals, "candidate:boiler-flow:binding:first") {
				t.Fatalf("the cleanup did not withdraw the landed candidate: %+v", host.hub.batches)
			}
			assertLentFlowAbsent(t, built, host.hub)
		})
	}
}

// An admission that binds while the transport is being fenced, before the owner is suspended, is the
// generation the fence cancels and its cleanup targets; the admission, which returns only after the
// fence, cannot mark that canceled generation active or start address work for it. An admission that
// binds after the suspension is a successor (TestOwnedBoilerFlowFenceDoesNotWaitBehindAnAdmissionInTheHub).
func TestOwnedBoilerFlowFenceCancelsAnAdmissionBoundDuringTransportFencing(t *testing.T) {
	x := newOwnedFlowStoppedFixture(t, "fence-during-transport")
	built, host := x.run.built, x.host
	gate := host.armBeginGate()
	t.Cleanup(gate.open)
	admitted := make(chan error, 1)
	go func() { admitted <- built.factory.Admit(built.key, 0x33, 0x36) }()
	receiveWithin(t, gate.entered, "the admission reaching the hub")

	var bound context.Context
	x.factory.mu.Lock()
	x.factory.fenceHook = func() {
		gate.open()
		deadline := time.Now().Add(30 * time.Second)
		for bound = built.acquired.BoilerThermalAdmission(); bound == x.admission && time.Now().Before(deadline); bound = built.acquired.BoilerThermalAdmission() {
			time.Sleep(time.Millisecond)
		}
	}
	x.factory.mu.Unlock()
	target := built.fence(false)
	if target == nil || bound == nil || bound == x.admission || target.admission != bound || bound.Err() == nil {
		t.Fatalf("fence target %+v, admission bound during the fence %v (earlier %v)", target, bound, x.admission)
	}
	if err := receiveWithin(t, admitted, "the admission finishing"); err == nil {
		t.Fatal("an admission canceled by a fence reported success")
	}
	built.mu.Lock()
	state := built.admissionState
	built.mu.Unlock()
	if state != "" {
		t.Fatalf("admission state %q for a generation the fence canceled", state)
	}
	assertAdmissionBlocksDiscovery(t, built, nil)
}

// A lent instance's admission that binds and is then fenced before the admission call relocks is a
// canceled generation too: the call cannot mark it active or start address work for it. The
// replacement of a rejected withdrawal stays admitted (TestLentAdmitBindsReplacementWhileTheHubRejectsTheWithdrawal).
func TestLentAdmitFenceCancelsAnAdmissionBoundBeforeItIsMarkedActive(t *testing.T) {
	built, wire, clock := newLentBoilerFlowFixture(t)
	first := &lentFlowHandle{"source:synthetic-boiler", "epoch:first", "1"}
	hub := &lentFlowHub{current: first}
	gate := &ownedFlowGate{entered: make(chan struct{}, 16), release: make(chan struct{})}
	t.Cleanup(gate.open)
	var armed atomic.Bool
	begin := func(handle any, asset semreg.AssetID) (any, error) {
		if armed.Load() {
			gate.entered <- struct{}{}
			<-gate.release
		}
		return hub.begin(handle, asset)
	}
	wire.replyMode.Store(1)
	if err := built.factory.AdmitLentBoilerFlow(built.key, 0x31, 0x15, first, lentFlowQualification(first, "binding:first", 0x31), hub.declare, begin, hub.readAdmitted, hub.snapshot); err != nil {
		t.Fatal(err)
	}
	assertSteppedRefresh(t, built.RunRefreshStep, "discovery")
	wire.drainRequests()
	clock.Add(int64(time.Hour))
	wire.replyMode.Store(2)
	assertLentFlowRead(t, built, wire)
	assertLentFlowFact(t, built, hub, first, "binding:first", 50, "32315")
	earlier := built.acquired.BoilerThermalAdmission()

	armed.Store(true)
	admitted := make(chan error, 1)
	go func() { admitted <- built.factory.Admit(built.key, 0x33, 0x36) }()
	receiveWithin(t, gate.entered, "the admission withdrawing the earlier fact in the hub")

	// The admission binds its generation while the instance lock is held by the fence of the owner, so
	// the admission call can only relock after the generation was canceled.
	built.mu.Lock()
	gate.open()
	var bound context.Context
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if bound = built.acquired.BoilerThermalAdmission(); bound != earlier {
			break
		}
	}
	ended := built.acquired.SuspendForFence()
	built.admissionState = ""
	built.mu.Unlock()
	if bound == earlier || ended != bound || bound.Err() == nil {
		t.Fatalf("fence canceled %v, admission bound during the call %v (earlier %v)", ended, bound, earlier)
	}
	if err := receiveWithin(t, admitted, "the admission finishing"); err == nil {
		t.Fatal("a lent admission canceled by a fence reported success")
	}
	built.mu.Lock()
	state := built.admissionState
	built.mu.Unlock()
	if state != "" {
		t.Fatalf("admission state %q for a generation the fence canceled", state)
	}
	assertAdmissionBlocksDiscovery(t, built, nil)
}
