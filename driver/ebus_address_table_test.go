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
)

func TestAddressTableInserter_PassiveInsertStampsPassiveObservedLabel(t *testing.T) {
	reg := registry.NewDeviceRegistry(nil)
	table := NewAddressTable(reg)
	inserter := newAddressTableTestInserter(table, defaultAddressTableConfig)

	event := atrPassiveTransactionEvent(time.Now().UTC(), 0x10, 0x99, protocol.SymbolAck)
	inserter.OnPassiveClassifiedEvent(event)

	regSlot, ok := reg.LookupSlot(0x99)
	if !ok || regSlot == nil {
		t.Fatalf("registry.LookupSlot(0x99) ok=%v slot=%v", ok, regSlot)
	}
	if regSlot.DiscoverySource != registry.DiscoverySourcePassiveObserved {
		t.Errorf("regSlot.DiscoverySource = %v; want PassiveObserved (P8 contract — passive insert must NOT stamp ActiveConfirmed)", regSlot.DiscoverySource)
	}
	if regSlot.VerificationState != registry.VerificationStateCorroborated {
		t.Errorf("regSlot.VerificationState = %v; want Corroborated", regSlot.VerificationState)
	}
}

func TestAddressTableInserter_AddressTableProjectsLiveRegistryLabel(t *testing.T) {
	reg := registry.NewDeviceRegistry(nil)
	table := NewAddressTable(reg)
	inserter := newAddressTableTestInserter(table, defaultAddressTableConfig)

	event := atrPassiveTransactionEvent(time.Now().UTC(), 0x10, 0x99, protocol.SymbolAck)
	inserter.OnPassiveClassifiedEvent(event)
	pre, ok := table.Lookup(0x99)
	if !ok || pre == nil {
		t.Fatalf("Lookup(0x99) ok=%v slot=%v", ok, pre)
	}
	if pre.DiscoverySource != "passive_observed" {
		t.Fatalf("pre-condition: DiscoverySource = %q; want passive_observed", pre.DiscoverySource)
	}

	reg.Register(registry.DeviceInfo{
		Address:      0x99,
		Manufacturer: "Vaillant",
		DeviceID:     "TEST",
		SerialNumber: "SN-99",
	})

	post, ok := table.Lookup(0x99)
	if !ok || post == nil {
		t.Fatalf("post-upgrade Lookup(0x99) ok=%v slot=%v", ok, post)
	}
	if post.DiscoverySource != "passive_observed" {
		t.Errorf("post-confirmation DiscoverySource = %q; want retained passive_observed", post.DiscoverySource)
	}
	if post.VerificationState != "identity_confirmed" {
		t.Errorf("post-upgrade VerificationState = %q; want identity_confirmed", post.VerificationState)
	}
}

func TestAddressTableInserter_ConcurrentLookupAndInserterEndToEnd(t *testing.T) {
	reg := registry.NewDeviceRegistry(nil)
	table := NewAddressTable(reg)
	inserter := newAddressTableTestInserter(table, defaultAddressTableConfig)

	stop := make(chan struct{})
	var inserterCalls uint64
	var writerWg sync.WaitGroup
	var readerWg sync.WaitGroup

	writerWg.Add(1)
	go func() {
		defer writerWg.Done()
		i := 0
		for {
			select {
			case <-stop:
				return
			default:
			}

			addr := byte(0x10 + byte(i%240))
			event := atrPassiveTransactionEvent(time.Now().UTC(), 0xF1, addr, protocol.SymbolAck)
			inserter.OnPassiveClassifiedEvent(event)
			atomic.AddUint64(&inserterCalls, 1)
			i++
		}
	}()

	deadline := time.Now().Add(2 * time.Second)
	for atomic.LoadUint64(&inserterCalls) == 0 {
		if time.Now().After(deadline) {
			close(stop)
			writerWg.Wait()
			t.Fatal("inserter goroutine made no calls within 2s")
		}
		time.Sleep(time.Microsecond)
	}

	const numReaders = 4
	for r := 0; r < numReaders; r++ {
		readerWg.Add(1)
		go func() {
			defer readerWg.Done()
			for j := 0; j < 500; j++ {
				addr := byte(0x10 + byte(j%240))
				_, _ = table.Lookup(addr)
			}
		}()
	}

	readerWg.Wait()
	close(stop)
	writerWg.Wait()
}

