package driver

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/providers/vaillant"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/router"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestEvictionBlocklistMarksClearsAndReevicts(t *testing.T) {
	blocklist := newEvictionBlocklist()
	addr := byte(0x08)
	if _, evicted := blocklist.evictionTime(addr); evicted {
		t.Fatal("fresh blocklist already contains the address")
	}

	first := time.Unix(1, 0)
	blocklist.markEvicted(addr, first)
	if at, evicted := blocklist.evictionTime(addr); !evicted || at.IsZero() || !at.Equal(first) {
		t.Fatalf("eviction = %v, %t; want %v", at, evicted, first)
	}
	if _, evicted := blocklist.evictionTime(0x15); evicted {
		t.Fatal("eviction blocked a different address")
	}

	blocklist.clear(addr)
	if _, evicted := blocklist.evictionTime(addr); evicted {
		t.Fatal("fresh passive observation did not clear the eviction")
	}

	later := first.Add(time.Millisecond)
	blocklist.markEvicted(addr, later)
	blocklist.markEvicted(addr, later)
	if at, evicted := blocklist.evictionTime(addr); !evicted || !at.After(first) || !at.Equal(later) {
		t.Fatalf("re-eviction = %v, %t; want %v", at, evicted, later)
	}
}

func TestRevalidationRotationResetsOnlyAfterAllMembersWereProbed(t *testing.T) {
	rotation := newRevalidationRotation()
	addrs := []byte{0x08, 0x15, 0xF6}
	if rotation.shouldSkip(0x08) || rotation.resetIfRoundComplete(nil) {
		t.Fatal("fresh rotation skipped an address or reset an empty round")
	}
	rotation.markProbed(0x08)
	if !rotation.shouldSkip(0x08) || rotation.shouldSkip(0x15) {
		t.Fatal("rotation did not skip only the probed address")
	}
	rotation.markProbed(0x15)
	if rotation.resetIfRoundComplete(addrs) || rotation.shouldSkip(0xF6) {
		t.Fatal("partial round incorrectly reset or skipped an unprobed member")
	}
	rotation.markProbed(0xF6)
	if !rotation.resetIfRoundComplete(addrs) {
		t.Fatal("complete round did not reset")
	}
	for _, addr := range addrs {
		if rotation.shouldSkip(addr) {
			t.Errorf("address %02x was skipped after round reset", addr)
		}
	}
}

type runtimeHookCall struct {
	verb, source string
	addr         byte
	at           time.Time
	member       KnownBusMember
}

type revalidationHookFixture struct {
	members  []KnownBusMember
	calls    []runtimeHookCall
	self     chan RuntimeBusSelf
	onState  func()
	onUpsert func(KnownBusMember)
}

func (h *revalidationHookFixture) State() []KnownBusMember {
	if h.onState != nil {
		h.onState()
	}
	return slices.Clone(h.members)
}

func (h *revalidationHookFixture) UpsertKnownBusMember(member KnownBusMember) {
	h.calls = append(h.calls, runtimeHookCall{verb: "upsert", addr: member.Addr, member: member})
	h.store(member)
	if h.onUpsert != nil {
		h.onUpsert(member)
	}
}

func (h *revalidationHookFixture) RefreshKnownBusMemberPresence(addr byte, at time.Time, source string) {
	h.calls = append(h.calls, runtimeHookCall{verb: "refresh", addr: addr, at: at, source: source})
	member := KnownBusMember{Addr: addr, Confidence: "corroborated"}
	for _, existing := range h.members {
		if existing.Addr == addr {
			member = existing
			break
		}
	}
	member.LastSeenAt, member.LastSource = at, source
	h.store(member)
}

func (h *revalidationHookFixture) EvictKnownBusMember(addr byte) {
	h.calls = append(h.calls, runtimeHookCall{verb: "evict", addr: addr})
	h.members = slices.DeleteFunc(h.members, func(member KnownBusMember) bool { return member.Addr == addr })
}

func (h *revalidationHookFixture) UpdateSelf(self RuntimeBusSelf) {
	h.self <- self
}

func (h *revalidationHookFixture) store(member KnownBusMember) {
	for i, existing := range h.members {
		if existing.Addr == member.Addr {
			h.members[i] = member
			return
		}
	}
	h.members = append(h.members, member)
}

