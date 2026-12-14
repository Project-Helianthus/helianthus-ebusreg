package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// ownedFlowHost is the synthetic host: it holds publication authority and counts every callback
// that reaches it.
type ownedFlowHost struct {
	hub   *lentFlowHub
	calls atomic.Int32
	// control is the fence callback of the latest declaration, as a hub that keeps one per asset holds it.
	control func(semreg.Snapshot) error
}

func newOwnedFlowHost(handle *lentFlowHandle) *ownedFlowHost {
	return &ownedFlowHost{hub: &lentFlowHub{current: handle}}
}

func (h *ownedFlowHost) declare(asset semreg.AssetID, source semreg.SourceID, validators []semreg.PackValidator, control func(semreg.Snapshot) error) error {
	h.calls.Add(1)
	h.control = control
	return h.hub.declare(asset, source, validators, control)
}

func (h *ownedFlowHost) begin(handle any, asset semreg.AssetID) (any, error) {
	h.calls.Add(1)
	return h.hub.begin(handle, asset)
}

func (h *ownedFlowHost) readAdmitted(asset semreg.AssetID) bool {
	h.calls.Add(1)
	return h.hub.readAdmitted(asset)
}

func (h *ownedFlowHost) snapshot(asset semreg.AssetID) (semreg.Snapshot, error) {
	h.calls.Add(1)
	return h.hub.snapshot(asset)
}

func (h *ownedFlowHost) bind(flow OwnedBoilerFlow, source, companion byte, handle any, qualification string) error {
	return flow.Bind(source, companion, handle, qualification, h.declare, h.begin, h.readAdmitted, h.snapshot)
}

type ownedFlowCallbacks struct {
	declare      func(semreg.AssetID, semreg.SourceID, []semreg.PackValidator, func(semreg.Snapshot) error) error
	begin        func(any, semreg.AssetID) (any, error)
	readAdmitted func(semreg.AssetID) bool
	snapshot     func(semreg.AssetID) (semreg.Snapshot, error)
}

func (c *ownedFlowCallbacks) drop(index int) {
	switch index {
	case 0:
		c.declare = nil
	case 1:
		c.begin = nil
	case 2:
		c.readAdmitted = nil
	case 3:
		c.snapshot = nil
	}
}

func (c ownedFlowCallbacks) bind(flow OwnedBoilerFlow, source, companion byte, handle any, qualification string) error {
	return flow.Bind(source, companion, handle, qualification, c.declare, c.begin, c.readAdmitted, c.snapshot)
}

// ownedFlowFactory builds owning instances whose every open creates its own scripted wire and bus.
type ownedFlowFactory struct {
	*Factory
	t      *testing.T
	mu     sync.Mutex
	wires  []*lentFlowWire
	opens  int
	clock  *atomic.Int64
	stopFn context.CancelFunc
}

func newOwnedFlowFactory(t *testing.T) *ownedFlowFactory {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	f := &ownedFlowFactory{t: t, clock: new(atomic.Int64), stopFn: cancel}
	f.Factory = NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		wire := &lentFlowWire{steppedPassWire: steppedPassWire{requested: make(chan struct{})}}
		bus := protocol.NewBus(wire, protocol.BusConfig{Observer: protocol.BusObserverFunc(wire.observe)}, 0)
		bus.Run(ctx)
		devices := registry.NewDeviceRegistry(nil)
		devices.Register(registry.DeviceInfo{Address: 0x08, DeviceID: "BAI"})
		f.mu.Lock()
		f.wires = append(f.wires, wire)
		f.opens++
		f.mu.Unlock()
		return owner.Substrate{Bus: bus, Transport: wire, Registry: devices}, nil
	})
	return f
}

func (f *ownedFlowFactory) wire(index int) *lentFlowWire {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.wires[index]
}

func (f *ownedFlowFactory) openCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.opens
}

type ownedFlowRun struct {
	built       *instance
	plan        semdriver.InstancePlan
	transitions chan admissionTransition
	notices     chan admissionNotice
}

// construct plans and constructs a stepped instance that the driver admits itself at Start.
func (f *ownedFlowFactory) construct(key string) *ownedFlowRun {
	f.t.Helper()
	plan := planInstance(f.t, f.Factory, key, 0x31, time.Second)
	built := constructHeld(f.t, f.Factory, plan)
	f.prepare(built)
	transitions, notices := observeAdmissionFlow(f.t, built)
	return &ownedFlowRun{built: built, plan: plan, transitions: transitions, notices: notices}
}

// successor constructs the next instance of the same key; the key's admission hooks stay registered.
func (f *ownedFlowFactory) successor(previous *ownedFlowRun) *ownedFlowRun {
	f.t.Helper()
	built, err := f.Construct(context.Background(), previous.plan)
	if err != nil {
		f.t.Fatal(err)
	}
	f.prepare(built.(*instance))
	return &ownedFlowRun{built: built.(*instance), plan: previous.plan, transitions: previous.transitions, notices: previous.notices}
}

func (f *ownedFlowFactory) prepare(built *instance) {
	built.HoldPolling()
	start := time.Date(2040, time.January, 1, 0, 0, 0, 0, time.UTC)
	built.SetPollTiming(func() time.Time { return start.Add(time.Duration(f.clock.Load())) }, func(context.Context, time.Duration) bool { return true })
}

func (f *ownedFlowFactory) start(key string) *ownedFlowRun {
	f.t.Helper()
	run := f.construct(key)
	f.startRun(run)
	return run
}

func (f *ownedFlowFactory) startRun(run *ownedFlowRun) {
	f.t.Helper()
	startSteppedPassFixture(f.t, run.built, newIndexedSession(run.built.key))
	receiveAdmissionEvent(f.t, run.notices, admissionNotice{0x31, 0, "explicit_validate_only"})
	receiveAdmissionEvent(f.t, run.transitions, admissionTransition{"active", 0x31, 0, "explicit_validate_only"})
}

func openOwnedFlow(t *testing.T, run *ownedFlowRun) OwnedBoilerFlow {
	t.Helper()
	flow, err := run.built.factory.OwnedBoilerFlow(run.built.key)
	if err != nil || flow.Bind == nil || flow.Withdraw == nil {
		t.Fatalf("OwnedBoilerFlow = %+v, %v", flow, err)
	}
	return flow
}

func ownedFlowHandle(epoch string, generation semreg.Uint64) *lentFlowHandle {
	return &lentFlowHandle{"source:synthetic-boiler", semreg.SourceEpochID(epoch), generation}
}

// assertLegacyFlow checks the flow scalar that a hub-less instance has always published.
func assertLegacyFlow(t *testing.T, built *instance, celsius float64) {
	t.Helper()
	status := built.acquired.RetainedView().BoilerStatus()
	if status == nil || status.State.FlowTemperatureC == nil || *status.State.FlowTemperatureC != celsius {
		t.Fatalf("hub-less boiler status = %+v, want legacy flow %g C", status, celsius)
	}
}

func assertOwnedFlowSilent(t *testing.T, host *ownedFlowHost, batches int) {
	t.Helper()
	if got := len(host.hub.batches); got != batches {
		t.Fatalf("host received %d batches, want %d: %+v", got, batches, host.hub.batches)
	}
}

