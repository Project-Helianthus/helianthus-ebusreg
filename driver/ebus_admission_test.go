package driver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

func TestFactoryAdmissionAllowsCachePreloadBeforePolling(t *testing.T) {
	snapshot, ok := output.NewSemanticCacheStore("vaillant/owner/testdata/semantic_cache_seed.json", t.Logf).Load()
	if !ok {
		t.Fatal("failed to read cache seed")
	}
	path := filepath.Join(t.TempDir(), "semantic.json")
	if err := output.NewSemanticCacheStore(path, t.Logf).Save(snapshot); err != nil {
		t.Fatal(err)
	}
	built, wire := newAdmissionFixture(t, semanticCacheOptions(t, path))
	sink := &admissionCacheSink{}
	if err := built.factory.AttachHostSink(built.key, sink); err != nil {
		t.Fatal(err)
	}
	awaitFactoryAdmission(t, built)
	startSteppedPassFixture(t, built, newIndexedSession(built.key))
	assertSeededSemanticView(t, built.acquired.RetainedView())
	if sink.cachedDHW == nil || sink.cachedDHW.State.CurrentTempC == nil || *sink.cachedDHW.State.CurrentTempC != 45.5 {
		t.Fatalf("Start delivered cache hot water %v", sink.cachedDHW)
	}
	select {
	case <-wire.requested:
		t.Fatal("background polling sent a request before Admit")
	case <-time.After(100 * time.Millisecond):
	}

	admitFactoryInstance(t, built, 0x10, 0x15)
	select {
	case <-wire.requested:
	case <-time.After(5 * time.Second):
		t.Fatal("background polling did not resume after Admit")
	}
	assertAdmissionRequests(t, wire.drainFrames(), 0x10, 0x08, 0x15)
}

func TestFactoryAdmissionWithdrawsAndRebindsRecordedRequests(t *testing.T) {
	built, wire := newAdmissionFixture(t, nil)
	awaitFactoryAdmission(t, built)
	built.HoldPolling()
	built.SetPollTiming(nil, func(context.Context, time.Duration) bool { return true })
	startSteppedPassFixture(t, built, newIndexedSession(built.key))
	assertAdmissionBlocksDiscovery(t, built, wire)

	admitFactoryInstance(t, built, 0x10, 0x15)
	runAdmissionDiscovery(t, built)
	assertAdmissionRequests(t, wire.drainFrames(), 0x10, 0x08, 0x15)
	if err := built.factory.Withdraw(built.key); err != nil {
		t.Fatal(err)
	}
	assertAdmissionBlocksDiscovery(t, built, wire)

	admitFactoryInstance(t, built, 0x33, 0x08)
	runAdmissionDiscovery(t, built)
	assertAdmissionRequests(t, wire.drainFrames(), 0x33, 0x15, 0x08)
}

