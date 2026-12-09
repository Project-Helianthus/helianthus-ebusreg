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
