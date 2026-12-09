package driver

import (
	"context"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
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