func assertOwnedFlowNoHostCalls(t *testing.T, host *ownedFlowHost) {
	t.Helper()
	if calls := host.calls.Load(); calls != 0 {
		t.Fatalf("%d callbacks reached the host", calls)
	}
}

func TestOwnedBoilerFlowFollowsImmediateAdmission(t *testing.T) {
	factory := newOwnedFlowFactory(t)
	run := factory.start("immediate")
	built, wire, clock := run.built, factory.wire(0), factory.clock
	first := ownedFlowHandle("epoch:first", "1")
	host := newOwnedFlowHost(first)

	// Without a hub the instance reads the flow value as it always did and publishes nothing.
	assertSteppedRefresh(t, built.RunRefreshStep, "discovery")
	wire.drainRequests()
	wire.replyMode.Store(2)
	assertLentFlowRead(t, built, wire)
	assertLegacyFlow(t, built, 50)
	assertOwnedFlowSilent(t, host, 0)
	assertOwnedFlowNoHostCalls(t, host)

	// The host decides after Start returned; the binding changes no admission.
	flow := openOwnedFlow(t, run)
	if err := host.bind(flow, 0x31, 0, first, lentFlowQualification(first, "binding:first", 0x31)); err != nil {
		t.Fatal(err)
	}
	if len(run.transitions)+len(run.notices) != 0 || factory.openCount() != 1 {
		t.Fatal("binding repeated an admission report or reopened the transport")
	}
	assertSteppedRefresh(t, built.RunRefreshStep, "boiler_fast")
	if got := lentFlowReadCount(wire.drainRequests()); got != 0 {
		t.Fatalf("binding caused %d new reads; the scheduler cache must supply the earlier bytes", got)
	}
	assertLentFlowAbsent(t, built, host.hub)
	assertOwnedFlowSilent(t, host, 0)

	clock.Add(int64(time.Hour))
	assertLentFlowRead(t, built, wire)
	assertLentFlowFact(t, built, host.hub, first, "binding:first", 50, "32315")

	// Withdrawal ends the binding and the published fact, and nothing else.
	before := len(host.hub.batches)
	retired := built.ownedFlow.hub.Load()
	if err := flow.Withdraw(); err != nil {
		t.Fatal(err)
	}
	if retired == nil || !retired.retired.Load() || built.ownedFlow.hub.Load() != nil {
		t.Fatal("withdrawal left the binding live")
	}
	assertLentFlowAbsent(t, built, host.hub)
	if len(host.hub.batches) != before+1 || len(host.hub.batches[before].FactWithdrawals) != 1 {
		t.Fatalf("withdrawal batches = %+v", host.hub.batches[before:])
	}
	if status := built.acquired.RetainedView().BoilerStatus(); status == nil || status.State.WaterPressureBar == nil {
		t.Fatalf("withdrawal cleared an unrelated boiler field: %+v", status)
	}
	clock.Add(int64(time.Hour))
	assertLentFlowRead(t, built, wire)
	assertLentFlowAbsent(t, built, host.hub)
	assertOwnedFlowSilent(t, host, before+1)
	if run.built.admissionState != "active" {
		t.Fatalf("withdrawal of the binding changed the admission to %q", run.built.admissionState)
	}
}

func TestOwnedBoilerFlowReplacementKeepsPredecessorOut(t *testing.T) {
	factory := newOwnedFlowFactory(t)
	run := factory.start("replacement")
	built, wire, clock := run.built, factory.wire(0), factory.clock
	first, second := ownedFlowHandle("epoch:first", "1"), ownedFlowHandle("epoch:second", "2")
	host := newOwnedFlowHost(first)
	assertSteppedRefresh(t, built.RunRefreshStep, "discovery")
	wire.drainRequests()
	flow := openOwnedFlow(t, run)
	wire.replyMode.Store(2)
	if err := host.bind(flow, 0x31, 0, first, lentFlowQualification(first, "binding:first", 0x31)); err != nil {
		t.Fatal(err)
	}
	assertLentFlowRead(t, built, wire)
	assertLentFlowFact(t, built, host.hub, first, "binding:first", 50, "32315")
	predecessor := built.ownedFlow.hub.Load()

	// The successor cannot be installed under the predecessor's identity, and a refusal changes nothing.
	published := len(host.hub.batches)
	if err := host.bind(flow, 0x31, 0, second, lentFlowQualification(first, "binding:first", 0x31)); err == nil {
		t.Fatal("successor accepted the predecessor qualification")
	}
	if built.ownedFlow.hub.Load() != predecessor || predecessor.retired.Load() || len(host.hub.batches) != published {
		t.Fatal("a refused replacement disturbed the live binding")
	}
	assertLentFlowFact(t, built, host.hub, first, "binding:first", 50, "32315")

	if err := host.bind(flow, 0x31, 0, second, lentFlowQualification(second, "binding:second", 0x31)); err != nil {
		t.Fatal(err)
	}
	host.hub.current = second
	if len(host.hub.batches) != published+1 || !equalCandidates(host.hub.batches[published].FactWithdrawals, "candidate:boiler-flow:binding:first") {
		t.Fatalf("replacement did not withdraw the predecessor's fact: %+v", host.hub.batches[published:])
	}
	assertLentFlowAbsent(t, built, host.hub)
	if !predecessor.retired.Load() || built.ownedFlow.hub.Load() == predecessor {
		t.Fatal("replacement left the predecessor binding live")
	}

	// A late callback or transaction of the predecessor never reaches the host.
	calls := host.calls.Load()
	if err := predecessor.Declare(owner.BoilerThermalAssetSpec{AssetID: "asset:synthetic-boiler", SourceID: first.source}); !errors.Is(err, errOwnedBoilerFlowRetired) {
		t.Fatalf("predecessor declare = %v", err)
	}
	if tx, err := predecessor.Begin(first, "asset:synthetic-boiler"); tx != nil || !errors.Is(err, errOwnedBoilerFlowRetired) {
		t.Fatalf("predecessor begin = %v, %v", tx, err)
	}
	if predecessor.ReadAdmitted("asset:synthetic-boiler") {
		t.Fatal("predecessor read the admitted state")
	}
	if _, err := predecessor.Snapshot("asset:synthetic-boiler"); !errors.Is(err, errOwnedBoilerFlowRetired) {
		t.Fatalf("predecessor snapshot = %v", err)
	}
	if host.calls.Load() != calls {
		t.Fatal("a retired binding reached the host")
	}
	live := built.ownedFlow.hub.Load()
	tx, err := live.Begin(second, "asset:synthetic-boiler")
	if err != nil {
		t.Fatal(err)
	}
	live.retire()
	if err := tx.Apply(semreg.PublicationBatch{}, semreg.MonotonicPoint{}); !errors.Is(err, errOwnedBoilerFlowRetired) {
		t.Fatalf("late apply = %v", err)
	}
	if err := tx.Commit(); !errors.Is(err, errOwnedBoilerFlowRetired) {
		t.Fatalf("late commit = %v", err)
	}
	live.retired.Store(false)

	clock.Add(int64(time.Hour))
	wire.replyMode.Store(3)
	assertLentFlowRead(t, built, wire)
	assertLentFlowFact(t, built, host.hub, second, "binding:second", 25, "29815")
	// A fence of the predecessor's identity leaves the successor published; its own fence ends it.
	if err := host.control(lentFlowFence(host.hub.state.AssetID, first)); err != nil {
		t.Fatal(err)
	}
	assertLentFlowFact(t, built, host.hub, second, "binding:second", 25, "29815")
	host.hub.state.Facts = nil
	if err := host.control(lentFlowFence(host.hub.state.AssetID, second)); err != nil {
		t.Fatal(err)
	}
	assertLentFlowAbsent(t, built, host.hub)
	clock.Add(int64(time.Hour))
	assertLentFlowRead(t, built, wire)
	assertLentFlowAbsent(t, built, host.hub)

	// A replacement under the same admitted identity on another hub is out of reach of the fence
	// callback that the first hub retained: its fact stays published in its own hub.
	retained := host.control
	other := newOwnedFlowHost(second)
	if err := other.bind(flow, 0x31, 0, second, lentFlowQualification(second, "binding:second", 0x31)); err != nil {
		t.Fatal(err)
	}
	clock.Add(int64(time.Hour))
	assertLentFlowRead(t, built, wire)
	assertLentFlowFact(t, built, other.hub, second, "binding:second", 25, "29815")
	if err := retained(lentFlowFence(other.hub.state.AssetID, second)); err != nil {
		t.Fatal(err)
	}
	assertLentFlowFact(t, built, other.hub, second, "binding:second", 25, "29815")
	clock.Add(int64(time.Hour))
	assertLentFlowRead(t, built, wire)
	assertLentFlowFact(t, built, other.hub, second, "binding:second", 25, "29815")
	// The replacement stays tracked: a withdrawal still reaches its fact.
	if err := flow.Withdraw(); err != nil {
		t.Fatal(err)
	}
	assertLentFlowAbsent(t, built, other.hub)
}