func TestFactoryAdmissionRestartsRuntimeRevalidation(t *testing.T) {
	const oldSource, oldCompanion, target = 0x31, 0x36, 0x46
	for _, withdraw := range []bool{false, true} {
		for _, pair := range [][2]byte{{oldSource, oldCompanion}, {0x33, oldCompanion}, {oldSource, 0x38}, {0x33, 0x38}} {
			source, companion := pair[0], pair[1]
			t.Run(fmt.Sprintf("withdraw=%t/source=%02x/companion=%02x", withdraw, source, companion), func(t *testing.T) {
				built := constructAdmissionFlow(t, `{"protocol":"tcp-plain","scan_source":49,"companion_target":54}`,
					`{"startup_source_override":49}`, nil, func(frame protocol.Frame) []byte {
						return revalidationReply(frame).Data
					})
				entered, release := make(chan struct{}), make(chan struct{})
				releaseWorker := sync.OnceFunc(func() { close(release) })
				defer releaseWorker()
				upserts := make(chan KnownBusMember, 4)
				hook := &revalidationHookFixture{
					self: make(chan RuntimeBusSelf, 4), members: []KnownBusMember{{Addr: target}},
					onState: sync.OnceFunc(func() {
						close(entered)
						<-release
					}),
					onUpsert: func(member KnownBusMember) { upserts <- member },
				}
				if err := built.factory.AttachRuntimeState(built.key, hook); err != nil {
					t.Fatal(err)
				}
				startSteppedPassFixture(t, built, newIndexedSession(built.key))
				waitStartupSignal(t, entered, "first worker in runtime hook")
				assertRuntimeBusSelf(t, hook, oldSource, nil, StartupSourceExplicitValidateOnly)
				previous := built.revalidationDone
				if withdraw {
					if err := built.factory.Withdraw(built.key); err != nil {
						t.Fatal(err)
					}
				}
				admitFactoryInstance(t, built, source, companion)
				current := built.revalidationDone
				if current == nil || current == previous {
					t.Fatal("successor admission did not install its own worker")
				}
				if frames := retainedCallsFrames(built); len(frames) != 0 || len(hook.self) != 0 {
					t.Fatalf("successor started before the first worker retired: %v", frames)
				}
				releaseWorker()
				waitStartupSignal(t, previous, "retired runtime worker")
				assertRuntimeBusSelf(t, hook, source, &companion, runtimeHostAdmission)
				select {
				case member := <-upserts:
					if member.Addr != target {
						t.Fatalf("successor updated unexpected member %+v", member)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("successor did not revalidate the recorded target")
				}
				assertSubstrateStop(t, built)
				waitStartupSignal(t, current, "stopped successor worker")
				assertAdmissionRejected(t, built.factory, built.key)
				want := []string{fmt.Sprintf("%02x>%02x 0704:", source, target)}
				if frames := retainedCallsFrames(built); !slices.Equal(frames, want) ||
					built.revalidationDone != current || len(hook.self) != 0 || len(upserts) != 0 {
					t.Fatalf("retired or duplicate worker ran: sends=%v, want=%v", frames, want)
				}
			})
		}
	}
}

func TestFactoryAdmissionLeavesInitialHostRevalidationWithHost(t *testing.T) {
	built, wire := newAdmissionFixture(t, nil)
	awaitFactoryAdmission(t, built)
	built.HoldPolling()
	hook := &revalidationHookFixture{self: make(chan RuntimeBusSelf, 1), members: []KnownBusMember{{Addr: 0x46}}}
	if err := built.factory.AttachRuntimeState(built.key, hook); err != nil {
		t.Fatal(err)
	}
	startSteppedPassFixture(t, built, newIndexedSession(built.key))
	admitFactoryInstance(t, built, 0x31, 0x36)
	assertSubstrateStop(t, built)
	if built.revalidationDone != nil || len(hook.self) != 0 || len(wire.drainFrames()) != 0 {
		t.Fatal("the driver started revalidation on a host-owned admission")
	}
}

func TestFactoryAdmissionIsScopedToRunningOptedInInstances(t *testing.T) {
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{}, nil
	})
	leftPlan := planInstance(t, factory, "first", 0x31, time.Hour)
	rightPlan := planInstance(t, factory, "second", 0, time.Hour)
	assertAdmissionRejected(t, factory, "unknown")
	assertAdmissionRejected(t, factory, leftPlan.Instance)
	if err := factory.AwaitAdmission(leftPlan.Instance); err == nil {
		t.Fatal("AwaitAdmission accepted a key that has no constructed instance")
	}
	left, right := constructHeld(t, factory, leftPlan), constructHeld(t, factory, rightPlan)
	awaitFactoryAdmission(t, left)
	assertAdmissionRejected(t, factory, left.key)
	startSteppedPassFixture(t, left, newIndexedSession(left.key))
	startSteppedPassFixture(t, right, newIndexedSession(right.key))
	assertAdmissionRejected(t, factory, right.key)
	if err := factory.AwaitAdmission(right.key); err == nil {
		t.Fatal("AwaitAdmission accepted a late opt-in")
	}
	admitFactoryInstance(t, left, 0x10, 0x15)
	if left.acquired.Source() != 0x10 || right.acquired.Source() != 0 {
		t.Fatal("admission changed the wrong instance")
	}
	if report := left.Stop(context.Background()); !report.Confirmed || report.Err != nil {
		t.Fatalf("stop: %+v", report)
	}
	assertAdmissionRejected(t, factory, left.key)
}