func revalidationReply(request protocol.Frame) *protocol.Frame {
	return &protocol.Frame{
		Source: request.Target, Target: request.Source, Primary: request.Primary, Secondary: request.Secondary,
		Data: []byte{1, 'S', 'Y', 'N', 'T', 'H', 0x01, 0, 0x01, 0},
	}
}

func TestRuntimeRevalidationRenewsTheExactBoilerProof(t *testing.T) {
	const source, target = 0x31, 0x08
	devices := registry.NewDeviceRegistry(nil)
	devices.Register(registry.DeviceInfo{
		Address: target, Manufacturer: "Vaillant", DeviceID: "BAI00", SerialNumber: "synthetic",
	})
	binding := func() (registry.QualifiedIdentityWitness, registry.QualifiedIdentityContinuity) {
		t.Helper()
		var proof registry.QualifiedIdentityWitness
		var continuity registry.QualifiedIdentityContinuity
		if !devices.WithCurrentQualifiedIdentityContinuity(target, func(current registry.QualifiedIdentityWitness, interval registry.QualifiedIdentityContinuity) {
			proof, continuity = current, interval
		}) {
			t.Fatal("expected current boiler continuity")
		}
		return proof, continuity
	}
	before, continuity := binding()
	hook := &revalidationHookFixture{members: []KnownBusMember{{Addr: target}}}
	sends := 0
	cycle := runtimeRevalidation{hook: hook, registry: devices, source: source,
		rotation: newRevalidationRotation(), blocklist: newEvictionBlocklist(),
		bus: scanBusFunc(func(_ context.Context, request protocol.Frame) (*protocol.Frame, error) {
			sends++
			if request.Source != source || request.Target != target {
				t.Fatalf("unexpected probe address: %+v", request)
			}
			reply := revalidationReply(request)
			switch {
			case sends == 1 && request.Primary == 7 && request.Secondary == 4 && len(request.Data) == 0:
				reply.Data = []byte{0xb5, 'B', 'A', 'I', '0', '0', 1, 0, 1, 0}
			case sends >= 2 && sends <= 5 && request.Primary == 0xb5 && request.Secondary == 9 &&
				slices.Equal(request.Data, []byte{byte(0x24 + sends - 2)}):
				var serial [32]byte
				copy(serial[:], "synthetic")
				offset := (sends - 2) * 8
				reply.Data = append([]byte{0}, serial[offset:offset+8]...)
			default:
				t.Fatalf("unexpected request %d: %+v", sends, request)
			}
			return reply, nil
		}),
	}
	cycle.revalidateRuntimeStateMembers(context.Background())
	after, interval := binding()
	if sends != 5 || after.RegistryProofGeneration != before.RegistryProofGeneration+1 ||
		after.RegistryObservationGeneration <= before.RegistryObservationGeneration ||
		after.IdentityAuthority != before.IdentityAuthority || interval != continuity {
		t.Fatalf("startup revalidation after %d requests: %+v -> %+v", sends, before, after)
	}
	if len(hook.members) != 1 || hook.members[0].LastSource != runtimeSourceDirectedScan {
		t.Fatalf("directed responder was not recorded: %+v", hook.members)
	}
}

