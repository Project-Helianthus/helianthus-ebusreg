package driver

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/router"
)

func newLateDeviceTestPromoter(t *testing.T, reg *registry.DeviceRegistry, evidence *engine.EvidenceBuffer, confirmFn func(byte) bool) *lateDevicePromoter {
	t.Helper()
	promoter := newLateDeviceTestPromoterWithCallbacks(lateDeviceTestCallbacks{
		Registry:       reg,
		EvidenceBuffer: evidence,
		ConfirmFn: func(_ context.Context, target byte) bool {
			return confirmFn(target)
		},
		AdmittedSourceFn: func() byte { return 0x71 },
	})
	return promoter
}

func TestPassiveDiscoveryPromoterRegistersConfirmedAddress(t *testing.T) {
	t.Parallel()

	reg := registry.NewDeviceRegistry(nil)
	reg.Register(registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant", DeviceID: "BOILER"})

	buf, err := engine.NewEvidenceBuffer(128, owner.BaselineTopologySeed())
	if err != nil {
		t.Fatalf("NewEvidenceBuffer: %v", err)
	}
	now := time.Now()
	buf.Record(engine.EvidenceRecord{Address: 0x15, Strength: engine.EvidenceStrong, Observed: now, Kind: "test"})

	promoter := newLateDeviceTestPromoter(t, reg, buf, func(target byte) bool {
		return target == 0x15
	})
	promoter.processOnce(context.Background(), time.Now())

	if !lateDeviceTestRegistryContains(reg, 0x15) {
		t.Fatal("promoter did not register confirmed 0x15 in registry")
	}
	snap := promoter.snapshot()
	if snap.ConfirmedTotal != 1 {
		t.Fatalf("ConfirmedTotal = %d; want 1", snap.ConfirmedTotal)
	}
}

func TestPassiveDiscoveryPromoterDoesNotRegisterOnConfirmationFailure(t *testing.T) {
	t.Parallel()

	reg := registry.NewDeviceRegistry(nil)
	buf, _ := engine.NewEvidenceBuffer(128, owner.BaselineTopologySeed())
	buf.Record(engine.EvidenceRecord{Address: 0x15, Strength: engine.EvidenceStrong, Observed: time.Now(), Kind: "test"})

	promoter := newLateDeviceTestPromoter(t, reg, buf, func(byte) bool { return false })
	promoter.processOnce(context.Background(), time.Now())

	if lateDeviceTestRegistryContains(reg, 0x15) {
		t.Fatal("promoter registered 0x15 despite confirmation failure")
	}
	snap := promoter.snapshot()
	if snap.RejectedTotal != 1 {
		t.Fatalf("RejectedTotal = %d; want 1", snap.RejectedTotal)
	}
	if state, ok := snap.PendingByAddr[0x15]; !ok || state != 1 {
		t.Fatalf("PendingByAddr[0x15] = %d (ok=%v); want 1", state, ok)
	}
}

func TestPassiveDiscoveryPromoterSkipsAlreadyRegisteredAddress(t *testing.T) {
	t.Parallel()

	reg := registry.NewDeviceRegistry(nil)
	reg.Register(registry.DeviceInfo{Address: 0x15, Manufacturer: "Vaillant", DeviceID: "CONTROLLER"})

	buf, _ := engine.NewEvidenceBuffer(128, owner.BaselineTopologySeed())
	buf.Record(engine.EvidenceRecord{Address: 0x15, Strength: engine.EvidenceStrong, Observed: time.Now(), Kind: "test"})

	probed := false
	promoter := newLateDeviceTestPromoter(t, reg, buf, func(byte) bool {
		probed = true
		return true
	})
	promoter.processOnce(context.Background(), time.Now())

	if probed {
		t.Fatal("promoter probed an already-registered address; should be filtered before active confirmation")
	}
	snap := promoter.snapshot()
	if snap.SkippedTotal == 0 {
		t.Fatal("SkippedTotal = 0; want >= 1 for filtered address")
	}
}

func TestPassiveDiscoveryPromoterSkipsAdmittedSource(t *testing.T) {
	t.Parallel()

	reg := registry.NewDeviceRegistry(nil)
	buf, _ := engine.NewEvidenceBuffer(128, owner.BaselineTopologySeed())
	buf.Record(engine.EvidenceRecord{Address: 0x71, Strength: engine.EvidenceStrong, Observed: time.Now(), Kind: "test"})

	probed := false
	promoter := newLateDeviceTestPromoter(t, reg, buf, func(byte) bool {
		probed = true
		return true
	})
	promoter.processOnce(context.Background(), time.Now())

	if probed {
		t.Fatal("promoter probed admitted source 0x71 as target — source-address invariant violated")
	}
	if lateDeviceTestRegistryContains(reg, 0x71) {
		t.Fatal("promoter registered admitted source 0x71 — source-address invariant violated")
	}
}

func TestPassiveDiscoveryPromoterLateArrivalRegulatorRegistersWithoutRestart(t *testing.T) {
	t.Parallel()

	store := newLateDeviceTestStore(t)
	reg := registry.NewDeviceRegistry(nil)

	base := time.Now().UTC()

	store.OnPassiveClassifiedEvent(lateDeviceTestBroadcast(base.Add(60*time.Second), 0x15, 0x07, 0xFF))
	store.OnPassiveClassifiedEvent(lateDeviceTestTransaction(base.Add(61*time.Second), 0x15, 0x08))
	store.OnPassiveClassifiedEvent(lateDeviceTestTransaction(base.Add(62*time.Second), 0x15, 0x08))

	semanticRefreshed := false
	routerRefreshed := false

	promoter := newLateDeviceTestPromoterWithCallbacks(lateDeviceTestCallbacks{
		Registry:       reg,
		EvidenceBuffer: store.EvidenceBuffer(),
		ConfirmFn: func(_ context.Context, target byte) bool {
			return target == 0x15
		},
		SemanticRefreshFn: func() { semanticRefreshed = true },
		RouterRefreshFn:   func() { routerRefreshed = true },
		AdmittedSourceFn:  func() byte { return 0x7F },
	})

	promoter.processOnce(context.Background(), time.Now())

	if !lateDeviceTestRegistryContains(reg, 0x15) {
		t.Fatal("late-arrival regulator 0x15 not registered after passive evidence + active confirmation")
	}
	if !semanticRefreshed {
		t.Fatal("semantic refresh not signaled after late-arrival registration; regulator surface won't populate")
	}
	if !routerRefreshed {
		t.Fatal("router planes not refreshed after late-arrival registration; live event routing won't include 0x15")
	}
}

func TestPassiveDiscoveryPromoterLateArrivalSecondControllerRegistersWithoutRestart(t *testing.T) {
	t.Parallel()

	store := newLateDeviceTestStore(t)
	reg := registry.NewDeviceRegistry(nil)

	base := time.Now().UTC()

	store.OnPassiveClassifiedEvent(lateDeviceTestTransaction(base.Add(61*time.Second), 0x26, 0x08))
	store.OnPassiveClassifiedEvent(lateDeviceTestTransaction(base.Add(62*time.Second), 0x26, 0x08))

	promoter := newLateDeviceTestPromoterWithCallbacks(lateDeviceTestCallbacks{
		Registry:       reg,
		EvidenceBuffer: store.EvidenceBuffer(),
		ConfirmFn: func(_ context.Context, target byte) bool {
			return target == 0x26
		},
		AdmittedSourceFn: func() byte { return 0x7F },
	})
	promoter.processOnce(context.Background(), time.Now())

	if !lateDeviceTestRegistryContains(reg, 0x26) {
		t.Fatal("late-arrival second controller 0x26 not registered after passive evidence + active confirmation")
	}
}

func TestPassiveDiscoveryPromoterDemotesAfterMaxFailedConfirmations(t *testing.T) {
	t.Parallel()

	reg := registry.NewDeviceRegistry(nil)
	buf, _ := engine.NewEvidenceBuffer(128, owner.BaselineTopologySeed())
	buf.Record(engine.EvidenceRecord{Address: 0x42, Strength: engine.EvidenceStrong, Observed: time.Now(), Kind: "test"})

	if got := buf.PromotedAddresses(); len(got) == 0 {
		t.Fatal("test setup invalid: 0x42 not promoted before processOnce")
	}

	calls := 0
	now := time.Now()
	currentNow := now
	promoter := newLateDeviceTestPromoterWithCallbacks(lateDeviceTestCallbacks{
		Registry:       reg,
		EvidenceBuffer: buf,
		ConfirmFn: func(_ context.Context, _ byte) bool {
			calls++
			return false
		},
		AdmittedSourceFn: func() byte { return 0x71 },
	})

	for i := 0; i < 10; i++ {
		promoter.processOnce(context.Background(), currentNow)
		currentNow = currentNow.Add(2 * time.Hour)
	}

	if calls != maxConfirmationAttempts {
		t.Fatalf("confirm calls = %d; want %d (caps at maxConfirmationAttempts)", calls, maxConfirmationAttempts)
	}
	for _, addr := range buf.PromotedAddresses() {
		if addr == 0x42 {
			t.Fatalf("address 0x42 still promoted after %d failed attempts; demotion contract violated", maxConfirmationAttempts)
		}
	}
}

func TestPassiveDiscoveryPromoterCoalesceSemanticRefreshPerTick(t *testing.T) {
	t.Parallel()

	reg := registry.NewDeviceRegistry(nil)
	buf, _ := engine.NewEvidenceBuffer(128, owner.BaselineTopologySeed())
	buf.Record(engine.EvidenceRecord{Address: 0x15, Strength: engine.EvidenceStrong, Observed: time.Now(), Kind: "test"})
	buf.Record(engine.EvidenceRecord{Address: 0x26, Strength: engine.EvidenceStrong, Observed: time.Now(), Kind: "test"})

	semanticCalls := 0
	routerCalls := 0
	promoter := newLateDeviceTestPromoterWithCallbacks(lateDeviceTestCallbacks{
		Registry:          reg,
		EvidenceBuffer:    buf,
		ConfirmFn:         func(_ context.Context, _ byte) bool { return true },
		SemanticRefreshFn: func() { semanticCalls++ },
		RouterRefreshFn:   func() { routerCalls++ },
		AdmittedSourceFn:  func() byte { return 0x71 },
	})

	promoter.processOnce(context.Background(), time.Now())

	if semanticCalls != 1 {
		t.Fatalf("semantic refresh fired %d times in single tick with 2 confirmations; want 1 (coalesced)", semanticCalls)
	}
	if routerCalls != 2 {
		t.Fatalf("router refresh fired %d times for 2 confirmations; want 2 (per-registration)", routerCalls)
	}
}

func TestPassiveDiscoveryPromoterSemanticRefreshFiresAfterAllRegistrations(t *testing.T) {
	t.Parallel()

	reg := registry.NewDeviceRegistry(nil)
	buf, _ := engine.NewEvidenceBuffer(128, owner.BaselineTopologySeed())
	buf.Record(engine.EvidenceRecord{Address: 0x15, Strength: engine.EvidenceStrong, Observed: time.Now(), Kind: "test"})
	buf.Record(engine.EvidenceRecord{Address: 0x26, Strength: engine.EvidenceStrong, Observed: time.Now(), Kind: "test"})

	registrySizeAtRefresh := -1
	promoter := newLateDeviceTestPromoterWithCallbacks(lateDeviceTestCallbacks{
		Registry:       reg,
		EvidenceBuffer: buf,
		ConfirmFn:      func(_ context.Context, _ byte) bool { return true },
		SemanticRefreshFn: func() {
			count := 0
			reg.Iterate(func(_ registry.DeviceEntry) bool { count++; return true })
			registrySizeAtRefresh = count
		},
		AdmittedSourceFn: func() byte { return 0x71 },
	})

	promoter.processOnce(context.Background(), time.Now())

	if registrySizeAtRefresh != 2 {
		t.Fatalf("registry size at semantic refresh = %d; want 2 (refresh must fire AFTER all registrations commit)", registrySizeAtRefresh)
	}
}

func TestPassiveDiscoveryPromoterPerCandidateBudgetCoversB524RetryChain(t *testing.T) {
	t.Parallel()

	if perCandidateConfirmationBudget < 32*time.Second {
		t.Fatalf("perCandidateConfirmationBudget=%s is shorter than the worst-case B524 retry chain (~32s); reachable late-arrival devices would be falsely demoted", perCandidateConfirmationBudget)
	}

	defaultTick := 30 * time.Second
	if perCandidateConfirmationBudget <= defaultTick/2 {
		t.Fatalf("perCandidateConfirmationBudget=%s is not greater than defaultTick/2=%s; the cap would still cut off mid-retry on busy buses", perCandidateConfirmationBudget, defaultTick/2)
	}
}

func TestPassiveDiscoveryPromoterNoSemanticRefreshWhenNoConfirmations(t *testing.T) {
	t.Parallel()

	reg := registry.NewDeviceRegistry(nil)
	buf, _ := engine.NewEvidenceBuffer(128, owner.BaselineTopologySeed())
	buf.Record(engine.EvidenceRecord{Address: 0x42, Strength: engine.EvidenceStrong, Observed: time.Now(), Kind: "test"})

	semanticCalls := 0
	promoter := newLateDeviceTestPromoterWithCallbacks(lateDeviceTestCallbacks{
		Registry:          reg,
		EvidenceBuffer:    buf,
		ConfirmFn:         func(_ context.Context, _ byte) bool { return false }, // never coherent
		SemanticRefreshFn: func() { semanticCalls++ },
		AdmittedSourceFn:  func() byte { return 0x71 },
	})

	promoter.processOnce(context.Background(), time.Now())

	if semanticCalls != 0 {
		t.Fatalf("semantic refresh fired %d times with zero confirmations; want 0 (no inventory change)", semanticCalls)
	}
}

func TestPassiveDiscoveryPromoterGatesProbesOnAdmittedSource(t *testing.T) {
	t.Parallel()

	reg := registry.NewDeviceRegistry(nil)
	buf, _ := engine.NewEvidenceBuffer(128, owner.BaselineTopologySeed())
	buf.Record(engine.EvidenceRecord{Address: 0x15, Strength: engine.EvidenceStrong, Observed: time.Now(), Kind: "test"})

	confirmCalls := 0
	var admission context.Context

	promoter := newLateDeviceTestPromoter(t, reg, buf, func(byte) bool {
		confirmCalls++
		return true
	})
	promoter.admission = func(context.Context) (context.Context, byte) { return admission, 0x71 }

	promoter.processOnce(context.Background(), time.Now())
	if confirmCalls != 0 {
		t.Fatalf("confirm called %d times while admission pending; admission gate violated", confirmCalls)
	}
	if lateDeviceTestRegistryContains(reg, 0x15) {
		t.Fatal("registry mutated while admission pending; promotion side effects must defer until admission resolves")
	}

	admission = context.Background()
	promoter.processOnce(context.Background(), time.Now())
	if confirmCalls != 1 {
		t.Fatalf("confirm called %d times after admission active; want 1", confirmCalls)
	}
	if !lateDeviceTestRegistryContains(reg, 0x15) {
		t.Fatal("post-admission registration did not occur")
	}
}

func TestPassiveDiscoveryPromoterBackoffOnRepeatedFailure(t *testing.T) {
	t.Parallel()

	reg := registry.NewDeviceRegistry(nil)
	buf, _ := engine.NewEvidenceBuffer(128, owner.BaselineTopologySeed())
	buf.Record(engine.EvidenceRecord{Address: 0x15, Strength: engine.EvidenceStrong, Observed: time.Now(), Kind: "test"})

	confirmCalls := 0
	promoter := newLateDeviceTestPromoterWithCallbacks(lateDeviceTestCallbacks{
		Registry:       reg,
		EvidenceBuffer: buf,
		ConfirmFn: func(_ context.Context, _ byte) bool {
			confirmCalls++
			return false
		},
		AdmittedSourceFn: func() byte { return 0x71 },
	})

	promoter.processOnce(context.Background(), time.Now())
	promoter.processOnce(context.Background(), time.Now())

	if confirmCalls != 1 {
		t.Fatalf("confirm calls = %d; want 1 (second tick must be backoff-suppressed)", confirmCalls)
	}
}

func lateDeviceTestRegistryContains(reg *registry.DeviceRegistry, addr byte) bool {
	found := false
	reg.Iterate(func(e registry.DeviceEntry) bool {
		if e != nil && e.PrimaryDisplayAddress() == addr {
			found = true
			return false
		}
		return true
	})
	return found
}

type lateDeviceTestCallbacks struct {
	Registry          *registry.DeviceRegistry
	EvidenceBuffer    *engine.EvidenceBuffer
	ConfirmFn         func(context.Context, byte) bool
	AdmittedSourceFn  func() byte
	SemanticRefreshFn func()
	RouterRefreshFn   func()
}

func newLateDeviceTestPromoterWithCallbacks(cb lateDeviceTestCallbacks) *lateDevicePromoter {
	promoter := &lateDevicePromoter{
		registry:  cb.Registry,
		evidence:  cb.EvidenceBuffer,
		confirm:   cb.ConfirmFn,
		admission: func(ctx context.Context) (context.Context, byte) { return ctx, cb.AdmittedSourceFn() },
		attempts:  make(map[byte]lateDeviceAttempt),
	}
	if cb.SemanticRefreshFn != nil {
		promoter.refresh = func(context.Context) { cb.SemanticRefreshFn() }
	}
	if cb.RouterRefreshFn != nil {
		promoter.router = func() int { cb.RouterRefreshFn(); return 0 }
	}
	return promoter
}

func newLateDeviceTestStore(t *testing.T) *engine.BusObservabilityStore {
	t.Helper()
	cfg := engine.DefaultConfig()
	cfg.EvidenceBaselineTopologySeed = owner.BaselineTopologySeed()
	cfg.Collaborator = owner.EngineCollaborator{}
	store := engine.NewBusObservabilityStore(cfg)
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	return store
}

func lateDeviceTestBroadcast(observedAt time.Time, source, primary, secondary byte) engine.PassiveClassifiedEvent {
	return engine.PassiveClassifiedEvent{
		Kind:      engine.PassiveClassifiedEventBroadcastFrame,
		FrameType: protocol.FrameTypeBroadcast,
		Request: protocol.Frame{
			Source: source, Target: protocol.AddressBroadcast, Primary: primary, Secondary: secondary, Data: []byte{1},
		},
		HasRequest: true,
		ObservedAt: observedAt,
	}
}

func lateDeviceTestTransaction(observedAt time.Time, source, target byte) engine.PassiveClassifiedEvent {
	return engine.PassiveClassifiedEvent{
		Kind:      engine.PassiveClassifiedEventTransaction,
		FrameType: protocol.FrameTypeInitiatorTarget,
		Request: protocol.Frame{
			Source: source, Target: target, Primary: 0xb5, Secondary: 0x24, Data: []byte{6, 0, 3, 1, 0x22, 0},
		},
		Response: protocol.Frame{
			Source: target, Target: source, Data: []byte{0, 3, 0x22, 0, 0x12, 0x34},
		},
		HasRequest: true, HasResponse: true, ObservedAt: observedAt,
	}
}

func TestLateDevicePromoterRetriesOnTheAdmittedInstance(t *testing.T) {
	const target = 0x15
	var ready atomic.Bool
	var planeRefreshes atomic.Int32
	store := newLateDeviceTestStore(t)
	devices := registry.NewDeviceRegistry(nil)
	devices.Register(registry.DeviceInfo{Address: 0x08})
	wire := &retainedCallsWire{reply: func(frame protocol.Frame) []byte {
		if !ready.Load() {
			return []byte{0}
		}
		return retainedDiscoveryReply(frame)
	}}
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{
			Bus: protocol.NewBus(wire, protocol.BusConfig{}, 0), Transport: wire, Registry: devices,
			Observability: store, RefreshRouterPlanes: func() int { return int(planeRefreshes.Add(1)) },
		}, nil
	})
	built := constructRetainedCalls(t, factory, "late-device", 0x31)
	awaitFactoryAdmission(t, built)
	startSteppedPassFixture(t, built, newIndexedSession(built.key))
	promoter := built.lateDevices
	if promoter == nil || promoter.evidence != store.EvidenceBuffer() {
		t.Fatal("owned instance did not start its observability store's promoter")
	}

	now := time.Now()
	devices.RegisterPassiveObserved(registry.DeviceInfo{Address: target}, registry.SlotRoleUnknown, now)
	for n := 0; n < 2; n++ {
		store.OnPassiveClassifiedEvent(lateDeviceTestTransaction(now, target, 0x08))
	}
	promoter.processOnce(context.Background(), now)
	if got := retainedCallsFrames(built); len(got) != 0 {
		t.Fatalf("pending admission sent %v", got)
	}
	admitFactoryInstance(t, built, 0x33, 0x38)
	const firstProbe = "33>15 b524:020000000100"
	promoter.processOnce(context.Background(), now)
	if got := retainedCallsFrames(built); !slices.Equal(got, []string{firstProbe}) {
		t.Fatalf("failed confirmation requests = %v, want [%s]", got, firstProbe)
	}
	if got, _ := devices.LookupEntrySnapshot(target); got.Manufacturer != "" || planeRefreshes.Load() != 0 {
		t.Fatalf("failed confirmation changed registry entry %+v or refreshed planes", got)
	}
	ready.Store(true)
	promoter.processOnce(context.Background(), now.Add(5*time.Second-time.Nanosecond))
	if got := retainedCallsFrames(built); len(got) != 0 {
		t.Fatalf("probed before the retry was due: %v", got)
	}
	promoter.processOnce(context.Background(), now.Add(5*time.Second))
	promoter.processOnce(context.Background(), now.Add(time.Minute))
	if got, want := retainedCallsFrames(built), []string{firstProbe, "33>15 b524:020001000300"}; !slices.Equal(got, want) {
		t.Fatalf("retry requests = %v, want %v", got, want)
	}
	entry, _ := devices.LookupEntrySnapshot(target)
	slot, _ := devices.LookupSlotSnapshot(target)
	if entry.Manufacturer != "Vaillant" || entry.DeviceID != "" || entry.SerialNumber != "" ||
		slot.DiscoverySource != registry.DiscoverySourcePassiveObserved || slot.VerificationState == registry.VerificationStateIdentityConfirmed ||
		!slot.FirstObservedAt.Equal(now) || planeRefreshes.Load() != 1 {
		t.Fatalf("registration = %+v, slot = %+v, router refreshes = %d", entry, slot, planeRefreshes.Load())
	}
	if snap := promoter.snapshot(); snap.ConfirmedTotal != 1 || snap.RejectedTotal != 1 || len(snap.PendingByAddr) != 0 {
		t.Fatalf("unexpected promoter state: %s (%v)", snap, snap.PendingByAddr)
	}
	drainRetainedCalls(t, built)
	if got := retainedCallsFrames(built); len(got) == 0 || got[0] != firstProbe {
		t.Fatalf("queued discovery requests = %v, want a discovery pass starting with %s", got, firstProbe)
	}
	drainRetainedCalls(t, built)
	if got := retainedCallsFrames(built); len(got) != 0 {
		t.Fatalf("another discovery refresh remained: %v", got)
	}
	if report := built.Stop(context.Background()); !report.Confirmed || report.Err != nil {
		t.Fatalf("Stop = %+v", report)
	}
	select {
	case <-promoter.done:
	default:
		t.Fatal("Stop returned before the promoter exited")
	}
}