func TestCompanionInsert_AdmitsAtOrAfterInterval(t *testing.T) {
	for _, tc := range []struct {
		name   string
		offset time.Duration
	}{
		{name: "exactly_at_interval", offset: 5 * time.Second},
		{name: "after_interval", offset: 9 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			table, inserter := newATRInsertionHarness(t, defaultAddressTableConfig)
			var newInsertions int
			inserter.enrichmentRefreshFn = func() { newInsertions++ }
			base := atrBaseTime()
			inserter.OnPassiveClassifiedEvent(atrPassiveTransactionEvent(base, 0xF1, 0x99, protocol.SymbolAck))
			if newInsertions != 2 {
				t.Fatalf("new insertions after first observation = %d; want 2 (source and target)", newInsertions)
			}
			assertATRSlotAbsent(t, table, 0xF6)
			inserter.OnPassiveClassifiedEvent(atrPassiveTransactionEvent(base.Add(tc.offset), 0xF1, 0x99, protocol.SymbolAck))
			requireATRObservation(t, inserter, 0xF1, 2, base)
			companion := requireATRSlot(t, table, 0xF6)
			if companion.Role != "target" || companion.DiscoverySource != "passive_observed" || companion.VerificationState != "corroborated" {
				t.Fatalf("slot[0xF6] = %+v; want passive_observed corroborated target", companion)
			}
			if newInsertions != 3 {
				t.Fatalf("new insertions after corroboration = %d; want 3 (companion inserted once)", newInsertions)
			}
			requireATRAliased(t, table, 0xF1, 0xF6)
			inserter.OnPassiveClassifiedEvent(atrPassiveTransactionEvent(base.Add(tc.offset+time.Second), 0xF1, 0x99, protocol.SymbolAck))
			if newInsertions != 3 {
				t.Fatalf("new insertions after a later observation = %d; want 3 (no second companion insertion)", newInsertions)
			}
			requireATRObservation(t, inserter, 0xF1, 2, base)
			requireATRAliased(t, table, 0xF1, 0xF6)
		})
	}
}

func TestCompanionInsert_FailsClosed(t *testing.T) {
	base := atrBaseTime()
	ack := func(at time.Time, source byte) engine.PassiveClassifiedEvent {
		return atrPassiveTransactionEvent(at, source, 0x99, protocol.SymbolAck)
	}
	burst := make([]engine.PassiveClassifiedEvent, 0, 1000)
	for k := 0; k < 1000; k++ {
		burst = append(burst, ack(base.Add(time.Duration(k)*4*time.Millisecond), 0xF1))
	}

	for _, tc := range []struct {
		name        string
		admitted    byte
		events      []engine.PassiveClassifiedEvent
		absent      []byte
		wantNoState bool
	}{
		{
			name:   "repeated_timestamp",
			events: []engine.PassiveClassifiedEvent{ack(base, 0xF1), ack(base, 0xF1), ack(base, 0xF1)},
			absent: []byte{0xF6},
		},
		{
			name:   "reordered_timestamps",
			events: []engine.PassiveClassifiedEvent{ack(base.Add(10*time.Second), 0xF1), ack(base, 0xF1), ack(base.Add(12*time.Second), 0xF1)},
			absent: []byte{0xF6},
		},
		{
			name:        "zero_timestamps",
			events:      []engine.PassiveClassifiedEvent{ack(time.Time{}, 0xF1), ack(time.Time{}, 0xF1)},
			absent:      []byte{0xF6},
			wantNoState: true,
		},
		{
			name:   "zero_then_late_timestamp",
			events: []engine.PassiveClassifiedEvent{ack(time.Time{}, 0xF1), ack(base.Add(time.Hour), 0xF1)},
			absent: []byte{0xF6},
		},
		{
			name:   "burst_inside_interval",
			events: burst,
			absent: []byte{0xF6},
		},
		{
			name: "negative_acknowledgements",
			events: []engine.PassiveClassifiedEvent{
				atrPassiveTransactionEvent(base, 0xF1, 0x99, protocol.SymbolNack),
				atrPassiveTransactionEvent(base.Add(10*time.Second), 0xF1, 0x99, protocol.SymbolNack),
			},
			absent:      []byte{0xF1, 0xF6},
			wantNoState: true,
		},
		{
			name: "positive_then_negative_acknowledgement",
			events: []engine.PassiveClassifiedEvent{
				ack(base, 0xF1),
				atrPassiveTransactionEvent(base.Add(10*time.Second), 0xF1, 0x99, protocol.SymbolNack),
			},
			absent: []byte{0xF6},
		},
		{
			name: "acknowledgement_position_ff",
			events: []engine.PassiveClassifiedEvent{
				atrPassiveTransactionEvent(base, 0xF1, 0x99, 0xFF),
				atrPassiveTransactionEvent(base.Add(10*time.Second), 0xF1, 0x99, 0xFF),
			},
			absent:      []byte{0xF1, 0xF6},
			wantNoState: true,
		},
		{
			name:        "gateway_own_source",
			admitted:    0x7F,
			events:      []engine.PassiveClassifiedEvent{ack(base, 0x7F), ack(base.Add(10*time.Second), 0x7F)},
			absent:      []byte{0x7F, 0x84},
			wantNoState: true,
		},
		{
			name:        "source_ff_on_acknowledged_path",
			events:      []engine.PassiveClassifiedEvent{ack(base, 0xFF), ack(base.Add(10*time.Second), 0xFF)},
			absent:      []byte{0x04},
			wantNoState: true,
		},
		{
			name:   "broadcast_inside_interval",
			events: []engine.PassiveClassifiedEvent{atrPassiveBroadcastEvent(base, 0xF1), atrPassiveBroadcastEvent(base.Add(2*time.Second), 0xF1)},
			absent: []byte{0xF1, 0xF6},
		},
		{
			name:   "broadcast_zero_then_late_timestamp",
			events: []engine.PassiveClassifiedEvent{atrPassiveBroadcastEvent(time.Time{}, 0xF1), atrPassiveBroadcastEvent(base.Add(time.Hour), 0xF1)},
			absent: []byte{0xF1, 0xF6},
		},
		{
			name:        "companion_address_as_source",
			events:      []engine.PassiveClassifiedEvent{ack(base, 0x15), ack(base.Add(10*time.Second), 0x15)},
			absent:      []byte{0x10},
			wantNoState: true,
		},
		{
			name:        "source_without_companion",
			events:      []engine.PassiveClassifiedEvent{ack(base, 0x26), ack(base.Add(10*time.Second), 0x26)},
			absent:      []byte{0x21, 0x2B},
			wantNoState: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := defaultAddressTableConfig
			if tc.admitted != 0 {
				admitted := tc.admitted
				cfg.AdmittedSource = func() byte { return admitted }
			}
			table, inserter := newATRInsertionHarness(t, cfg)
			for _, event := range tc.events {
				inserter.OnPassiveClassifiedEvent(event)
			}
			for _, address := range tc.absent {
				assertATRSlotAbsent(t, table, address)
			}
			for source, observation := range inserter.observationsByAddr {
				if observation.PositiveACKCount >= 2 {
					t.Fatalf("observationsByAddr[0x%02X] = %+v; want fewer than two qualifying observations", source, observation)
				}
			}
			if tc.wantNoState && len(inserter.observationsByAddr) != 0 {
				t.Fatalf("observationsByAddr = %+v; want no corroboration state", inserter.observationsByAddr)
			}
		})
	}
}