func TestRuntimeRevalidationReportsPresenceRespondersAndEvictions(t *testing.T) {
	const source, responder, ghost, unseen = 0x31, 0x08, 0x15, 0x26
	companion, unseenCompanion := byte(0x03), byte(0x21)
	seenAt := time.Unix(100, 0).UTC()
	hook := &revalidationHookFixture{members: []KnownBusMember{
		{Addr: ghost, LastSeenAt: seenAt, LastSource: "nm_event", Confidence: "unidentified"},
		{Addr: responder, CompanionAddr: &companion, LastSeenAt: seenAt, LastSource: "nm_event", Confidence: "unidentified",
			Identity: &KnownBusMemberIdentity{Manufacturer: "Synthetic One", DeviceID: "DEVICE-A"}},
		{Addr: unseen, CompanionAddr: &unseenCompanion, LastSeenAt: seenAt.Add(-time.Hour), LastSource: "passive_observed", Confidence: "corroborated",
			Identity: &KnownBusMemberIdentity{Manufacturer: "Synthetic Two", DeviceID: "DEVICE-B"}},
	}}
	wantResponder, wantUnseen := hook.members[1], hook.members[2]
	devices := registry.NewDeviceRegistry(nil)
	for _, addr := range []byte{source, responder, ghost} {
		devices.RegisterPassiveObserved(registry.DeviceInfo{Address: addr}, registry.SlotRoleUnknown, seenAt.Add(time.Second))
	}
	var sent []byte
	ghostReplies := false
	runtimeSeenAt := seenAt.Add(time.Minute)
	bus := scanBusFunc(func(_ context.Context, frame protocol.Frame) (*protocol.Frame, error) {
		if frame.Source != source || frame.Primary != 0x07 || frame.Secondary != 0x04 || len(frame.Data) != 0 {
			t.Errorf("unexpected directed request %+v", frame)
		}
		sent = append(sent, frame.Target)
		if frame.Target == ghost && !ghostReplies {
			return nil, ebuserrors.ErrNACK
		}
		if frame.Target == responder && !ghostReplies {
			member := wantResponder
			member.LastSeenAt = runtimeSeenAt
			hook.store(member)
		}
		return revalidationReply(frame), nil
	})
	cycle := runtimeRevalidation{hook: hook, registry: devices, bus: bus, source: source,
		rotation: newRevalidationRotation(), blocklist: newEvictionBlocklist()}

	cycle.revalidateRuntimeStateMembers(context.Background())
	if !slices.Equal(sent, []byte{responder, ghost, unseen}) || len(hook.calls) != 5 {
		t.Fatalf("probes = %x, calls = %+v", sent, hook.calls)
	}
	refreshed := make(map[byte]time.Time)
	for _, call := range hook.calls[:2] {
		if call.verb != "refresh" || call.source != "passive_observed" || !call.at.Equal(seenAt.Add(time.Second)) {
			t.Fatalf("registry presence call = %+v", call)
		}
		refreshed[call.addr] = call.at
	}
	if refreshed[responder].IsZero() || !refreshed[responder].Equal(refreshed[ghost]) {
		t.Fatalf("registry reconciliation refreshed %+v", refreshed)
	}
	wantResponder.LastSeenAt = runtimeSeenAt
	for _, want := range []*KnownBusMember{&wantResponder, &wantUnseen} {
		want.LastSource, want.Confidence = "directed_07_04", "verified"
	}
	wantCalls := []runtimeHookCall{
		{verb: "upsert", addr: responder, member: wantResponder},
		{verb: "evict", addr: ghost},
		{verb: "upsert", addr: unseen, member: wantUnseen},
	}
	if !reflect.DeepEqual(hook.calls[2:], wantCalls) {
		t.Fatalf("outcome calls = %+v, want %+v", hook.calls[2:], wantCalls)
	}
	evictedAt, evicted := cycle.blocklist.evictionTime(ghost)
	if !evicted || evictedAt.IsZero() {
		t.Fatal("evicted address has no eviction time")
	}

	devices.MarkSlotPassiveObserved(ghost, registry.SlotRoleUnknown, evictedAt)
	hook.calls, sent = nil, nil
	cycle.revalidateRuntimeStateMembers(context.Background())
	if slices.Contains(sent, ghost) || slices.ContainsFunc(hook.calls, func(call runtimeHookCall) bool { return call.addr == ghost }) {
		t.Fatalf("evidence no newer than the eviction resurrected the ghost: %#v", hook.calls)
	}

	ghostReplies = true
	devices.MarkSlotPassiveObserved(ghost, registry.SlotRoleUnknown, evictedAt.Add(time.Nanosecond))
	hook.calls, sent = nil, nil
	cycle.revalidateRuntimeStateMembers(context.Background())
	if !slices.Contains(sent, ghost) || len(hook.calls) < 3 {
		t.Fatalf("fresh observation did not revalidate the address: sent=%x, calls=%+v", sent, hook.calls)
	}
	if _, evicted := cycle.blocklist.evictionTime(ghost); evicted {
		t.Fatal("fresh observation did not clear the blocklist")
	}
	if !slices.ContainsFunc(hook.calls, func(call runtimeHookCall) bool {
		return call.addr == ghost && call.verb == "refresh" && call.source == "passive_observed"
	}) || !slices.ContainsFunc(hook.calls, func(call runtimeHookCall) bool {
		return call.addr == ghost && call.verb == "upsert" && call.member.Confidence == "verified"
	}) {
		t.Fatalf("fresh address did not reach refresh and upsert: %+v", hook.calls)
	}
}