func TestLateDevicePromoterRegistersWithAdmittedZeroSource(t *testing.T) {
	const target = 0x15
	store := newLateDeviceTestStore(t)
	devices := registry.NewDeviceRegistry(nil)
	wire := &retainedCallsWire{reply: retainedDiscoveryReply}
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{
			Bus: protocol.NewBus(wire, protocol.BusConfig{}, 0), Transport: wire, Registry: devices,
			Observability: store,
		}, nil
	})
	built := constructRetainedCalls(t, factory, "late-device-zero-source", 0x31)
	awaitFactoryAdmission(t, built)
	startSteppedPassFixture(t, built, newIndexedSession(built.key))
	admitFactoryInstance(t, built, 0x00, 0x05)

	now := time.Now()
	store.EvidenceBuffer().Record(engine.EvidenceRecord{Address: target, Strength: engine.EvidenceStrong, Observed: now, Kind: "test"})
	built.lateDevices.processOnce(context.Background(), now)

	want := []string{"00>15 b524:020000000100", "00>15 b524:020001000300"}
	if got := retainedCallsFrames(built); !slices.Equal(got, want) {
		t.Fatalf("confirmation requests = %v, want %v", got, want)
	}
	if entry, ok := devices.LookupEntrySnapshot(target); !ok || entry.Manufacturer != "Vaillant" {
		t.Fatalf("confirmed controller was not registered: %+v (present=%t)", entry, ok)
	}
}