func TestCompanionInsert_BroadcastPathUsesSameInterval(t *testing.T) {
	table, inserter := newATRInsertionHarness(t, defaultAddressTableConfig)
	base := atrBaseTime()
	inserter.OnPassiveClassifiedEvent(atrPassiveBroadcastEvent(base, 0xFF))
	inserter.OnPassiveClassifiedEvent(atrPassiveBroadcastEvent(base.Add(2*time.Second), 0xFF))
	assertATRSlotAbsent(t, table, 0xFF)
	assertATRSlotAbsent(t, table, 0x04)
	inserter.OnPassiveClassifiedEvent(atrPassiveBroadcastEvent(base.Add(5*time.Second), 0xFF))
	requireATRSlot(t, table, 0xFF)
	requireATRSlot(t, table, 0x04)
	requireATRAliased(t, table, 0xFF, 0x04)
}

func TestCompanionInsert_CurrentIdentityWitnessAdmitsOnFirstACK(t *testing.T) {
	table, inserter := newATRInsertionHarness(t, defaultAddressTableConfig)
	var observed, probed []byte
	refreshes := 0
	inserter.runtimeStateObserver = func(addr byte, _ time.Time, _ string) { observed = append(observed, addr) }
	inserter.enrichmentIdentityProbeFn = func(addr byte) { probed = append(probed, addr) }
	inserter.enrichmentRefreshFn = func() { refreshes++ }
	table.reg.Register(atrQualifiedIdentity(0x10, "SN-SYNTH-WITNESS"))
	base := atrBaseTime()
	inserter.OnPassiveClassifiedEvent(atrPassiveTransactionEvent(base, 0x10, 0x99, protocol.SymbolAck))
	if refreshes < 2 {
		t.Fatalf("discovery refresh count = %d; want a refresh for the witness-admitted companion as well", refreshes)
	}
	companion := requireATRSlot(t, table, 0x15)
	if companion.Role != "target" || companion.DiscoverySource != "passive_observed" || companion.VerificationState != "corroborated" {
		t.Fatalf("slot[0x15] = %+v; want passive_observed corroborated target", companion)
	}
	snapshot, ok := table.reg.LookupSlotSnapshot(0x15)
	if !ok || !snapshot.LastObservedAt.Equal(base) || snapshot.Role != registry.SlotRoleSlave {
		t.Fatalf("registry slot[0x15] = %+v, present=%v; want target observed at %v", snapshot, ok, base)
	}
	requireATRAliased(t, table, 0x10, 0x15)
	requireATRObservation(t, inserter, 0x10, 1, base)
	if !containsATRAddress(observed, 0x15) {
		t.Fatalf("runtime-state observer addresses = % X; want 0x15", observed)
	}
	if !containsATRAddress(probed, 0x15) {
		t.Fatalf("identity probe addresses = % X; want 0x15", probed)
	}
}