func TestRuntimeRevalidationPreservesObservationsAfterFailedProbe(t *testing.T) {
	const source, observed, ghost, responder = 0x31, 0x08, 0x15, 0x26
	hook := &revalidationHookFixture{members: []KnownBusMember{{Addr: observed}, {Addr: ghost}, {Addr: responder}}}
	devices := registry.NewDeviceRegistry(nil)
	var observedAt time.Time
	bus := scanBusFunc(func(_ context.Context, frame protocol.Frame) (*protocol.Frame, error) {
		if frame.Target != responder {
			return nil, ebuserrors.ErrNACK
		}
		observedAt = time.Now().UTC()
		devices.RegisterPassiveObserved(registry.DeviceInfo{Address: observed}, registry.SlotRoleUnknown, observedAt)
		return revalidationReply(frame), nil
	})
	cycle := runtimeRevalidation{hook: hook, registry: devices, bus: bus, source: source,
		rotation: newRevalidationRotation(), blocklist: newEvictionBlocklist()}
	ctx := context.Background()
	cycle.revalidateRuntimeStateMembers(ctx)
	if slices.ContainsFunc(hook.calls, func(call runtimeHookCall) bool { return call.addr == observed && call.verb == "evict" }) {
		t.Errorf("member %02x was evicted despite an observation during a later probe", observed)
	}
	if evictedAt, evicted := cycle.blocklist.evictionTime(ghost); !evicted || !evictedAt.Before(observedAt) {
		t.Errorf("ghost eviction = %v, %t; want a cutoff before the later probe at %v", evictedAt, evicted, observedAt)
	}
	hook.calls = nil
	cycle.reconcilePresence(ctx, hook.State())
	if !slices.ContainsFunc(hook.calls, func(call runtimeHookCall) bool {
		return call.addr == observed && call.verb == "refresh" && call.source == runtimeSourcePassiveObserved
	}) {
		t.Errorf("reconciliation did not refresh the observed member: %+v", hook.calls)
	}
}

func TestRuntimeRevalidationKeepsInconclusiveMembersAndEvictsNoReply(t *testing.T) {
	const source, initiator, collision, absent, malformed = 0x31, 0x10, 0x08, 0x15, 0x26
	old := time.Unix(100, 0).UTC()
	newer := old.Add(time.Minute)
	devices := registry.NewDeviceRegistry(nil)
	devices.RegisterPassiveObserved(registry.DeviceInfo{Address: initiator}, registry.SlotRoleMaster, old)
	devices.RegisterPassiveObserved(registry.DeviceInfo{Address: collision}, registry.SlotRoleSlave, old)
	hook := &revalidationHookFixture{members: []KnownBusMember{
		{Addr: collision, LastSeenAt: newer, LastSource: "nm_event"},
		{Addr: absent}, {Addr: malformed},
	}}
	calls := make(map[byte]int)
	bus := scanBusFunc(func(_ context.Context, frame protocol.Frame) (*protocol.Frame, error) {
		calls[frame.Target]++
		switch frame.Target {
		case collision:
			return nil, ebuserrors.ErrBusCollision
		case absent:
			return nil, ebuserrors.ErrTimeout
		case malformed:
			reply := revalidationReply(frame)
			reply.Data = nil
			return reply, nil
		default:
			t.Errorf("unexpected probe to %02x", frame.Target)
			return nil, ebuserrors.ErrNoSuchDevice
		}
	})
	cycle := runtimeRevalidation{hook: hook, registry: devices, bus: bus, source: source,
		rotation: newRevalidationRotation(), blocklist: newEvictionBlocklist()}
	cycle.revalidateRuntimeStateMembers(context.Background())
	if !reflect.DeepEqual(calls, map[byte]int{collision: 4, absent: 4, malformed: 4}) {
		t.Errorf("directed sends = %v", calls)
	}
	want := []runtimeHookCall{
		{verb: "refresh", addr: initiator, at: old, source: runtimeSourcePassiveObserved},
		{verb: "evict", addr: absent},
	}
	if !reflect.DeepEqual(hook.calls, want) || len(hook.members) != 3 || len(cycle.blocklist) != 1 {
		t.Fatalf("runtime changes = %+v, members = %+v, eviction cutoffs = %v", hook.calls, hook.members, cycle.blocklist)
	}
	for _, addr := range []byte{initiator, collision, absent, malformed} {
		if !cycle.rotation.shouldSkip(addr) {
			t.Errorf("address %02x did not advance through the rotation", addr)
		}
	}
}