func TestFactoryAdmissionKeepsTwoOptedInInstancesIndependent(t *testing.T) {
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{}, nil
	})
	left := constructHeld(t, factory, planInstance(t, factory, "first", 0x31, time.Hour))
	right := constructHeld(t, factory, planInstance(t, factory, "second", 0x31, time.Hour))
	for _, built := range []*instance{left, right} {
		awaitFactoryAdmission(t, built)
		built.HoldPolling()
		startSteppedPassFixture(t, built, newIndexedSession(built.key))
	}
	admitFactoryInstance(t, left, 0x10, 0x15)
	assertAdmissionBlocksDiscovery(t, right, nil)
	admitFactoryInstance(t, right, 0x33, 0x08)
	if err := factory.Withdraw(left.key); err != nil {
		t.Fatal(err)
	}
	assertAdmissionBlocksDiscovery(t, left, nil)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := right.RunRefreshStep(ctx, "regulator_capability"); err != nil || right.acquired.Source() != 0x33 {
		t.Fatalf("withdrawing first interfered with second: source %02x, %v", right.acquired.Source(), err)
	}
	if left.acquired.Source() != 0x10 {
		t.Fatalf("admitting second changed first's source to %02x", left.acquired.Source())
	}
}

func TestFactoryClosesOnlyOwnedTransport(t *testing.T) {
	for _, lent := range []bool{false, true} {
		name := "owned"
		if lent {
			name = "lent"
		}
		t.Run(name+"/stop", func(t *testing.T) {
			built, raw := constructAdmissionTransport(t, lent)
			if err := built.Start(context.Background(), newIndexedSession(built.key)); err != nil {
				t.Fatal(err)
			}
			report := built.Stop(context.Background())
			if !report.Confirmed || report.Err != nil || raw.closed() == lent {
				t.Fatalf("Stop = %+v, transport closed = %v", report, raw.closed())
			}
		})
		t.Run(name+"/failed_start", func(t *testing.T) {
			built, raw := constructAdmissionTransport(t, lent)
			session := newIndexedSession(built.key)
			rejected := errors.New("native registration rejected")
			session.registry = &rejectingAdmissionRegistry{NativeRegistry: session.registry, err: rejected}
			if err := built.Start(context.Background(), session); !errors.Is(err, rejected) {
				t.Fatalf("Start = %v, want registration failure", err)
			}
			if raw.closed() == lent {
				t.Fatalf("failed Start left transport closed = %v", raw.closed())
			}
		})
	}
}

func constructAdmissionTransport(t *testing.T, lent bool) (*instance, *simulatedTransport) {
	t.Helper()
	raw := newSimulatedTransport()
	t.Cleanup(func() { _ = raw.Close() })
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{Transport: raw, Lent: lent}, nil
	})
	built := constructHeld(t, factory, planInstance(t, factory, "transport", 0x31, time.Hour))
	return built, raw
}

type rejectingAdmissionRegistry struct {
	semdriver.NativeRegistry
	err error
}

func (r *rejectingAdmissionRegistry) ReadMember(semdriver.NodeRef, semdriver.MemberSpec, semdriver.NativeReader) error {
	return r.err
}

type admissionCacheSink struct {
	steppedHostSink
	cachedDHW *output.DhwStatus
}

func (s *admissionCacheSink) SetDHWFromCache(value *output.DhwStatus) { s.cachedDHW = value }

func (*admissionCacheSink) SetAdapterHardwareInfo(*output.AdapterHardwareInfo) {}

type admissionRequest struct {
	source, target   byte
	primary, service byte
}

type admissionWire struct {
	steppedPassWire
	mu     sync.Mutex
	frames []admissionRequest
}