// A hub that rejects the withdrawal of the predecessor's fact must not lose the means to retry: the
// replacing bind fails, the predecessor keeps its callbacks and fact, and the next bind succeeds.
func TestOwnedBoilerFlowReplacementRetriesAFailedPredecessorWithdrawal(t *testing.T) {
	factory := newOwnedFlowFactory(t)
	run := factory.start("replacement-retry")
	built, wire := run.built, factory.wire(0)
	first, second := ownedFlowHandle("epoch:first", "1"), ownedFlowHandle("epoch:second", "2")
	host := newOwnedFlowHost(first)
	assertSteppedRefresh(t, built.RunRefreshStep, "discovery")
	wire.drainRequests()
	flow := openOwnedFlow(t, run)
	wire.replyMode.Store(2)
	if err := host.bind(flow, 0x31, 0, first, lentFlowQualification(first, "binding:first", 0x31)); err != nil {
		t.Fatal(err)
	}
	assertLentFlowRead(t, built, wire)
	assertLentFlowFact(t, built, host.hub, first, "binding:first", 50, "32315")
	predecessor := built.ownedFlow.hub.Load()

	hubDown := errors.New("hub rejected the withdrawal")
	host.hub.beginErr = hubDown
	batches := len(host.hub.batches)
	if err := host.bind(flow, 0x31, 0, second, lentFlowQualification(second, "binding:second", 0x31)); err == nil {
		t.Fatal("replacing bind succeeded although the predecessor's fact could not be withdrawn")
	}
	if built.ownedFlow.hub.Load() != predecessor || predecessor.retired.Load() || len(host.hub.batches) != batches {
		t.Fatal("a failed replacement discarded the predecessor's callbacks")
	}
	// The refusal leaves the predecessor's fact and its retained Celsius projection in place.
	assertLentFlowFact(t, built, host.hub, first, "binding:first", 50, "32315")
	if status := built.acquired.RetainedView().BoilerStatus(); status == nil || status.State.FlowTemperatureC == nil || *status.State.FlowTemperatureC != 50 {
		t.Fatalf("a refused replacement cleared the retained projection: %+v", status)
	}

	host.hub.beginErr = nil
	if err := host.bind(flow, 0x31, 0, second, lentFlowQualification(second, "binding:second", 0x31)); err != nil {
		t.Fatalf("retried bind = %v", err)
	}
	host.hub.current = second
	if len(host.hub.batches) != batches+1 || !equalCandidates(host.hub.batches[batches].FactWithdrawals, "candidate:boiler-flow:binding:first") {
		t.Fatalf("retry did not withdraw the predecessor's fact: %+v", host.hub.batches[batches:])
	}
	assertLentFlowAbsent(t, built, host.hub)
	if !predecessor.retired.Load() || built.ownedFlow.hub.Load() == predecessor {
		t.Fatal("retried bind left the predecessor binding live")
	}
}

// A transient hub error on Withdraw keeps the callbacks, so a second Withdraw removes the fact.
func TestOwnedBoilerFlowWithdrawRetriesAfterAHubError(t *testing.T) {
	factory := newOwnedFlowFactory(t)
	run := factory.start("withdraw-retry")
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
	assertLentFlowRead(t, built, wire)
	assertLentFlowFact(t, built, host.hub, handle, "binding:first", 50, "32315")
	live := built.ownedFlow.hub.Load()

	host.hub.beginErr = errors.New("hub unavailable")
	if err := flow.Withdraw(); err == nil {
		t.Fatal("withdraw reported success while the hub rejected it")
	}
	if built.ownedFlow.hub.Load() != live || live.retired.Load() {
		t.Fatal("a failed withdraw retired the callbacks needed to retry")
	}
	if len(host.hub.state.Facts) != 1 {
		t.Fatalf("the fact left the hub although its withdrawal failed: %+v", host.hub.state.Facts)
	}

	host.hub.beginErr = nil
	if err := flow.Withdraw(); err != nil {
		t.Fatalf("second withdraw = %v", err)
	}
	assertLentFlowAbsent(t, built, host.hub)
	if !live.retired.Load() || built.ownedFlow.hub.Load() != nil {
		t.Fatal("a successful withdraw left the binding live")
	}
}

// A fence of the running owner ends its admission, so it withdraws the published fact too; a hub that
// rejects the withdrawal keeps the callbacks for Withdraw to retry.
func TestOwnedBoilerFlowFenceWithdrawsThePublishedFact(t *testing.T) {
	for _, hubDown := range []bool{false, true} {
		t.Run(fmt.Sprintf("hub down %v", hubDown), func(t *testing.T) {
			factory := newOwnedFlowFactory(t)
			run := factory.start("fence")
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
			assertLentFlowRead(t, built, wire)
			assertLentFlowFact(t, built, host.hub, handle, "binding:first", 50, "32315")
			live := built.ownedFlow.hub.Load()
			batches := len(host.hub.batches)

			if hubDown {
				host.hub.beginErr = errors.New("hub unavailable")
			}
			built.FenceWithdrawal()
			if hubDown {
				if built.ownedFlow.hub.Load() != live || live.retired.Load() {
					t.Fatal("a rejected fence withdrawal retired the callbacks needed to retry")
				}
				host.hub.beginErr = nil
				if err := flow.Withdraw(); err != nil {
					t.Fatalf("withdraw after the fence = %v", err)
				}
			}
			if len(host.hub.batches) != batches+1 || !equalCandidates(host.hub.batches[batches].FactWithdrawals, "candidate:boiler-flow:binding:first") {
				t.Fatalf("fence did not withdraw the published fact: %+v", host.hub.batches[batches:])
			}
			assertLentFlowAbsent(t, built, host.hub)
			if !live.retired.Load() || built.ownedFlow.hub.Load() != nil {
				t.Fatal("the withdrawn binding stayed live")
			}
		})
	}
}