func TestRuntimeRevalidationRoutesFirstResponderPlane(t *testing.T) {
	const source, target = 0x31, 0x08
	devices := registry.NewDeviceRegistry([]registry.PlaneProvider{vaillant.System()})
	eventRouter := router.NewBusEventRouter(nil)
	refreshes := 0
	acquired := owner.NewAcquisition(owner.Config{}, owner.Substrate{
		Registry: devices,
		RefreshRouterPlanes: func() int {
			refreshes++
			return refreshRouterPlanes(devices, eventRouter)
		},
	})
	acquired.Admit(source, 0x36)
	ctx, cancel := acquired.AdmissionContext(context.Background())
	defer cancel()
	hook := &revalidationHookFixture{members: []KnownBusMember{{Addr: target}}}
	cycle := runtimeRevalidation{hook: hook, registry: devices, source: source,
		rotation: newRevalidationRotation(), blocklist: newEvictionBlocklist(),
		refreshRouter: acquired.RefreshAdmittedRouterPlanes,
		bus: scanBusFunc(func(_ context.Context, frame protocol.Frame) (*protocol.Frame, error) {
			if frame.Primary == 0xB5 && frame.Secondary == 0x09 {
				return nil, ebuserrors.ErrNACK
			}
			reply := revalidationReply(frame)
			reply.Data[0] = 0xB5
			return reply, nil
		}),
	}
	assertRevalidationSystemBroadcast(t, eventRouter, false)
	cycle.revalidateRuntimeStateMembers(ctx)
	if refreshes != 1 {
		t.Fatalf("router refreshed %d times", refreshes)
	}
	assertRevalidationSystemBroadcast(t, eventRouter, true)
}

func TestAddressTableEnrichmentRoutesFirstSystemPlane(t *testing.T) {
	const source, target = 0x31, 0x08
	devices := registry.NewDeviceRegistry([]registry.PlaneProvider{vaillant.System()})
	wire := &retainedCallsWire{reply: func(frame protocol.Frame) []byte {
		if frame.Primary == 0x07 && frame.Secondary == 0x04 {
			reply := revalidationReply(frame)
			reply.Data[0] = 0xB5
			return reply.Data
		}
		return []byte{}
	}}
	bus := protocol.NewBus(wire, protocol.BusConfig{}, 0)
	ctx, cancel := context.WithCancel(context.Background())
	bus.Run(ctx)
	defer func() {
		cancel()
		waitStartupSignal(t, bus.Done(), "synthetic bus shutdown")
	}()
	eventRouter := router.NewBusEventRouter(bus)
	refreshes := 0
	acquired := owner.NewAcquisition(owner.Config{}, owner.Substrate{
		Bus: bus, Registry: devices, RefreshRouterPlanes: func() int {
			refreshes++
			return refreshRouterPlanes(devices, eventRouter)
		},
	})
	acquired.Admit(source, 0x36)
	admission, cancelAdmission := acquired.AdmissionContext(ctx)
	defer cancelAdmission()
	inserter := newAddressTableInserter(NewAddressTable(devices), source, 0x36)
	var observations []addressTableNotice
	inserter.runtimeStateObserver = func(addr byte, at time.Time, via string) {
		observations = append(observations, addressTableNotice{addr, at, via})
	}
	first, second := atrBaseTime(), atrBaseTime().Add(time.Second)
	inserter.OnPassiveClassifiedEvent(atrPassiveTransactionEvent(first, 0x10, target, protocol.SymbolAck))
	if _, ok := devices.LookupEntrySnapshot(target); !ok {
		t.Fatal("passive insertion did not register the target before enrichment")
	}
	assertRevalidationSystemBroadcast(t, eventRouter, false)
	inserter.enrichmentIdentityProbeFn = func(addr byte) { acquired.EnqueueAdmittedAddressIdentityProbe(admission, addr) }
	inserter.OnPassiveClassifiedEvent(atrPassiveTransactionEvent(second, 0x10, target, protocol.SymbolAck))
	if err := acquired.RunRefreshStep(ctx, "drain_tasks"); err != nil {
		t.Fatal(err)
	}
	wantFrames := []string{"31>08 0704:", "31>08 b509:24"}
	if refreshes != 1 || !slices.Equal(wire.frames, wantFrames) {
		t.Fatalf("enrichment: refreshes=%d, sends=%v, want=%v", refreshes, wire.frames, wantFrames)
	}
	wantObservations := []addressTableNotice{
		{0x10, first, runtimeSourcePassiveObserved}, {target, first, runtimeSourcePassiveObserved},
		{0x10, second, runtimeSourcePassiveObserved}, {target, second, runtimeSourcePassiveObserved},
	}
	if !slices.Equal(observations, wantObservations) {
		t.Fatalf("observations = %+v, want %+v", observations, wantObservations)
	}
	assertRevalidationSystemBroadcast(t, eventRouter, true)
}