func TestLentSubstrateDoesNotStartLateDevicePromoter(t *testing.T) {
	store := newLateDeviceTestStore(t)
	devices := registry.NewDeviceRegistry(nil)
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{Lent: true, Registry: devices, Observability: store}, nil
	})
	built := constructRetainedCalls(t, factory, "lent-device", 0x31)
	startSteppedPassFixture(t, built, newIndexedSession(built.key))
	if built.lateDevices != nil {
		t.Fatal("lent substrate started a late-device promoter against the host's store")
	}
}

func TestLateDevicePromoterOnlyConfirmsAddressOnlyPassiveEntries(t *testing.T) {
	const target = 0x15
	tests := []struct {
		field string
		set   func(*registry.DeviceInfo)
	}{
		{"manufacturer", func(info *registry.DeviceInfo) { info.Manufacturer = "SYNTHETIC" }},
		{"device ID", func(info *registry.DeviceInfo) { info.DeviceID = "SYNTHETIC" }},
		{"serial number", func(info *registry.DeviceInfo) { info.SerialNumber = "SYNTHETIC" }},
		{"MAC address", func(info *registry.DeviceInfo) { info.MacAddress = "SYNTHETIC" }},
		{"software version", func(info *registry.DeviceInfo) { info.SoftwareVersion = "1" }},
		{"hardware version", func(info *registry.DeviceInfo) { info.HardwareVersion = "1" }},
	}
	for _, test := range tests {
		t.Run(test.field, func(t *testing.T) {
			now := time.Now()
			devices := registry.NewDeviceRegistry(nil)
			info := registry.DeviceInfo{Address: target}
			test.set(&info)
			devices.RegisterPassiveObserved(info, registry.SlotRoleUnknown, now)
			store := newLateDeviceTestStore(t)
			evidence := store.EvidenceBuffer()
			evidence.Record(engine.EvidenceRecord{Address: target, Strength: engine.EvidenceStrong, Observed: now, Kind: "test"})
			promoter := newLateDeviceTestPromoter(t, devices, evidence, func(address byte) bool {
				t.Errorf("probed %02x with a known %s", address, test.field)
				return true
			})
			promoter.processOnce(context.Background(), now)
			if got := promoter.snapshot(); got.SkippedTotal != 1 || got.ConfirmedTotal != 0 {
				t.Fatalf("snapshot = %s, want one skip and no confirmation", got)
			}
		})
	}
}