func newATRInsertionHarness(t *testing.T, cfg addressTableTestConfig) (*AddressTable, *AddressTableInserter) {
	t.Helper()

	table := NewAddressTable()
	inserter := newAddressTableTestInserter(table, cfg)
	return table, inserter
}

func atrPassiveTransactionEvent(observedAt time.Time, source, target, ack byte) engine.PassiveClassifiedEvent {
	return engine.PassiveClassifiedEvent{
		Kind: engine.PassiveClassifiedEventTransaction, FrameType: protocol.FrameTypeInitiatorTarget,
		Request:    protocol.Frame{Source: source, Target: target, Primary: 0xB5, Secondary: 0x24, Data: []byte{0x01}},
		HasRequest: true, ObservedAt: observedAt,
		ACKCorrelation: engine.PassiveACKCorrelation{
			Byte: ack, Position: engine.PassiveACKPositionRequestACK,
			CompleteRequest: true, Correlator: engine.PassiveACKCorrelatorM2A,
		},
	}
}

func atrBaseTime() time.Time {
	return time.Date(2026, time.January, 5, 12, 0, 0, 0, time.UTC)
}

func atrPassiveBroadcastEvent(observedAt time.Time, source byte) engine.PassiveClassifiedEvent {
	return engine.PassiveClassifiedEvent{
		Kind:      engine.PassiveClassifiedEventBroadcastFrame,
		FrameType: protocol.FrameTypeBroadcast,
		Request: protocol.Frame{
			Source:    source,
			Target:    protocol.AddressBroadcast,
			Primary:   0xB5,
			Secondary: 0x16,
			Data:      []byte{0x01},
		},
		HasRequest: true,
		ObservedAt: observedAt,
	}
}

func atrQualifiedIdentity(address byte, serial string) registry.DeviceInfo {
	return registry.DeviceInfo{
		Address:      address,
		Manufacturer: "ACME",
		DeviceID:     "REGULATOR",
		SerialNumber: serial,
	}
}

func requireATRObservation(t *testing.T, inserter *AddressTableInserter, source byte, wantCount int, wantFirst time.Time) {
	t.Helper()

	observation, ok := inserter.observationsByAddr[source]
	if !ok {
		t.Fatalf("observationsByAddr[0x%02X] missing; want count=%d first=%v", source, wantCount, wantFirst)
	}
	if observation.PositiveACKCount != wantCount || !observation.FirstPositiveAt.Equal(wantFirst) {
		t.Fatalf("observationsByAddr[0x%02X] = %+v; want count=%d first=%v", source, observation, wantCount, wantFirst)
	}
}

func requireATRAliased(t *testing.T, table *AddressTable, a, b byte) {
	t.Helper()

	entryA, okA := table.reg.Lookup(a)
	entryB, okB := table.reg.Lookup(b)
	if !okA || !okB {
		t.Fatalf("registry.Lookup ok: 0x%02X=%v 0x%02X=%v; want both true", a, okA, b, okB)
	}
	if entryA.PrimaryDisplayAddress() != entryB.PrimaryDisplayAddress() {
		t.Fatalf("canonical pair 0x%02X / 0x%02X not aliased: primaries 0x%02X and 0x%02X", a, b, entryA.PrimaryDisplayAddress(), entryB.PrimaryDisplayAddress())
	}
}

func containsATRAddress(addresses []byte, want byte) bool {
	for _, address := range addresses {
		if address == want {
			return true
		}
	}
	return false
}

func requireATRSlot(t *testing.T, table *AddressTable, address byte) *AddressSlot {
	t.Helper()

	slot, ok := table.Lookup(address)
	if !ok {
		t.Fatalf("AddressTable.Lookup(0x%02X) ok = false; want true", address)
	}
	if slot == nil {
		t.Fatalf("AddressTable.Lookup(0x%02X) slot = nil; want AddressSlot", address)
	}
	return slot
}

func assertATRSlotAbsent(t *testing.T, table *AddressTable, address byte) {
	t.Helper()

	slot, ok := table.Lookup(address)
	if ok || slot != nil {
		t.Fatalf("AddressTable.Lookup(0x%02X) = (%+v, %v); want (nil, false)", address, slot, ok)
	}
}

