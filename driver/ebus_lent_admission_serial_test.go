package driver

import (
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

// lentFlowSerialHub wraps a lentFlowHub so that one hub call can be held, and so that each transaction
// is attributed to the handle it was begun for. Its calls are serialized by the admission protocol under
// test; the gate is the only synchronization the test adds.
type lentFlowSerialHub struct {
	*lentFlowHub
	gate    chan struct{}
	entered chan struct{}
	armed   atomic.Bool
	once    sync.Once
}

func (h *lentFlowSerialHub) open() { h.once.Do(func() { close(h.gate) }) }

func (h *lentFlowSerialHub) begin(handle any, asset semreg.AssetID) (any, error) {
	if h.armed.Load() {
		h.entered <- struct{}{}
		<-h.gate
	}
	if typed, ok := handle.(*lentFlowHandle); ok {
		h.current = typed
	}
	return h.lentFlowHub.begin(handle, asset)
}

func admitLentFlowSerial(built *instance, hub *lentFlowSerialHub, handle *lentFlowHandle, binding semreg.NativeBindingID) error {
	return built.factory.AdmitLentBoilerFlow(built.key, 0x31, 0x15, handle, lentFlowQualification(handle, binding, 0x31),
		hub.declare, hub.begin, hub.readAdmitted, hub.snapshot)
}

func assertNoneWithin(t *testing.T, what string, done <-chan error, entered <-chan struct{}) {
	t.Helper()
	select {
	case err := <-done:
		t.Fatalf("%s finished (%v) while the earlier admission change was in progress", what, err)
	case <-entered:
		t.Fatalf("%s reached the hub while the earlier admission change was in progress", what)
	case <-time.After(200 * time.Millisecond):
	}
}

func newLentSerialFixture(t *testing.T) (*instance, *lentFlowWire, *atomic.Int64, *lentFlowSerialHub, *lentFlowHandle) {
	t.Helper()
	built, wire, clock := newLentBoilerFlowFixture(t)
	first := &lentFlowHandle{"source:synthetic-boiler", "epoch:first", "1"}
	hub := &lentFlowSerialHub{
		lentFlowHub: &lentFlowHub{current: first},
		gate:        make(chan struct{}), entered: make(chan struct{}, 4),
	}
	t.Cleanup(hub.open)
	wire.replyMode.Store(1)
	if err := admitLentFlowSerial(built, hub, first, "binding:first"); err != nil {
		t.Fatal(err)
	}
	assertSteppedRefresh(t, built.RunRefreshStep, "discovery")
	wire.drainRequests()
	clock.Add(int64(time.Hour))
	wire.replyMode.Store(2)
	assertLentFlowRead(t, built, wire)
	assertLentFlowFact(t, built, hub.lentFlowHub, first, "binding:first", 50, "32315")
	return built, wire, clock, hub, first
}

// A lent admission that overlaps a withdrawal between its suspension and the withdrawal of the fact
// waits for it: the withdrawal cannot clear the publisher the admission installs, so the admission
// that outlives both publishes, and the earlier fact is withdrawn exactly once.
func TestLentAdmitWaitsForAnOverlappingWithdrawal(t *testing.T) {
	built, wire, clock, hub, first := newLentSerialFixture(t)
	earlier := built.acquired.BoilerThermalAdmission()
	batches := len(hub.batches)

	suspended, release := make(chan struct{}), make(chan struct{})
	built.afterWithdrawSuspend = func() {
		close(suspended)
		<-release
	}
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	withdrawn := make(chan error, 1)
	go func() { withdrawn <- built.factory.Withdraw(built.key) }()
	receiveWithin(t, suspended, "the withdrawal's suspension")

	second := &lentFlowHandle{"source:synthetic-boiler", "epoch:second", "2"}
	admitted := make(chan error, 1)
	go func() { admitted <- admitLentFlowSerial(built, hub, second, "binding:second") }()
	assertNoneWithin(t, "the lent admission", admitted, hub.entered)

	close(release)
	if err := receiveWithin(t, withdrawn, "the withdrawal finishing"); err != nil {
		t.Fatalf("Withdraw = %v", err)
	}
	if err := receiveWithin(t, admitted, "the admission finishing"); err != nil {
		t.Fatalf("AdmitLentBoilerFlow = %v", err)
	}
	if len(hub.batches) != batches+1 || !reflect.DeepEqual(hub.batches[batches].FactWithdrawals, []semreg.CandidateID{"candidate:boiler-flow:binding:first"}) {
		t.Fatalf("the earlier fact was not withdrawn exactly once: %+v", hub.batches[batches:])
	}
	assertLentFlowAbsent(t, built, hub.lentFlowHub)
	now := built.acquired.BoilerThermalAdmission()
	if now == nil || now == earlier || now.Err() != nil || earlier.Err() == nil {
		t.Fatal("the live admission is not the one the later admission bound")
	}

	built.afterWithdrawSuspend = nil
	assertSteppedRefresh(t, built.RunRefreshStep, "discovery")
	wire.drainRequests()
	clock.Add(int64(time.Hour))
	wire.replyMode.Store(3)
	assertLentFlowRead(t, built, wire)
	assertLentFlowFact(t, built, hub.lentFlowHub, second, "binding:second", 25, "29815")
	if err := hub.onControl(lentFlowFence(hub.state.AssetID, first)); err != nil {
		t.Fatal(err)
	}
	assertLentFlowFact(t, built, hub.lentFlowHub, second, "binding:second", 25, "29815")

	// A later withdrawal withdraws what the admission published and leaves nothing live.
	if err := built.factory.Withdraw(built.key); err != nil {
		t.Fatal(err)
	}
	assertLentFlowAbsent(t, built, hub.lentFlowHub)
	assertAdmissionBlocksDiscovery(t, built, nil)
}

// A withdrawal that overlaps a lent admission in the hub waits for it and wins: nothing is published
// afterwards, the admission it ended is not live, and polling stays suspended.
func TestLentWithdrawWaitsForAnOverlappingAdmissionAndWins(t *testing.T) {
	built, wire, _, hub, _ := newLentSerialFixture(t)
	earlier := built.acquired.BoilerThermalAdmission()
	batches := len(hub.batches)

	second := &lentFlowHandle{"source:synthetic-boiler", "epoch:second", "2"}
	hub.armed.Store(true)
	admitted := make(chan error, 1)
	go func() { admitted <- admitLentFlowSerial(built, hub, second, "binding:second") }()
	receiveWithin(t, hub.entered, "the admission reaching the hub")
	withdrawn := make(chan error, 1)
	go func() { withdrawn <- built.factory.Withdraw(built.key) }()
	assertNoneWithin(t, "the withdrawal", withdrawn, hub.entered)

	hub.armed.Store(false)
	hub.open()
	if err := receiveWithin(t, admitted, "the admission finishing"); err != nil {
		t.Fatalf("AdmitLentBoilerFlow = %v", err)
	}
	if err := receiveWithin(t, withdrawn, "the withdrawal finishing"); err != nil {
		t.Fatalf("Withdraw = %v", err)
	}
	if len(hub.batches) != batches+1 || !reflect.DeepEqual(hub.batches[batches].FactWithdrawals, []semreg.CandidateID{"candidate:boiler-flow:binding:first"}) {
		t.Fatalf("the earlier fact was not withdrawn exactly once: %+v", hub.batches[batches:])
	}
	assertLentFlowAbsent(t, built, hub.lentFlowHub)
	if now := built.acquired.BoilerThermalAdmission(); now != nil && now.Err() == nil {
		t.Fatal("an admission stayed live after the withdrawal that followed it")
	}
	if earlier.Err() == nil {
		t.Fatal("the earlier admission is still live")
	}
	assertAdmissionBlocksDiscovery(t, built, nil)
	if requests := wire.drainRequests(); len(requests) != 0 {
		t.Fatalf("suspended instance read the bus: %v", requests)
	}
}