func TestLateDevicePromoterDropsConfirmationAfterAdmissionWithdrawal(t *testing.T) {
	const target = 0x15
	now := time.Now()
	store := newLateDeviceTestStore(t)
	evidence := store.EvidenceBuffer()
	evidence.Record(engine.EvidenceRecord{Address: target, Strength: engine.EvidenceStrong, Observed: now, Kind: "test"})
	devices := registry.NewDeviceRegistry(nil)
	admission, withdraw := context.WithCancel(context.Background())
	defer withdraw()
	promoter := newLateDeviceTestPromoter(t, devices, evidence, func(byte) bool {
		withdraw()
		return true
	})
	promoter.admission = func(context.Context) (context.Context, byte) { return admission, 0x71 }
	promoter.router = func() int { t.Error("refreshed router after admission withdrawal"); return 0 }
	promoter.refresh = func(context.Context) { t.Error("queued discovery after admission withdrawal") }
	promoter.processOnce(context.Background(), now)
	if lateDeviceTestRegistryContains(devices, target) {
		t.Fatal("registered a candidate after admission withdrawal")
	}
	if got := promoter.snapshot(); got.ConfirmedTotal != 0 || got.RejectedTotal != 0 || got.PendingByAddr[target] != 1 {
		t.Fatalf("withdrawn probe snapshot = %s (%v)", got, got.PendingByAddr)
	}
}