func TestBackfillUnidentifiedAddresses_ProbesUnidentifiedOnly(t *testing.T) {
	t.Parallel()

	reg := registry.NewDeviceRegistry(nil)
	reg.Register(registry.DeviceInfo{Address: 0x10}) // empty manufacturer → probe
	reg.Register(registry.DeviceInfo{
		Address:      0x20,
		Manufacturer: "Vaillant",
	})
	reg.Register(registry.DeviceInfo{
		Address:      0x30,
		Manufacturer: "Vaillant",
		SerialNumber: "SN-FULLY-IDENTIFIED", // → no probe
	})

	table := NewAddressTable(reg)
	inserter := newAddressTableTestInserter(table, defaultAddressTableConfig)

	probed := make(map[byte]int)
	inserter.enrichmentIdentityProbeFn = func(addr byte) {
		probed[addr]++
	}

	inserter.BackfillUnidentifiedAddresses()
	if probed[0x10] == 0 {
		t.Errorf("0x10 (empty manufacturer) was not probed; want >= 1 probe call")
	}
	if probed[0x20] == 0 {
		t.Errorf("0x20 (Vaillant + empty SerialNumber) was not probed; want >= 1 probe call")
	}
	if probed[0x30] != 0 {
		t.Errorf("0x30 (fully identified) was probed %d times; want 0", probed[0x30])
	}
}

func TestBackfillUnidentifiedAddresses_ProbesAllAliasesForMergedEntries(t *testing.T) {
	t.Parallel()

	reg := registry.NewDeviceRegistry(nil)
	reg.Register(registry.DeviceInfo{Address: 0x10, SerialNumber: "SN-X"})
	reg.Register(registry.DeviceInfo{Address: 0x15, SerialNumber: "SN-Y"})
	if err := reg.AliasAddresses(0x10, 0x15); err != nil {
		t.Fatalf("AliasAddresses error = %v", err)
	}

	table := NewAddressTable(reg)
	inserter := newAddressTableTestInserter(table, defaultAddressTableConfig)

	probed := make(map[byte]int)
	inserter.enrichmentIdentityProbeFn = func(addr byte) {
		probed[addr]++
	}

	inserter.BackfillUnidentifiedAddresses()
	if probed[0x10] == 0 {
		t.Errorf("0x10 alias was not probed")
	}
	if probed[0x15] == 0 {
		t.Errorf("0x15 alias was not probed")
	}
}

func TestCanonicalAddressTableSnapshot_ObservedReflected(t *testing.T) {
	table, inserter := newATRInsertionHarness(t, defaultAddressTableConfig)
	inserter.OnPassiveClassifiedEvent(atrPassiveTransactionEvent(time.Now().UTC(), 0xF1, 0x99, protocol.SymbolAck))

	snap := table.CanonicalAddressTableSnapshot()
	var sourceView, companionView *CanonicalAddressView
	for i := range snap {
		if snap[i].Address == 0xF1 {
			sourceView = &snap[i]
		}
		if snap[i].Address == 0xF6 {
			companionView = &snap[i]
		}
	}
	if sourceView == nil || companionView == nil {
		t.Fatalf("snapshot missing 0xF1 or 0xF6 view: 0xF1=%v 0xF6=%v", sourceView, companionView)
	}
	if !sourceView.Observed {
		t.Errorf("0xF1 view.Observed = false; want true after passive observation")
	}
	if sourceView.DiscoverySource != "passive_observed" {
		t.Errorf("0xF1 view.DiscoverySource = %q; want passive_observed", sourceView.DiscoverySource)
	}
	if string(sourceView.PriorityTier) != "p1" {
		t.Errorf("0xF1 view.PriorityTier = %q; want p1", sourceView.PriorityTier)
	}
	if companionView.Observed {
		t.Errorf("0xF6 view.Observed = true; want false (companion-corroboration not yet satisfied)")
	}
}

func TestCanonicalAddressTableSnapshot_PeerAndRoleCorrect(t *testing.T) {
	table := NewAddressTable()
	snap := table.CanonicalAddressTableSnapshot()

	cases := []struct {
		addr     byte
		wantRole string
		wantPeer byte
	}{
		{0x10, "initiator", 0x15},
		{0x15, "target", 0x10},
		{0xF1, "initiator", 0xF6},
		{0xF6, "target", 0xF1},
		{0xFF, "initiator", 0x04},
		{0x04, "target", 0xFF},
		{0x7F, "initiator", 0x84},
		{0x84, "target", 0x7F},
	}
	for _, tc := range cases {
		var found *CanonicalAddressView
		for i := range snap {
			if snap[i].Address == tc.addr {
				found = &snap[i]
				break
			}
		}
		if found == nil {
			t.Errorf("snapshot missing 0x%02X", tc.addr)
			continue
		}
		if found.Role != tc.wantRole {
			t.Errorf("0x%02X view.Role = %q; want %q", tc.addr, found.Role, tc.wantRole)
		}
		if found.PeerAddress != tc.wantPeer {
			t.Errorf("0x%02X view.PeerAddress = 0x%02X; want 0x%02X", tc.addr, found.PeerAddress, tc.wantPeer)
		}
	}
}