func assertRevalidationSystemBroadcast(t *testing.T, eventRouter *router.BusEventRouter, want bool) {
	t.Helper()
	frame := protocol.Frame{
		Source: 0x03, Target: protocol.AddressBroadcast, Primary: 0xB5, Secondary: 0x16,
		Data: []byte{0x10, 0x03, 0xFF, 0xFF, 0x04, 0x04, 0x00, 0x32},
	}
	if errs := eventRouter.HandleBroadcast(frame); len(errs) != 0 {
		t.Fatal(errs)
	}
	select {
	case event := <-eventRouter.Events():
		if !want || event.Plane != "system" || !reflect.DeepEqual(event.Frame, frame) || event.Values["period"].Value != "year" {
			t.Fatalf("unexpected routed event %+v", event)
		}
	default:
		if want {
			t.Fatal("router did not deliver the synthetic broadcast to the system plane")
		}
	}
}

func TestRuntimeRevalidationRotatesEveryRecordedMember(t *testing.T) {
	t.Parallel() // the probe pause is the registry's own; this cycle shares nothing
	const source = 0x31
	hook := &revalidationHookFixture{}
	newerThanScans := time.Now().Add(time.Hour)
	addrs := make([]byte, 0, 64)
	for i := byte(0); i < 16; i++ {
		for _, low := range []byte{2, 4, 5, 6} {
			addrs = append(addrs, i<<4|low)
		}
	}
	for i := len(addrs) - 1; i >= 0; i-- {
		hook.members = append(hook.members, KnownBusMember{Addr: addrs[i], LastSeenAt: newerThanScans.Add(time.Duration(64-i) * time.Second)})
	}
	var sent []byte
	bus := scanBusFunc(func(_ context.Context, frame protocol.Frame) (*protocol.Frame, error) {
		sent = append(sent, frame.Target)
		return revalidationReply(frame), nil
	})
	cycle := runtimeRevalidation{hook: hook, registry: registry.NewDeviceRegistry(nil), bus: bus, source: source,
		rotation: newRevalidationRotation(), blocklist: newEvictionBlocklist()}
	cycle.revalidateRuntimeStateMembers(context.Background())
	if !slices.Equal(sent, addrs[:32]) {
		t.Fatalf("first cycle targets = %x, want %x", sent, addrs[:32])
	}
	cycle.revalidateRuntimeStateMembers(context.Background())
	if !slices.Equal(sent, addrs) {
		t.Fatalf("two-cycle targets = %x, want %x", sent, addrs)
	}
	sent = nil
	cycle.revalidateRuntimeStateMembers(context.Background())
	if !slices.Equal(sent, addrs[:32]) {
		t.Fatalf("new round targets = %x, want %x", sent, addrs[:32])
	}
}