// A host Admit whose withdrawal of the earlier fact the hub rejects fails and leaves the earlier
// admission and its fact in place; the retry after the hub recovers withdraws the fact and admits.
func TestOwnedBoilerFlowAdmitFailsWhileTheHubKeepsTheEarlierFact(t *testing.T) {
	factory := newOwnedFlowFactory(t)
	run := factory.start("admit-hub-down")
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
	assertLentFlowRead(t, built, wire)
	assertLentFlowFact(t, built, host.hub, handle, "binding:first", 50, "32315")
	live := built.ownedFlow.hub.Load()
	batches := len(host.hub.batches)

	host.hub.beginErr = errors.New("hub unavailable")
	if err := built.factory.Admit(built.key, 0x33, 0x36); err == nil {
		t.Fatal("admit reported success while the hub kept the earlier fact")
	}
	if built.admissionState != "active" || len(host.hub.state.Facts) != 1 || len(host.hub.batches) != batches {
		t.Fatalf("a failed admit changed the admission %q or the hub: %+v", built.admissionState, host.hub.state.Facts)
	}
	if built.ownedFlow.hub.Load() != live || live.retired.Load() {
		t.Fatal("a failed admit retired the callbacks needed to retry")
	}

	host.hub.beginErr = nil
	if err := built.factory.Admit(built.key, 0x33, 0x36); err != nil {
		t.Fatalf("retried admit = %v", err)
	}
	if len(host.hub.batches) != batches+1 || !equalCandidates(host.hub.batches[batches].FactWithdrawals, "candidate:boiler-flow:binding:first") {
		t.Fatalf("retried admit did not withdraw the earlier fact: %+v", host.hub.batches[batches:])
	}
	assertLentFlowAbsent(t, built, host.hub)
	if err := host.bind(flow, 0x31, 0, handle, lentFlowQualification(handle, "binding:first", 0x31)); err == nil {
		t.Fatal("bound the superseded source after the admit")
	}
}

// A fence whose cleanup runs only after a newer admission was bound must leave that binding's fact.
func TestOwnedBoilerFlowLateFenceCleanupLeavesTheNewerAdmission(t *testing.T) {
	factory := newOwnedFlowFactory(t)
	run := factory.start("late-fence")
	built, wire, clock := run.built, factory.wire(0), factory.clock
	first := ownedFlowHandle("epoch:first", "1")
	host := newOwnedFlowHost(first)
	assertSteppedRefresh(t, built.RunRefreshStep, "discovery")
	wire.drainRequests()
	flow := openOwnedFlow(t, run)
	wire.replyMode.Store(2)
	if err := host.bind(flow, 0x31, 0, first, lentFlowQualification(first, "binding:first", 0x31)); err != nil {
		t.Fatal(err)
	}
	assertLentFlowRead(t, built, wire)
	assertLentFlowFact(t, built, host.hub, first, "binding:first", 50, "32315")

	// The fence has released the instance lock; its cleanup has not run yet.
	cleanup := built.fenceWithdrawal()
	if cleanup == nil {
		t.Fatal("fence of an owning instance returned no cleanup")
	}
	if err := built.factory.Admit(built.key, 0x33, 0x36); err != nil {
		t.Fatal(err)
	}
	second := ownedFlowHandle("epoch:second", "2")
	host.hub.current = second
	if err := host.bind(flow, 0x33, 0x36, second, lentFlowQualification(second, "binding:second", 0x33)); err != nil {
		t.Fatal(err)
	}
	assertSteppedRefresh(t, built.RunRefreshStep, "discovery")
	wire.drainRequests()
	clock.Add(int64(time.Hour))
	assertLentFlowRead(t, built, wire)
	assertLentFlowFact(t, built, host.hub, second, "binding:second", 50, "32315")
	live := built.ownedFlow.hub.Load()
	batches := len(host.hub.batches)

	cleanup()
	if len(host.hub.batches) != batches || built.ownedFlow.hub.Load() != live || live.retired.Load() {
		t.Fatalf("the late fence cleanup reached the newer binding: %+v", host.hub.batches[batches:])
	}
	assertLentFlowFact(t, built, host.hub, second, "binding:second", 50, "32315")
	clock.Add(int64(time.Hour))
	assertLentFlowRead(t, built, wire)
	assertLentFlowFact(t, built, host.hub, second, "binding:second", 50, "32315")
}

// A fence taken while no source is admitted has nothing of a later generation to clean up: its late
// cleanup must not match the binding of an admission bound afterwards, whose own Stop the hub rejected.
func TestOwnedBoilerFlowLateFenceWithoutAdmissionNeverReachesAFutureGeneration(t *testing.T) {
	x := newOwnedFlowStoppedFixture(t, "late-fence-no-admission")
	built, host, wire, clock := x.run.built, x.host, x.factory.wire(0), x.factory.clock
	if err := x.flow.Withdraw(); err != nil {
		t.Fatal(err)
	}
	assertLentFlowAbsent(t, built, host.hub)
	// The first fence ends the admission with nothing bound; the second one finds no admission at all.
	built.FenceWithdrawal()
	cleanup := built.fenceWithdrawal()
	if cleanup == nil {
		t.Fatal("fence of an owning instance returned no cleanup")
	}
	if err := built.factory.Admit(built.key, 0x33, 0x36); err != nil {
		t.Fatal(err)
	}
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

	// The later generation's Stop cancels it and the hub rejects the withdrawal of its fact.
	hubDown := errors.New("hub rejected the withdrawal")
	host.hub.beginErr = hubDown
	if report := built.Stop(context.Background()); report.Confirmed || !errors.Is(report.Err, hubDown) {
		t.Fatalf("Stop = %+v, want the rejected withdrawal reported", report)
	}
	host.hub.beginErr = nil
	batches, calls := len(host.hub.batches), host.calls.Load()

	cleanup()
	if len(host.hub.batches) != batches || host.calls.Load() != calls {
		t.Fatalf("the late fence cleanup reached the hub for a later generation: %+v", host.hub.batches[batches:])
	}
	if live.retired.Load() || built.ownedFlow.hub.Load() != live || len(host.hub.state.Facts) != 1 {
		t.Fatal("the late fence cleanup took the later generation's fact or callbacks")
	}
	if _, err := x.factory.Construct(context.Background(), x.run.plan); !errors.Is(err, hubDown) {
		t.Fatalf("same-key construction after the late cleanup = %v, want the pending withdrawal", err)
	}
	if err := x.flow.Withdraw(); err != nil {
		t.Fatalf("explicit retry = %v", err)
	}
	if len(host.hub.batches) != batches+1 || !equalCandidates(host.hub.batches[batches].FactWithdrawals, "candidate:boiler-flow:binding:second") {
		t.Fatalf("retry did not withdraw the later fact: %+v", host.hub.batches[batches:])
	}
	x.assertSettled(t)
}