func TestSnapshotTargetAddressForRouting_ParityWithLive(t *testing.T) {
	t.Parallel()

	reg := registry.NewDeviceRegistry(nil)
	reg.Register(registry.DeviceInfo{Address: 0x10, SerialNumber: "SN-X"})
	reg.Register(registry.DeviceInfo{Address: 0x15, SerialNumber: "SN-Y"})
	if err := reg.AliasAddresses(0x10, 0x15); err != nil {
		t.Fatalf("AliasAddresses error = %v", err)
	}

	entry, _ := reg.Lookup(0x10)
	snap, _ := reg.LookupEntrySnapshot(0x10)

	gotEntry := liveTargetAddressForRouting(entry)
	gotSnap := SnapshotTargetAddressForRouting(snap)
	if gotEntry != gotSnap {
		t.Errorf("liveTargetAddressForRouting=0x%02X != SnapshotTargetAddressForRouting=0x%02X (parity violation)", gotEntry, gotSnap)
	}

	addrs := snap.Addresses
	found := false
	for _, a := range addrs {
		if a == gotSnap {
			found = true
		}
	}
	if !found {
		t.Errorf("SnapshotTargetAddressForRouting returned 0x%02X but Addresses=%v", gotSnap, addrs)
	}
}

func TestSnapshotContainsAddress_AliasResolutionParity(t *testing.T) {
	t.Parallel()

	reg := registry.NewDeviceRegistry(nil)
	reg.Register(registry.DeviceInfo{Address: 0x10, SerialNumber: "SN-X"})
	reg.Register(registry.DeviceInfo{Address: 0x15, SerialNumber: "SN-Y"})
	if err := reg.AliasAddresses(0x10, 0x15); err != nil {
		t.Fatalf("AliasAddresses error = %v", err)
	}

	entry, entryOK := reg.Lookup(0x10)
	if !entryOK {
		t.Fatalf("Lookup(0x10) ok=false")
	}
	snap, snapOK := reg.LookupEntrySnapshot(0x10)
	if !snapOK {
		t.Fatalf("LookupEntrySnapshot(0x10) ok=false")
	}

	cases := []struct {
		addr byte
		want bool
		desc string
	}{
		{0x10, true, "primary"},
		{0x15, true, "alias"},
		{0x42, false, "miss"},
	}
	for _, tc := range cases {
		gotEntry := liveContainsAddress(entry, tc.addr)
		gotSnap := SnapshotContainsAddress(snap, tc.addr)
		if gotEntry != tc.want {
			t.Errorf("%s: liveContainsAddress(entry, 0x%02X) = %v; want %v", tc.desc, tc.addr, gotEntry, tc.want)
		}
		if gotSnap != tc.want {
			t.Errorf("%s: SnapshotContainsAddress(snap, 0x%02X) = %v; want %v", tc.desc, tc.addr, gotSnap, tc.want)
		}
		if gotEntry != gotSnap {
			t.Errorf("%s: liveContainsAddress=%v != SnapshotContainsAddress=%v for 0x%02X (parity violation — promoter migration would change behavior)", tc.desc, gotEntry, gotSnap, tc.addr)
		}
	}
}

type addressTableTestConfig struct {
	AdmittedSource                        func() byte
	PassiveCompanionCorroborationInterval time.Duration
}

var defaultAddressTableConfig = addressTableTestConfig{AdmittedSource: func() byte { return 0xF0 }}

func newAddressTableTestInserter(table *AddressTable, cfg addressTableTestConfig) *AddressTableInserter {
	source := byte(0)
	if cfg.AdmittedSource != nil {
		source = cfg.AdmittedSource()
	}
	companion, _ := protocol.CompanionOfSource(source)
	inserter := newAddressTableInserter(table, source, companion)
	if cfg.PassiveCompanionCorroborationInterval > 0 {
		inserter.corroborationInterval = cfg.PassiveCompanionCorroborationInterval
	}
	return inserter
}

func liveTargetAddressForRouting(entry registry.DeviceEntry) byte {
	if entry == nil {
		return 0
	}
	if addr, ok := entry.AddressByRole(registry.SlotRoleSlave); ok {
		return addr
	}
	return entry.PrimaryDisplayAddress()
}

func liveContainsAddress(entry registry.DeviceEntry, addr byte) bool {
	if entry == nil {
		return false
	}
	for _, face := range entry.Addresses() {
		if face == addr {
			return true
		}
	}
	return false
}

type addressTableNotice struct {
	addr   byte
	at     time.Time
	source string
}

func TestAddressTableObserverReportsDirectAndInferredAddressesOnce(t *testing.T) {
	for _, witness := range []bool{false, true} {
		table, inserter := newATRInsertionHarness(t, defaultAddressTableConfig)
		if witness {
			table.reg.Register(atrQualifiedIdentity(0x10, "SYNTHETIC"))
		}
		var notices []addressTableNotice
		inserter.runtimeStateObserver = func(addr byte, at time.Time, source string) {
			notices = append(notices, addressTableNotice{addr, at, source})
		}
		base := atrBaseTime()
		next := base.Add(5 * time.Second)
		inserter.OnPassiveClassifiedEvent(atrPassiveTransactionEvent(base, 0x10, 0x15, protocol.SymbolAck))
		inserter.OnPassiveClassifiedEvent(atrPassiveTransactionEvent(next, 0x10, 0x15, protocol.SymbolAck))
		want := []addressTableNotice{
			{0x10, base, "passive_observed"}, {0x15, base, "passive_observed"},
			{0x10, next, "passive_observed"}, {0x15, next, "passive_observed"},
		}
		if !slices.Equal(notices, want) {
			t.Fatalf("witness=%v: observation notices = %+v, want %+v", witness, notices, want)
		}
	}
}