func TestLateDeviceRefreshWithConcurrentRegistryUpdate(t *testing.T) {
	const known = 0x20
	devices := registry.NewDeviceRegistry(nil)
	for address := byte(known); address < 0x70; address++ {
		devices.Register(registry.DeviceInfo{Address: address})
	}
	store := newLateDeviceTestStore(t)
	evidence := store.EvidenceBuffer()
	now := time.Now()
	evidence.Record(engine.EvidenceRecord{Address: 0x15, Strength: engine.EvidenceStrong, Observed: now, Kind: "test"})

	ctx, cancel := context.WithCancel(context.Background())
	var writer sync.WaitGroup
	defer func() {
		cancel()
		writer.Wait()
	}()
	started := make(chan struct{})
	writer.Add(1)
	go func() {
		defer writer.Done()
		close(started)
		for ctx.Err() == nil {
			devices.Register(registry.DeviceInfo{Address: known})
		}
	}()
	<-started

	eventRouter := router.NewBusEventRouter(nil)
	promoter := newLateDeviceTestPromoter(t, devices, evidence, func(byte) bool { return true })
	promoter.router = func() int { return refreshRouterPlanes(devices, eventRouter) }
	promoter.processOnce(ctx, now)
	if !lateDeviceTestRegistryContains(devices, 0x15) {
		t.Fatal("late device did not reach router refresh")
	}
}