// A fence taken when no source is admitted but an ended binding still holds its rejected withdrawal
// does clean up that very binding.
func TestOwnedBoilerFlowLateFenceCleansAnAlreadyEndedBinding(t *testing.T) {
	x := newOwnedFlowStoppedFixture(t, "late-fence-ended")
	built, host := x.run.built, x.host
	hubDown := errors.New("hub rejected the withdrawal")
	host.hub.beginErr = hubDown
	batches := len(host.hub.batches)
	built.FenceWithdrawal()
	if x.live.retired.Load() || len(host.hub.state.Facts) != 1 || len(host.hub.batches) != batches {
		t.Fatal("a rejected fence withdrawal lost the fact or its callbacks")
	}
	// No admission is current any more; the earlier binding is still there.
	cleanup := built.fenceWithdrawal()
	if cleanup == nil {
		t.Fatal("fence of an owning instance returned no cleanup")
	}
	host.hub.beginErr = nil
	cleanup()
	if len(host.hub.batches) != batches+1 || !equalCandidates(host.hub.batches[batches].FactWithdrawals, "candidate:boiler-flow:binding:first") {
		t.Fatalf("the second fence did not withdraw the pending fact: %+v", host.hub.batches[batches:])
	}
	if report := built.Stop(context.Background()); !report.Confirmed || report.Err != nil {
		t.Fatalf("Stop after the cleanup = %+v", report)
	}
	x.assertSettled(t)
}

func equalCandidates(got []semreg.CandidateID, want ...semreg.CandidateID) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func TestOwnedBoilerFlowSuppressesTheUnqualifiedFact(t *testing.T) {
	factory := newOwnedFlowFactory(t)
	run := factory.start("unqualified")
	built, wire, clock := run.built, factory.wire(0), factory.clock
	first := ownedFlowHandle("epoch:first", "1")
	host := newOwnedFlowHost(first)
	assertSteppedRefresh(t, built.RunRefreshStep, "discovery")
	wire.drainRequests()
	wire.replyMode.Store(2)
	flow := openOwnedFlow(t, run)
	if err := host.bind(flow, 0x31, 0, first, ""); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		clock.Add(int64(time.Hour))
		assertLentFlowRead(t, built, wire)
		assertLentFlowAbsent(t, built, host.hub)
	}
	assertOwnedFlowSilent(t, host, 0)
	// A qualified binding of the same start then publishes the same reading.
	if err := host.bind(flow, 0x31, 0, first, lentFlowQualification(first, "binding:first", 0x31)); err != nil {
		t.Fatal(err)
	}
	clock.Add(int64(time.Hour))
	assertLentFlowRead(t, built, wire)
	assertLentFlowFact(t, built, host.hub, first, "binding:first", 50, "32315")
	// An unusable reading of the qualified binding withdraws and withholds the fact.
	clock.Add(int64(time.Hour))
	wire.replyMode.Store(1)
	assertLentFlowRead(t, built, wire)
	assertLentFlowAbsent(t, built, host.hub)
}

func TestOwnedBoilerFlowRejectsInvalidAuthorityWithoutEffect(t *testing.T) {
	factory := newOwnedFlowFactory(t)
	run := factory.start("invalid")
	built, wire, clock := run.built, factory.wire(0), factory.clock
	first := ownedFlowHandle("epoch:first", "1")
	host := newOwnedFlowHost(first)
	assertSteppedRefresh(t, built.RunRefreshStep, "discovery")
	wire.drainRequests()
	wire.replyMode.Store(2)
	flow := openOwnedFlow(t, run)
	qualification := lentFlowQualification(first, "binding:first", 0x31)
	if err := host.bind(flow, 0x31, 0, first, qualification); err != nil {
		t.Fatal(err)
	}
	live := built.ownedFlow.hub.Load()
	var typedNil *lentFlowHandle
	mutated := func(field string, value any) string {
		doc := map[string]any{}
		if err := json.Unmarshal([]byte(qualification), &doc); err != nil {
			t.Fatal(err)
		}
		doc["Identity"].(map[string]any)[field] = value
		out, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	for _, tc := range []struct {
		name              string
		source, companion byte
		handle            any
		qualification     string
		dropCallback      int
	}{
		{"nil handle", 0x31, 0, nil, qualification, -1},
		{"typed nil handle", 0x31, 0, typedNil, qualification, -1},
		{"foreign handle type", 0x31, 0, "source:synthetic-boiler", qualification, -1},
		{"malformed qualification", 0x31, 0, first, "{", -1},
		{"qualification Source", 0x31, 0, first, mutated("Source", "source:other-boiler"), -1},
		{"qualification Epoch", 0x31, 0, first, mutated("Epoch", "epoch:other"), -1},
		{"qualification Generation", 0x31, 0, first, mutated("Generation", "2"), -1},
		{"qualification Initiator", 0x31, 0, first, mutated("Initiator", 0x33), -1},
		{"observed source", 0x33, 0, first, mutated("Initiator", 0x33), -1},
		{"observed companion", 0x31, 0x36, first, qualification, -1},
		{"missing declare", 0x31, 0, first, qualification, 0},
		{"missing begin", 0x31, 0, first, qualification, 1},
		{"missing readAdmitted", 0x31, 0, first, qualification, 2},
		{"missing snapshot", 0x31, 0, first, qualification, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			callbacks := ownedFlowCallbacks{host.declare, host.begin, host.readAdmitted, host.snapshot}
			callbacks.drop(tc.dropCallback)
			if err := callbacks.bind(flow, tc.source, tc.companion, tc.handle, tc.qualification); err == nil {
				t.Fatal("accepted")
			}
			if built.ownedFlow.hub.Load() != live || live.retired.Load() {
				t.Fatal("a refused binding disturbed the live one")
			}
		})
	}
	// The refusals left the original binding publishing.
	clock.Add(int64(time.Hour))
	assertLentFlowRead(t, built, wire)
	assertLentFlowFact(t, built, host.hub, first, "binding:first", 50, "32315")
	if run.built.admissionState != "active" || len(run.transitions)+len(run.notices) != 0 {
		t.Fatal("a refusal changed the admission")
	}
}