func TestAddressTableRefreshesExistingPassiveSlotEvidence(t *testing.T) {
	const source, target = 0x10, 0x99
	base := atrBaseTime()
	table, inserter := newATRInsertionHarness(t, defaultAddressTableConfig)
	devices := table.reg
	devices.RegisterStaticSeed(registry.DeviceInfo{Address: target}, registry.SlotRoleSlave, base)
	var notices []addressTableNotice
	inserter.runtimeStateObserver = func(addr byte, at time.Time, source string) {
		notices = append(notices, addressTableNotice{addr, at, source})
	}
	assertSlot := func(addr byte, first, last time.Time, origin registry.DiscoverySource, verification registry.VerificationState) {
		t.Helper()
		slot, ok := devices.LookupSlotSnapshot(addr)
		if !ok || !slot.FirstObservedAt.Equal(first) || !slot.LastObservedAt.Equal(last) ||
			slot.DiscoverySource != origin || slot.VerificationState != verification {
			t.Fatalf("slot %02x = %+v after observation", addr, slot)
		}
	}
	first, latest, late := base.Add(time.Second), base.Add(3*time.Second), base.Add(2*time.Second)
	inserter.OnPassiveClassifiedEvent(atrPassiveTransactionEvent(first, source, target, protocol.SymbolAck))
	assertSlot(target, base, first, registry.DiscoverySourceStaticSeed, registry.VerificationStateCorroborated)
	inserter.OnPassiveClassifiedEvent(atrPassiveTransactionEvent(latest, source, target, protocol.SymbolAck))
	assertSlot(source, first, latest, registry.DiscoverySourcePassiveObserved, registry.VerificationStateCorroborated)
	assertSlot(target, base, latest, registry.DiscoverySourceStaticSeed, registry.VerificationStateCorroborated)
	devices.Register(registry.DeviceInfo{Address: target, Manufacturer: "Synthetic", DeviceID: "DEVICE", SerialNumber: "SYNTHETIC"})
	confirmed, _ := devices.LookupSlotSnapshot(target)
	inserter.OnPassiveClassifiedEvent(atrPassiveTransactionEvent(late, source, target, protocol.SymbolAck))
	assertSlot(source, first, latest, registry.DiscoverySourcePassiveObserved, registry.VerificationStateCorroborated)
	assertSlot(target, base, confirmed.LastObservedAt, registry.DiscoverySourceStaticSeed, registry.VerificationStateIdentityConfirmed)
	var want []addressTableNotice
	for _, at := range []time.Time{first, latest, late} {
		want = append(want, addressTableNotice{source, at, runtimeSourcePassiveObserved}, addressTableNotice{target, at, runtimeSourcePassiveObserved})
	}
	if !slices.Equal(notices, want) {
		t.Fatalf("runtime observations = %+v, want %+v", notices, want)
	}
}