func newAdmissionFixture(t *testing.T, options json.RawMessage) (*instance, *admissionWire) {
	t.Helper()
	wire := &admissionWire{steppedPassWire: steppedPassWire{requested: make(chan struct{})}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	bus := protocol.NewBus(wire, protocol.BusConfig{Observer: protocol.BusObserverFunc(wire.observe)}, 0)
	bus.Run(ctx)
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{Bus: bus, Transport: wire, Registry: registry.NewDeviceRegistry(nil), Lent: true}, nil
	})
	plans, err := factory.Plan(semdriver.Config{
		Instance: "admission", Enabled: true, Transport: json.RawMessage(`{"scan_source":49,"companion_target":38}`), Options: options,
	})
	if err != nil || len(plans) != 1 {
		t.Fatalf("Plan: %v, %v", plans, err)
	}
	built, err := factory.Construct(ctx, plans[0])
	if err != nil {
		t.Fatal(err)
	}
	return built.(*instance), wire
}

func (w *admissionWire) observe(event protocol.BusEvent) error {
	if event.Kind != protocol.BusEventRequestComplete || !event.HasRequest {
		return nil
	}
	frame := event.Request
	w.mu.Lock()
	w.frames = append(w.frames, admissionRequest{frame.Source, frame.Target, frame.Primary, frame.Secondary})
	w.mu.Unlock()
	w.firstRequest.Do(func() { close(w.requested) })
	return nil
}

func (w *admissionWire) drainFrames() []admissionRequest {
	w.mu.Lock()
	defer w.mu.Unlock()
	frames := w.frames
	w.frames = nil
	return frames
}

func awaitFactoryAdmission(t *testing.T, built *instance) {
	t.Helper()
	if err := built.factory.AwaitAdmission(built.key); err != nil {
		t.Fatal(err)
	}
}

func admitFactoryInstance(t *testing.T, built *instance, source, companion byte) {
	t.Helper()
	if err := built.factory.Admit(built.key, source, companion); err != nil {
		t.Fatal(err)
	}
}

func assertAdmissionRejected(t *testing.T, factory *Factory, key semdriver.InstanceKey) {
	t.Helper()
	if err := factory.Admit(key, 0x10, 0x15); err == nil {
		t.Fatalf("Admit accepted %q", key)
	}
	if err := factory.Withdraw(key); err == nil {
		t.Fatalf("Withdraw accepted %q", key)
	}
}

func assertAdmissionBlocksDiscovery(t *testing.T, built *instance, wire *admissionWire) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	if err := built.RunRefreshStep(ctx, "discovery"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("suspended discovery = %v, want deadline exceeded", err)
	}
	if wire != nil {
		if frames := wire.drainFrames(); len(frames) != 0 {
			t.Fatalf("suspended discovery sent requests: %v", frames)
		}
	}
}

func runAdmissionDiscovery(t *testing.T, built *instance) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := built.RunRefreshStep(ctx, "discovery"); err != nil || ctx.Err() != nil {
		t.Fatalf("admitted discovery = %v (context %v)", err, ctx.Err())
	}
}

func assertAdmissionRequests(t *testing.T, frames []admissionRequest, source, firstTarget, companion byte) {
	t.Helper()
	if len(frames) == 0 || frames[0].target != firstTarget {
		t.Fatalf("first discovery target = %v, want %02x", frames, firstTarget)
	}
	for _, frame := range frames {
		if frame.source != source {
			t.Fatalf("request %+v used a source other than %02x", frame, source)
		}
		if frame.primary == 0xb5 && frame.service == 0x24 && frame.target == companion {
			t.Fatalf("B524 poll targeted the admitted companion %02x", companion)
		}
	}
}