func TestOwnedBoilerFlowNeverReadmitsAWithdrawnOrSupersededSource(t *testing.T) {
	factory := newOwnedFlowFactory(t)
	run := factory.start("withdrawn")
	built, wire, clock := run.built, factory.wire(0), factory.clock
	first := ownedFlowHandle("epoch:first", "1")
	host := newOwnedFlowHost(first)
	assertSteppedRefresh(t, built.RunRefreshStep, "discovery")
	wire.drainRequests()
	wire.replyMode.Store(2)
	flow := openOwnedFlow(t, run)
	qualification := lentFlowQualification(first, "binding:first", 0x31)
	if err := host.bind(flow, 0x31, 0, first, qualification); err != nil {
		t.Fatal(err)
	}
	assertLentFlowRead(t, built, wire)
	assertLentFlowFact(t, built, host.hub, first, "binding:first", 50, "32315")

	before := len(host.hub.batches)
	if err := built.factory.Withdraw(built.key); err != nil {
		t.Fatal(err)
	}
	assertLentFlowAbsent(t, built, host.hub)
	if len(host.hub.batches) != before+1 {
		t.Fatalf("withdrawal batches = %+v", host.hub.batches[before:])
	}
	refusals := host.calls.Load()
	if err := host.bind(flow, 0x31, 0, first, qualification); err == nil {
		t.Fatal("bound to a withdrawn admission")
	}
	if built.admissionState != "" || built.acquired.RetainedView().BoilerStatus().State.FlowTemperatureC != nil {
		t.Fatal("the refused binding readmitted the source")
	}
	assertAdmissionBlocksDiscovery(t, built, nil)
	if requests := wire.drainRequests(); len(requests) != 0 || host.calls.Load() != refusals || len(host.hub.batches) != before+1 {
		t.Fatalf("withdrawn instance read %v or published", requests)
	}

	// A new admission with other addresses supersedes the observed ones; only the new ones may bind.
	if err := built.factory.Admit(built.key, 0x33, 0x36); err != nil {
		t.Fatal(err)
	}
	if err := host.bind(flow, 0x31, 0, first, qualification); err == nil {
		t.Fatal("bound the superseded source")
	}
	if err := host.bind(flow, 0x33, 0, first, lentFlowQualification(first, "binding:first", 0x33)); err == nil {
		t.Fatal("bound the superseded companion")
	}
	second := ownedFlowHandle("epoch:second", "2")
	host.hub.current = second
	if err := host.bind(flow, 0x33, 0x36, second, lentFlowQualification(second, "binding:second", 0x33)); err != nil {
		t.Fatal(err)
	}
	assertSteppedRefresh(t, built.RunRefreshStep, "discovery")
	wire.drainRequests()
	clock.Add(int64(time.Hour))
	assertLentFlowRead(t, built, wire)
	assertLentFlowFact(t, built, host.hub, second, "binding:second", 50, "32315")

	// A newer admission ends the binding; the host must bind again for it.
	if err := built.factory.Admit(built.key, 0x33, 0x36); err != nil {
		t.Fatal(err)
	}
	assertLentFlowAbsent(t, built, host.hub)
	clock.Add(int64(time.Hour))
	assertSteppedRefresh(t, built.RunRefreshStep, "discovery")
	wire.drainRequests()
	assertLentFlowRead(t, built, wire)
	// Until the host binds again the instance reads and publishes the flow as one without a hub does.
	if len(host.hub.state.Facts) != 0 {
		t.Fatalf("flow facts published without a binding: %+v", host.hub.state.Facts)
	}
	assertLegacyFlow(t, built, 50)

	// Fencing the owner without a supervisor callback leaves nothing to bind to.
	built.FenceWithdrawal()
	if err := host.bind(flow, 0x33, 0x36, second, lentFlowQualification(second, "binding:second", 0x33)); err == nil {
		t.Fatal("bound a fenced admission")
	}
}

func TestOwnedBoilerFlowEndsWithStopAndNeverReachesASuccessor(t *testing.T) {
	factory := newOwnedFlowFactory(t)
	run := factory.start("successor")
	built, wire := run.built, factory.wire(0)
	first := ownedFlowHandle("epoch:first", "1")
	host := newOwnedFlowHost(first)
	assertSteppedRefresh(t, built.RunRefreshStep, "discovery")
	wire.drainRequests()
	wire.replyMode.Store(2)
	flow := openOwnedFlow(t, run)
	if err := host.bind(flow, 0x31, 0, first, lentFlowQualification(first, "binding:first", 0x31)); err != nil {
		t.Fatal(err)
	}
	assertLentFlowRead(t, built, wire)
	assertLentFlowFact(t, built, host.hub, first, "binding:first", 50, "32315")
	predecessor := built.ownedFlow.hub.Load()
	predecessorFence := host.hub.onControl

	if report := built.Stop(context.Background()); !report.Confirmed || report.Err != nil {
		t.Fatalf("Stop = %+v", report)
	}
	if len(host.hub.batches) != 2 || !equalCandidates(host.hub.batches[1].FactWithdrawals, "candidate:boiler-flow:binding:first") {
		t.Fatalf("stop did not withdraw the fact: %+v", host.hub.batches)
	}
	assertLentFlowAbsent(t, built, host.hub)
	if !predecessor.retired.Load() || built.ownedFlow.hub.Load() != nil {
		t.Fatal("stop left the binding live")
	}
	calls := host.calls.Load()
	if err := host.bind(flow, 0x31, 0, first, lentFlowQualification(first, "binding:first", 0x31)); err == nil {
		t.Fatal("bound a stopped start")
	}
	if err := flow.Withdraw(); err == nil {
		t.Fatal("withdrew through a stopped start")
	}
	if _, err := built.factory.OwnedBoilerFlow(built.key); err == nil {
		t.Fatal("opened a binding on a stopped instance")
	}
	if host.calls.Load() != calls {
		t.Fatal("a stopped start reached the host")
	}

	// The successor of the same key starts clean; the predecessor's flow never reaches it.
	successor := factory.successor(run)
	factory.startRun(successor)
	second := ownedFlowHandle("epoch:second", "2")
	nextHost := newOwnedFlowHost(second)
	nextWire := factory.wire(1)
	assertSteppedRefresh(t, successor.built.RunRefreshStep, "discovery")
	nextWire.drainRequests()
	nextWire.replyMode.Store(2)
	if err := host.bind(flow, 0x31, 0, first, lentFlowQualification(first, "binding:first", 0x31)); err == nil {
		t.Fatal("the predecessor's flow bound the successor")
	}
	if err := flow.Withdraw(); err == nil {
		t.Fatal("the predecessor's flow withdrew the successor")
	}
	nextFlow := openOwnedFlow(t, successor)
	if err := nextHost.bind(nextFlow, 0x31, 0, second, lentFlowQualification(second, "binding:second", 0x31)); err != nil {
		t.Fatal(err)
	}
	assertLentFlowRead(t, successor.built, nextWire)
	assertLentFlowFact(t, successor.built, nextHost.hub, second, "binding:second", 50, "32315")
	// The predecessor's callbacks stay out of the successor's host and binding.
	if err := predecessor.Declare(owner.BoilerThermalAssetSpec{AssetID: "asset:synthetic-boiler", SourceID: first.source}); !errors.Is(err, errOwnedBoilerFlowRetired) {
		t.Fatalf("predecessor declare = %v", err)
	}
	if _, err := predecessor.Begin(first, "asset:synthetic-boiler"); !errors.Is(err, errOwnedBoilerFlowRetired) {
		t.Fatalf("predecessor begin = %v", err)
	}
	if err := predecessorFence(lentFlowFence(host.hub.state.AssetID, first)); err != nil {
		t.Fatal(err)
	}
	assertLentFlowFact(t, successor.built, nextHost.hub, second, "binding:second", 50, "32315")
	if host.calls.Load() != calls || len(nextHost.hub.batches) != 1 {
		t.Fatal("the predecessor reached the successor")
	}
}