func TestAddressTableFollowsStartupAdmissionOnThePassiveLane(t *testing.T) {
	stream := newPassiveFixtureStream()
	t.Cleanup(func() { _ = stream.Close() })
	built := constructAdmissionFlow(t, `{"protocol":"tcp-plain","scan_source":49,"companion_target":54}`,
		`{"broadcast_listen":true,"startup_source_override":49}`, stream, retainedDiscoveryReply)
	observations := make(chan addressTableNotice, 12)
	if err := built.factory.AttachRuntimeStateObserver(built.key, func(addr byte, at time.Time, source string) {
		observations <- addressTableNotice{addr, at, source}
	}); err != nil {
		t.Fatal(err)
	}
	startSteppedPassFixture(t, built, newIndexedSession(built.key))
	table, err := built.factory.AddressTable(built.key)
	if err != nil {
		t.Fatal(err)
	}
	if table.reg != built.substrate.Registry || built.addressTableDone == nil {
		t.Fatal("address table did not bind to the admitted instance's registry and passive lane")
	}
	send := func(source, target byte) {
		stream.exchange(t, protocol.Frame{Source: source, Target: target, Primary: 7, Secondary: 4}, []byte{0x11})
	}
	send(0x31, 0x08)
	send(0x36, 0x08)
	send(0x10, 0x36)
	send(0x10, 0x15)
	for _, addr := range []byte{0x10, 0x10, 0x15} {
		select {
		case received := <-observations:
			if received.addr != addr || received.at.IsZero() || received.source != "passive_observed" {
				t.Fatalf("observation = %+v, want 0x%02X with a passive source and timestamp", received, addr)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("no passive observation for 0x%02X", addr)
		}
	}
	waitSubstrate(t, "passive target registered", func() bool {
		slot, ok := table.Lookup(0x15)
		return ok && slot.DiscoverySource == "passive_observed"
	})
	assertSubstrateStop(t, built)
	assertATRSlotAbsent(t, table, 0x31)
	assertATRSlotAbsent(t, table, 0x36)
	assertATRSlotAbsent(t, table, 0x08)
	if len(observations) != 0 {
		t.Fatalf("unexpected observations left after Stop: %d", len(observations))
	}
}

func TestAddressTableDoesNotBindBeforeAdmissionOrOnLentSubstrate(t *testing.T) {
	for _, lent := range []bool{false, true} {
		stream := newPassiveFixtureStream()
		built := constructAdmissionFlow(t, `{"protocol":"tcp-plain","scan_source":49,"companion_target":54}`,
			`{"broadcast_listen":true,"startup_source_override":49}`, stream, retainedDiscoveryReply)
		t.Cleanup(func() { _ = stream.Close() })
		open := built.open
		built.open = func(ctx context.Context, cfg owner.Config) (owner.Substrate, error) {
			substrate, err := open(ctx, cfg)
			substrate.Lent = lent
			return substrate, err
		}
		if !lent {
			awaitFactoryAdmission(t, built)
		}
		startSteppedPassFixture(t, built, newIndexedSession(built.key))
		if built.addressTableDone != nil || (built.addressTable != nil) == lent {
			t.Fatalf("lent=%v: address table = %v, worker done = %v", lent, built.addressTable != nil, built.addressTableDone != nil)
		}
		if lent {
			admitFactoryInstance(t, built, 0x33, 0xF6)
			if built.addressTableDone != nil || built.addressTable != nil {
				t.Fatal("explicit admission started an owned address table on a lent substrate")
			}
		}
	}
}

func TestAddressTableFollowsExplicitAdmissionOnThePassiveLane(t *testing.T) {
	stream := newPassiveFixtureStream()
	t.Cleanup(func() { _ = stream.Close() })
	built := constructAdmissionFlow(t, `{"protocol":"tcp-plain","scan_source":49,"companion_target":54}`,
		`{"broadcast_listen":true,"startup_source_override":49}`, stream, retainedDiscoveryReply)
	observations := make(chan addressTableNotice, 12)
	if err := built.factory.AttachRuntimeStateObserver(built.key, func(addr byte, at time.Time, source string) {
		observations <- addressTableNotice{addr, at, source}
	}); err != nil {
		t.Fatal(err)
	}
	awaitFactoryAdmission(t, built)
	startSteppedPassFixture(t, built, newIndexedSession(built.key))
	if built.addressTableDone != nil {
		t.Fatal("address table worker started before explicit admission")
	}
	table, err := built.factory.AddressTable(built.key)
	if err != nil {
		t.Fatal(err)
	}
	var workers []<-chan struct{}
	for _, pair := range [][2]byte{{0x33, 0xF6}, {0x31, 0x36}} {
		source, companion := pair[0], pair[1]
		admitFactoryInstance(t, built, source, companion)
		if built.addressTableDone == nil {
			t.Fatal("explicit admission did not bind the address table worker")
		}
		workers = append(workers, built.addressTableDone)
		for _, frame := range []protocol.Frame{
			{Source: source, Target: 0x08, Primary: 7, Secondary: 4},
			{Source: companion, Target: 0x08, Primary: 7, Secondary: 4},
			{Source: 0x10, Target: companion, Primary: 7, Secondary: 4},
			{Source: 0x10, Target: 0x15, Primary: 7, Secondary: 4},
		} {
			stream.exchange(t, frame, []byte{0x11})
		}
		for _, addr := range []byte{0x10, 0x10, 0x15} {
			select {
			case got := <-observations:
				if got.addr != addr || got.at.IsZero() || got.source != "passive_observed" {
					t.Fatalf("observation = %+v, want 0x%02X with a passive source and timestamp", got, addr)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("no passive observation for 0x%02X", addr)
			}
		}
		assertATRSlotAbsent(t, table, source)
		assertATRSlotAbsent(t, table, companion)
	}
	if slot, ok := table.Lookup(0x15); !ok || slot.DiscoverySource != "passive_observed" {
		t.Fatalf("passive target slot = %+v, present=%v", slot, ok)
	}
	assertSubstrateStop(t, built)
	for _, done := range workers {
		select {
		case <-done:
		default:
			t.Fatal("Stop returned before an address table worker exited")
		}
	}
	if len(observations) != 0 {
		t.Fatalf("unexpected observations left after Stop: %d", len(observations))
	}
}