// A fence closes an owned ENH connection for good. The instance must not report an admission as active
// afterwards, whether the fence came before the admission or between its first check and its publication;
// withdrawal stays available, and a replacement built after the predecessor joined exchanges normally.
func TestFactoryAdmissionRefusesAnOwnedENHConnectionAFenceClosed(t *testing.T) {
	admissionState := func(built *instance) string {
		built.mu.Lock()
		defer built.mu.Unlock()
		return built.admissionState
	}
	t.Run("fence before the admission", func(t *testing.T) {
		fixture := startShutdownFixtureWith(t, enhShutdownDocument, true, true, nil)
		built := fixture.built
		built.FenceWithdrawal()
		if err := built.factory.Admit(built.key, 0x31, 0x15); err == nil {
			t.Fatal("Admit succeeded on an owned ENH connection that a fence closed")
		}
		if state := admissionState(built); state != "" {
			t.Fatalf("admission state after the refused admission = %q", state)
		}
		if err := built.factory.Withdraw(built.key); err != nil {
			t.Fatalf("Withdraw after the fence = %v, want the withdrawal to stay available", err)
		}
		stopStarted := time.Now()
		requireConfirmedWithin(t, built.Stop(context.Background()), stopStarted)
	})
	t.Run("fence between the check and the publication", func(t *testing.T) {
		fixture := startShutdownFixtureWith(t, enhShutdownDocument, true, true, nil)
		built := fixture.built
		built.beforeAdmitBind = built.FenceWithdrawal
		if err := built.factory.Admit(built.key, 0x31, 0x15); err == nil {
			t.Fatal("Admit published an active admission bound after the fence closed the connection")
		}
		if state := admissionState(built); state == "active" {
			t.Fatal("the instance reports an active admission on a closed connection")
		}
		if live, _ := built.acquired.AdmissionContext(context.Background()); live != nil {
			t.Fatal("the rejected admission left a live source generation before Stop")
		}
		stopStarted := time.Now()
		requireConfirmedWithin(t, built.Stop(context.Background()), stopStarted)
	})
	t.Run("a newer generation survives the rejected admission's cleanup", func(t *testing.T) {
		fixture := startShutdownFixtureWith(t, enhShutdownDocument, true, true, nil)
		built := fixture.built
		var newer context.Context
		built.beforeAdmitBind = built.FenceWithdrawal
		built.afterAdmitBind = func() {
			built.acquired.Admit(0x10, 0x19)
			newer = built.acquired.BoilerThermalAdmission()
		}
		if err := built.factory.Admit(built.key, 0x31, 0x15); err == nil {
			t.Fatal("Admit succeeded on an owned ENH connection that a fence closed")
		}
		if newer == nil {
			t.Fatal("the newer admission did not bind a generation")
		}
		if live := built.acquired.BoilerThermalAdmission(); live != newer {
			t.Fatal("the rejected admission withdrew a newer generation")
		}
		stopStarted := time.Now()
		requireConfirmedWithin(t, built.Stop(context.Background()), stopStarted)
	})
	t.Run("replacement exchanges normally", func(t *testing.T) {
		fixture := startShutdownFixtureWith(t, enhShutdownDocument, true, true, nil)
		fixture.built.FenceWithdrawal()
		stopStarted := time.Now()
		requireConfirmedWithin(t, fixture.built.Stop(context.Background()), stopStarted)

		next := constructHeld(t, fixture.built.factory, fixture.plan)
		awaitFactoryAdmission(t, next)
		peer, host := newEnhShutdownPeer(t, true)
		next.cfg.TransportConfig.Dial = func(context.Context, string, string, time.Duration) (net.Conn, error) {
			return host, nil
		}
		if err := next.Start(context.Background(), newIndexedSession(next.key)); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { next.Stop(context.Background()) })
		admitFactoryInstance(t, next, 0x31, 0x15)
		if state := admissionState(next); state != "active" {
			t.Fatalf("replacement admission state = %q, want active", state)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			_, _ = next.substrate.Bus.Send(ctx, protocol.Frame{
				Source: 0x31, Target: 0x08, Primary: 0xB5, Secondary: 0x09, Data: []byte{0x0D, 0x02, 0x00},
			})
		}()
		waitStartupSignal(t, peer.firstSeen, "arbitration request of the replacement on its wire")
	})
}