func TestOwnedBoilerFlowKeysAreIndependent(t *testing.T) {
	factory := newOwnedFlowFactory(t)
	left, right := factory.start("left"), factory.start("right")
	leftWire, rightWire := factory.wire(0), factory.wire(1)
	leftHandle, rightHandle := ownedFlowHandle("epoch:left", "1"), ownedFlowHandle("epoch:right", "1")
	leftHost, rightHost := newOwnedFlowHost(leftHandle), newOwnedFlowHost(rightHandle)
	for _, side := range []struct {
		run  *ownedFlowRun
		wire *lentFlowWire
	}{{left, leftWire}, {right, rightWire}} {
		assertSteppedRefresh(t, side.run.built.RunRefreshStep, "discovery")
		side.wire.drainRequests()
		side.wire.replyMode.Store(2)
	}
	if _, err := factory.OwnedBoilerFlow("unplanned"); err == nil {
		t.Fatal("opened a binding for an unplanned key")
	}
	leftFlow, rightFlow := openOwnedFlow(t, left), openOwnedFlow(t, right)
	if err := leftHost.bind(leftFlow, 0x31, 0, leftHandle, lentFlowQualification(leftHandle, "binding:left", 0x31)); err != nil {
		t.Fatal(err)
	}
	assertLentFlowRead(t, right.built, rightWire)
	assertLegacyFlow(t, right.built, 50)
	assertOwnedFlowNoHostCalls(t, rightHost)
	if err := rightHost.bind(rightFlow, 0x31, 0, rightHandle, lentFlowQualification(rightHandle, "binding:right", 0x31)); err != nil {
		t.Fatal(err)
	}
	factory.clock.Add(int64(time.Hour))
	assertLentFlowRead(t, left.built, leftWire)
	assertLentFlowRead(t, right.built, rightWire)
	assertLentFlowFact(t, left.built, leftHost.hub, leftHandle, "binding:left", 50, "32315")
	assertLentFlowFact(t, right.built, rightHost.hub, rightHandle, "binding:right", 50, "32315")

	rightBatches := len(rightHost.hub.batches)
	if err := leftFlow.Withdraw(); err != nil {
		t.Fatal(err)
	}
	assertLentFlowAbsent(t, left.built, leftHost.hub)
	assertLentFlowFact(t, right.built, rightHost.hub, rightHandle, "binding:right", 50, "32315")
	if report := left.built.Stop(context.Background()); !report.Confirmed || report.Err != nil {
		t.Fatalf("Stop = %+v", report)
	}
	if err := rightHost.bind(rightFlow, 0x31, 0, rightHandle, lentFlowQualification(rightHandle, "binding:right", 0x31)); err != nil {
		t.Fatalf("stopping another key ended this one: %v", err)
	}
	if len(rightHost.hub.batches) != rightBatches+1 {
		t.Fatalf("right host batches = %d, want %d", len(rightHost.hub.batches), rightBatches+1)
	}
	if err := leftHost.bind(leftFlow, 0x31, 0, leftHandle, lentFlowQualification(leftHandle, "binding:left", 0x31)); err == nil {
		t.Fatal("bound a stopped key")
	}
}

func TestOwnedBoilerFlowFailsClosedWithoutAdmission(t *testing.T) {
	t.Run("start cancelled before admission", func(t *testing.T) {
		factory := newOwnedFlowFactory(t)
		run := factory.construct("cancelled")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := run.built.Start(ctx, newIndexedSession(run.built.key)); !errors.Is(err, context.Canceled) {
			t.Fatalf("Start = %v, want cancellation", err)
		}
		if _, err := factory.OwnedBoilerFlow(run.built.key); err == nil {
			t.Fatal("opened a binding on a cancelled start")
		}
		if len(run.notices)+len(run.transitions) != 0 {
			t.Fatal("a cancelled start reported admission")
		}
	})
	t.Run("host admitted instance before its admission", func(t *testing.T) {
		factory := newOwnedFlowFactory(t)
		run := factory.construct("manual")
		awaitFactoryAdmission(t, run.built)
		startSteppedPassFixture(t, run.built, newIndexedSession(run.built.key))
		first := ownedFlowHandle("epoch:first", "1")
		host := newOwnedFlowHost(first)
		flow := openOwnedFlow(t, run)
		qualification := lentFlowQualification(first, "binding:first", 0x31)
		if err := host.bind(flow, 0x31, 0, first, qualification); err == nil {
			t.Fatal("bound before any admission")
		}
		assertAdmissionBlocksDiscovery(t, run.built, nil)
		if requests := factory.wire(0).drainRequests(); len(requests) != 0 {
			t.Fatalf("unadmitted instance sent %v", requests)
		}
		assertOwnedFlowNoHostCalls(t, host)
		if err := run.built.factory.Admit(run.built.key, 0x31, 0); err != nil {
			t.Fatal(err)
		}
		if err := host.bind(flow, 0x31, 0, first, qualification); err != nil {
			t.Fatal(err)
		}
	})
}

func TestOwnedBoilerFlowStaysOutOfLentInstances(t *testing.T) {
	built, _, _ := newLentBoilerFlowFixture(t)
	if _, err := built.factory.OwnedBoilerFlow(built.key); err == nil {
		t.Fatal("opened an owned binding on a lent bus")
	}
	first := &lentFlowHandle{"source:synthetic-boiler", "epoch:first", "1"}
	host := newOwnedFlowHost(first)
	owned := newOwnedFlowFactory(t)
	run := owned.start("guard")
	if err := run.built.factory.AdmitLentBoilerFlow(run.built.key, 0x31, 0, first, "", host.declare, host.begin, host.readAdmitted, host.snapshot); err == nil {
		t.Fatal("the lent entry point accepted an owned bus")
	}
	assertOwnedFlowNoHostCalls(t, host)
}

func TestOwnedBoilerFlowAddsNoReadOrOperation(t *testing.T) {
	steps := []string{"discovery", "boiler_fast", "boiler_medium", "boiler_fast"}
	runSteps := func(bound bool) []string {
		factory := newOwnedFlowFactory(t)
		run := factory.start("bounded")
		wire := factory.wire(0)
		first := ownedFlowHandle("epoch:first", "1")
		host := newOwnedFlowHost(first)
		wire.replyMode.Store(2)
		if bound {
			flow := openOwnedFlow(t, run)
			if err := host.bind(flow, 0x31, 0, first, lentFlowQualification(first, "binding:first", 0x31)); err != nil {
				t.Fatal(err)
			}
		}
		var requests []string
		for _, step := range steps {
			factory.clock.Add(int64(time.Hour))
			assertSteppedRefresh(t, run.built.RunRefreshStep, step)
			requests = append(requests, wire.drainRequests()...)
		}
		if factory.openCount() != 1 || len(run.notices)+len(run.transitions) != 0 {
			t.Fatal("the run reopened the transport or reselected the source")
		}
		if bound && len(host.hub.batches) == 0 {
			t.Fatal("the bound run published nothing")
		}
		return requests
	}
	plain, bound := runSteps(false), runSteps(true)
	if fmt.Sprint(plain) != fmt.Sprint(bound) {
		t.Fatalf("a hub changed the polling pass:\nwithout %v\nwith    %v", plain, bound)
	}
}

func ownedFlowReply(mode *atomic.Int32) func(protocol.Frame) []byte {
	return func(frame protocol.Frame) []byte {
		switch {
		case frame.Primary == 0x07 && frame.Secondary == 0x04 && frame.Target == 0x08:
			return []byte{1, 'B', 'A', 'I', '0', '0', 1, 0, 1, 0}
		case frame.Primary == 0x07 && frame.Secondary == 0x04:
			return []byte{1, 'D', 'E', 'V', '0', '8', 1, 0, 1, 0}
		case frame.Primary == 0xb5 && frame.Secondary == 0x09 && bytes.Equal(frame.Data, []byte{0x0d, 0x18, 0}):
			if mode.Load() == 0 {
				return nil
			}
			return []byte{0x0d, 0x18, 0, 0x20, 3}
		case frame.Primary == 0xb5 && frame.Secondary == 0x09:
			return []byte{0, 0}
		case frame.Primary == 0xb5 && frame.Secondary == 0x24 && len(frame.Data) == 6:
			return []byte{0, frame.Data[3], frame.Data[2], frame.Data[4], frame.Data[5], 0, 0, 0, 0}
		}
		return []byte{}
	}
}