func TestRuntimeRevalidationPostponesOnTransportErrorAndCancellation(t *testing.T) {
	for _, test := range []string{"transport", "cancellation"} {
		t.Run(test, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			hook := &revalidationHookFixture{members: []KnownBusMember{{Addr: 0x08}, {Addr: 0x15}, {Addr: 0x26}}}
			var sent []byte
			bus := scanBusFunc(func(_ context.Context, frame protocol.Frame) (*protocol.Frame, error) {
				sent = append(sent, frame.Target)
				switch frame.Target {
				case 0x08:
					return revalidationReply(frame), nil
				case 0x15:
					if test == "cancellation" {
						cancel()
						return nil, context.Canceled
					}
					return nil, errors.New("synthetic transport disconnected")
				default:
					t.Errorf("probed postponed target %02x", frame.Target)
					return nil, ebuserrors.ErrNACK
				}
			})
			cycle := runtimeRevalidation{hook: hook, registry: registry.NewDeviceRegistry(nil), bus: bus, source: 0x31,
				rotation: newRevalidationRotation(), blocklist: newEvictionBlocklist()}
			cycle.revalidateRuntimeStateMembers(ctx)
			if !slices.Equal(sent, []byte{0x08, 0x15}) || len(hook.calls) != 1 || hook.calls[0].verb != "upsert" ||
				hook.calls[0].addr != 0x08 || len(hook.members) != 3 || len(cycle.blocklist) != 0 ||
				!cycle.rotation.shouldSkip(0x08) || cycle.rotation.shouldSkip(0x15) || cycle.rotation.shouldSkip(0x26) {
				t.Fatalf("abort altered postponed members: sent=%x calls=%+v rotation=%v", sent, hook.calls, cycle.rotation)
			}
		})
	}
}