func constructOwnedDelayedFlow(t *testing.T, clock *atomic.Int64, reply func(protocol.Frame) []byte) *instance {
	t.Helper()
	wire := &retainedCallsWire{reply: reply}
	devices := registry.NewDeviceRegistry(nil)
	devices.Register(registry.DeviceInfo{Address: 0x08, DeviceID: "BAI"})
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{Bus: protocol.NewBus(wire, protocol.BusConfig{}, 0), Transport: wire, Registry: devices}, nil
	})
	plans, err := factory.Plan(semdriver.Config{
		Instance: "delayed", Enabled: true, Transport: json.RawMessage(`{"protocol":"tcp-plain","scan_source_auto":true}`),
		Options: json.RawMessage(`{"scan":true,"startup_probe_targets":[8]}`),
	})
	if err != nil || len(plans) != 1 {
		t.Fatalf("Plan: %v, %v", plans, err)
	}
	built := constructHeld(t, factory, plans[0])
	built.HoldPolling()
	start := time.Date(2040, time.January, 1, 0, 0, 0, 0, time.UTC)
	built.SetPollTiming(func() time.Time { return start.Add(time.Duration(clock.Load())) }, func(context.Context, time.Duration) bool { return true })
	t.Cleanup(func() { assertSubstrateStop(t, built) })
	return built
}

func countOwnedFlowReads(frames []string) int {
	count := 0
	for _, frame := range frames {
		if frame == "7f>08 b509:0d1800" {
			count++
		}
	}
	return count
}

func TestOwnedBoilerFlowFollowsDelayedActiveProbe(t *testing.T) {
	mode, clock := new(atomic.Int32), new(atomic.Int64)
	mode.Store(2)
	built := constructOwnedDelayedFlow(t, clock, ownedFlowReply(mode))
	transitions, notices := observeAdmissionFlow(t, built)
	rebuilding, resume := make(chan struct{}), make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(resume)
		}
	}()
	if err := built.factory.AttachStartupScanRebuild(built.key, func() error {
		close(rebuilding)
		<-resume
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	startSteppedPassFixture(t, built, newIndexedSession(built.key))
	receiveAdmissionEvent(t, transitions, admissionTransition{"pending", 0x7f, 0x84, "active_probe_pending"})
	waitStartupSignal(t, rebuilding, "probe result held at rebuild")

	// Start returned and the host decided; the driver has not admitted a source yet.
	first := ownedFlowHandle("epoch:first", "1")
	host := newOwnedFlowHost(first)
	flow, err := built.factory.OwnedBoilerFlow(built.key)
	if err != nil {
		t.Fatal(err)
	}
	qualification := lentFlowQualification(first, "binding:first", 0x7f)
	if err := host.bind(flow, 0x7f, 0x84, first, qualification); err == nil {
		t.Fatal("bound while the probe was pending")
	}
	assertAdmissionBlocksDiscovery(t, built, nil)
	if frames := retainedCallsFrames(built); countOwnedFlowReads(frames) != 0 || len(notices) != 0 {
		t.Fatalf("pending admission read the flow or notified: %v", frames)
	}
	assertOwnedFlowNoHostCalls(t, host)

	close(resume)
	released = true
	receiveAdmissionEvent(t, transitions, admissionTransition{"active", 0x7f, 0x84, "active_probe_passed"})
	receiveAdmissionEvent(t, notices, admissionNotice{0x7f, 0x84, "source_selection_warmup"})
	waitStartupSignal(t, built.scanSignals.ActiveProbePassed, "active probe")
	// The host binds after the admission was delayed; reads made before it are not published.
	assertSteppedRefresh(t, built.RunRefreshStep, "discovery")
	retainedCallsFrames(built)
	assertSteppedRefresh(t, built.RunRefreshStep, "boiler_fast")
	if got := countOwnedFlowReads(retainedCallsFrames(built)); got != 1 {
		t.Fatalf("expected one flow read without a hub, got %d", got)
	}
	assertLegacyFlow(t, built, 50)
	assertOwnedFlowNoHostCalls(t, host)
	if err := host.bind(flow, 0x7f, 0x84, first, qualification); err != nil {
		t.Fatal(err)
	}
	if len(transitions)+len(notices) != 0 {
		t.Fatal("binding repeated an admission report")
	}
	retainedCallsFrames(built)
	assertSteppedRefresh(t, built.RunRefreshStep, "boiler_fast")
	if got := countOwnedFlowReads(retainedCallsFrames(built)); got != 0 {
		t.Fatalf("binding caused %d flow reads", got)
	}
	assertLentFlowAbsent(t, built, host.hub)
	clock.Add(int64(time.Hour))
	assertSteppedRefresh(t, built.RunRefreshStep, "boiler_fast")
	if got := countOwnedFlowReads(retainedCallsFrames(built)); got != 1 {
		t.Fatalf("expected one flow read, got %d", got)
	}
	assertLentFlowFact(t, built, host.hub, first, "binding:first", 50, "32315")
	before := len(host.hub.batches)
	if err := built.factory.Withdraw(built.key); err != nil {
		t.Fatal(err)
	}
	assertLentFlowAbsent(t, built, host.hub)
	if len(host.hub.batches) != before+1 {
		t.Fatalf("withdrawal batches = %+v", host.hub.batches[before:])
	}
	if err := host.bind(flow, 0x7f, 0x84, first, qualification); err == nil {
		t.Fatal("bound a withdrawn admission")
	}
}

func TestOwnedBoilerFlowRefusesAFailedActiveProbe(t *testing.T) {
	built := constructOwnedDelayedFlow(t, new(atomic.Int64), func(protocol.Frame) []byte { return nil })
	transitions, notices := observeAdmissionFlow(t, built)
	startSteppedPassFixture(t, built, newIndexedSession(built.key))
	receiveAdmissionEvent(t, transitions, admissionTransition{"pending", 0x7f, 0x84, "active_probe_pending"})
	receiveAdmissionEvent(t, transitions, admissionTransition{"degraded", 0x7f, 0x84, "active_probe_failed"})
	first := ownedFlowHandle("epoch:first", "1")
	host := newOwnedFlowHost(first)
	flow, err := built.factory.OwnedBoilerFlow(built.key)
	if err != nil {
		t.Fatal(err)
	}
	if err := host.bind(flow, 0x7f, 0x84, first, lentFlowQualification(first, "binding:first", 0x7f)); err == nil {
		t.Fatal("bound after the active probe failed")
	}
	assertAdmissionBlocksDiscovery(t, built, nil)
	if frames := retainedCallsFrames(built); countOwnedFlowReads(frames) != 0 || len(notices) != 0 {
		t.Fatalf("degraded source read the flow or notified admission: %v", frames)
	}
	assertOwnedFlowNoHostCalls(t, host)
	if len(host.hub.batches) != 0 || built.ownedFlow.hub.Load() != nil {
		t.Fatal("failure left a binding or a publication")
	}
}