func TestRuntimeRevalidationRepeatsUntilCancelled(t *testing.T) {
	if runtimeRevalidationInterval != 15*time.Minute {
		t.Fatalf("revalidation interval = %s", runtimeRevalidationInterval)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cycles := make(chan struct{}, 2)
	hook := &revalidationHookFixture{onState: func() {
		select {
		case cycles <- struct{}{}:
		default:
		}
	}}
	cycle := runtimeRevalidation{hook: hook, registry: registry.NewDeviceRegistry(nil), rotation: newRevalidationRotation()}
	done := make(chan struct{})
	go func() {
		defer close(done)
		cycle.run(ctx, time.Millisecond)
	}()
	waitStartupSignal(t, cycles, "first revalidation")
	waitStartupSignal(t, cycles, "periodic revalidation")
	cancel()
	waitStartupSignal(t, done, "revalidation loop exit")
}

func TestRuntimeRevalidationWaitsForStartupProbeAndStopJoins(t *testing.T) {
	started, releaseProbe := make(chan struct{}), make(chan struct{})
	releaseStartup := sync.OnceFunc(func() { close(releaseProbe) })
	defer releaseStartup()
	first := sync.OnceFunc(func() {
		close(started)
		<-releaseProbe
	})
	built := constructAdmissionFlow(t, `{"protocol":"ens","scan_source_auto":true,"companion_target":54}`,
		`{"scan":true,"startup_source_override":49,"startup_probe_targets":[8]}`, nil, func(frame protocol.Frame) []byte {
			first()
			return revalidationReply(frame).Data
		})
	reading, releaseState := make(chan struct{}), make(chan struct{})
	releaseRead := sync.OnceFunc(func() { close(releaseState) })
	defer releaseRead()
	hook := &revalidationHookFixture{self: make(chan RuntimeBusSelf, 1), onState: func() {
		close(reading)
		<-releaseState
	}}
	if err := built.factory.AttachRuntimeState(built.key, hook); err != nil {
		t.Fatal(err)
	}
	startSteppedPassFixture(t, built, newIndexedSession(built.key))
	if len(hook.self) != 1 {
		t.Fatal("Start returned before recording the explicit source")
	}
	waitStartupSignal(t, started, "blocked startup request")
	assertRuntimeBusSelf(t, hook, 0x31, nil, StartupSourceExplicitValidateOnly)
	select {
	case <-reading:
		t.Fatal("revalidation started before the active probe passed")
	default:
	}
	releaseStartup()
	waitStartupSignal(t, reading, "revalidation reading runtime state")
	stopped := make(chan semdriver.CloseReport, 1)
	go func() {
		stopped <- built.Stop(context.Background())
	}()
	waitStartupSignal(t, built.runCtx.Done(), "instance cancellation")
	select {
	case <-stopped:
		t.Fatal("Stop returned with revalidation still running")
	default:
	}
	releaseRead()
	select {
	case report := <-stopped:
		if !report.Confirmed || report.Err != nil {
			t.Fatalf("Stop returned %+v", report)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not join revalidation")
	}
	select {
	case <-built.revalidationDone:
	default:
		t.Fatal("revalidation still running after Stop")
	}
	for _, call := range hook.calls {
		if call.verb != "refresh" {
			t.Fatalf("shutdown issued a probe outcome: %+v", call)
		}
	}
}

func TestRuntimeRevalidationFollowsSelectedSourceAdmission(t *testing.T) {
	for _, passed := range []bool{false, true} {
		name := "failed probe"
		if passed {
			name = "admitted source"
		}
		t.Run(name, func(t *testing.T) {
			const recorded = 0x46
			built := constructAdmissionFlow(t, `{"protocol":"tcp-plain","scan_source_auto":true}`,
				`{"scan":true,"startup_probe_targets":[8],"scan_interval":"1ms"}`, nil, func(frame protocol.Frame) []byte {
					if !passed {
						return nil
					}
					return revalidationReply(frame).Data
				})
			upserted := make(chan struct{})
			hook := &revalidationHookFixture{
				self: make(chan RuntimeBusSelf, 1), members: []KnownBusMember{{Addr: recorded}},
				onUpsert: func(member KnownBusMember) {
					if member.Addr == recorded {
						close(upserted)
					}
				},
			}
			if err := built.factory.AttachRuntimeState(built.key, hook); err != nil {
				t.Fatal(err)
			}
			startSteppedPassFixture(t, built, newIndexedSession(built.key))
			assertScanFinished(t, built.scanSignals, passed, !passed)
			if passed {
				companion := byte(0x84)
				assertRuntimeBusSelf(t, hook, 0x7f, &companion, StartupSourceWarmup)
				waitStartupSignal(t, upserted, "recorded member revalidated")
				if frames := retainedCallsFrames(built); !slices.Contains(frames, "7f>46 0704:") {
					t.Fatalf("selected source did not revalidate the recorded address: %v", frames)
				}
				built.FenceWithdrawal()
				waitStartupSignal(t, built.revalidationDone, "revalidator exit after withdrawal")
			}
			assertSubstrateStop(t, built)
			if !passed && (built.revalidationDone != nil || len(hook.self) != 0 || len(hook.calls) != 0) {
				t.Fatal("failed admission started revalidation or called the host")
			}
		})
	}
}

func assertRuntimeBusSelf(t *testing.T, hook *revalidationHookFixture, source byte, companion *byte, method StartupSourceMethod) {
	t.Helper()
	select {
	case self := <-hook.self:
		if self.LastAdmittedSource != source || self.LastAdmittedAt.IsZero() ||
			self.SelectionMethod != method || !reflect.DeepEqual(self.CompanionTarget, companion) {
			t.Fatalf("unexpected admitted source record %+v", self)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("missing admitted source record")
	}
}

func TestRuntimeRevalidationDiscardsOutcomesAfterAdmissionEnds(t *testing.T) {
	for _, scenario := range []string{"run canceled in State", "run canceled in probe", "admission withdrawn in probe"} {
		t.Run(scenario, func(t *testing.T) {
			runCtx, cancelRun := context.WithCancel(context.Background())
			defer cancelRun()
			admissionCtx, withdraw := context.WithCancel(context.Background())
			defer withdraw()
			// Keep the admission context live when canceling the run to model
			// the window before the instance cancellation callback executes.
			hook := &revalidationHookFixture{members: []KnownBusMember{{Addr: 0x08}, {Addr: 0x15}}}
			var sent []byte
			if scenario == "run canceled in State" {
				hook.onState = cancelRun
			}
			bus := scanBusFunc(func(_ context.Context, frame protocol.Frame) (*protocol.Frame, error) {
				sent = append(sent, frame.Target)
				if frame.Target == 0x08 {
					return revalidationReply(frame), nil
				}
				if scenario == "admission withdrawn in probe" {
					withdraw()
				} else {
					cancelRun()
				}
				return nil, ebuserrors.ErrNACK
			})
			cycle := runtimeRevalidation{
				hook: hook, registry: registry.NewDeviceRegistry(nil), bus: bus, source: 0x31,
				rotation: newRevalidationRotation(), blocklist: newEvictionBlocklist(),
				runCtx: runCtx,
			}
			cycle.revalidateRuntimeStateMembers(admissionCtx)
			if scenario == "run canceled in State" && len(sent) != 0 {
				t.Errorf("probed %x after run cancellation", sent)
			}
			if len(hook.calls) != 0 || len(cycle.blocklist) != 0 || len(cycle.rotation) != 0 {
				t.Fatalf("inactive admission applied outcomes: calls=%+v blocklist=%v rotation=%v",
					hook.calls, cycle.blocklist, cycle.rotation)
			}
		})
	}
}
