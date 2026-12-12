package driver

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

func TestFactoryConfirmB524CoherentUsesSelectedInstanceAndFixedProbes(t *testing.T) {
	factory := retainedCallsFactory(t, func(frame protocol.Frame) []byte {
		if frame.Target == 0x26 {
			return []byte{0}
		}
		return coherentRegisterReply(frame.Data, 1, 0)
	})
	left := startAdmittedRetainedCalls(t, factory, "first", 0x10, 0x19)
	right := startAdmittedRetainedCalls(t, factory, "second", 0x33, 0x38)
	for _, tc := range []struct {
		built  *instance
		source byte
		target byte
		want   bool
	}{
		{left, 0x10, 0x15, true},
		{right, 0x33, 0x26, false},
		{right, 0x33, 0x15, true},
	} {
		ok, err := factory.ConfirmB524Coherent(tc.built.key, context.Background(), tc.target)
		if ok != tc.want || err != nil {
			t.Fatalf("ConfirmB524Coherent(%q, %02x) = %t, %v", tc.built.key, tc.target, ok, err)
		}
		want := []string{fmt.Sprintf("%02x>%02x b524:020000000100", tc.source, tc.target)}
		if tc.want {
			want = append(want, fmt.Sprintf("%02x>%02x b524:020001000300", tc.source, tc.target))
		}
		if got := retainedCallsFrames(tc.built); !slices.Equal(got, want) {
			t.Fatalf("capability requests = %v, want %v", got, want)
		}
	}
}

func TestFactoryEnqueueDiscoveryRefreshRunsOneScheduledPass(t *testing.T) {
	direct := constructRetainedDiscovery(t, nil)
	startSteppedPassFixture(t, direct, newIndexedSession(direct.key))
	assertSteppedRefresh(t, direct.RunRefreshStep, "discovery")
	drainRetainedCalls(t, direct)
	want := retainedCallsFrames(direct)

	steps := constructRetainedDiscovery(t, nil)
	startSteppedPassFixture(t, steps, newIndexedSession(steps.key))
	if err := steps.factory.EnqueueDiscoveryRefresh(steps.key); err != nil {
		t.Fatal(err)
	}
	if got := retainedCallsFrames(steps); len(got) != 0 {
		t.Fatalf("enqueue ran discovery inline: %v", got)
	}
	drainRetainedCalls(t, steps)
	assertRetainedSingleZone(t, steps)
	got := retainedCallsFrames(steps)
	if len(got) == 0 || got[0] != retainedDiscoveryFirstRequest {
		t.Fatalf("queued work did not start discovery: %v", got)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("queued discovery sent %d requests, want the same %d as one direct pass and its follow-ups", len(got), len(want))
	}
	drainRetainedCalls(t, steps)
	if got := retainedCallsFrames(steps); len(got) != 0 {
		t.Fatalf("another discovery pass remained queued: %v", got)
	}
	t.Logf("queued and direct discovery each sent %d requests including their scheduled follow-up reads", len(want))
}

const retainedDiscoveryFirstRequest = "31>15 b524:020000000100"

func constructRetainedDiscovery(t *testing.T, options json.RawMessage) *instance {
	t.Helper()
	factory := retainedCallsFactory(t, retainedDiscoveryReply)
	plans, err := factory.Plan(semdriver.Config{
		Instance: "discovery", Enabled: true, Transport: json.RawMessage(`{"scan_source":49}`), Options: options,
	})
	if err != nil || len(plans) != 1 {
		t.Fatalf("plan discovery fixture: %v, %v", plans, err)
	}
	built := constructHeld(t, factory, plans[0])
	built.HoldPolling()
	now := time.Date(2026, 1, 5, 5, 30, 0, 0, time.UTC)
	built.SetPollTiming(func() time.Time { return now }, func(_ context.Context, d time.Duration) bool {
		now = now.Add(d)
		return true
	})
	return built
}

func retainedDiscoveryReply(frame protocol.Frame) []byte {
	data := frame.Data
	switch {
	case frame.Primary == 0xb5 && frame.Secondary == 0x24 && len(data) == 6:
		// Zone index reports an unused slot with 0xff. Only slot zero is populated.
		if data[0] == 0x02 && data[2] == 0x03 && data[4] == 0x1c && data[5] == 0 {
			if data[3] != 0 {
				return coherentRegisterReply(data, 0xff)
			}
			return coherentRegisterReply(data, 0)
		}
		return coherentRegisterReply(data, 0, 0, 0, 0)
	case frame.Primary == 0xb5 && frame.Secondary == 0x09 && len(data) == 3:
		return append(slices.Clone(data), 0, 0)
	default:
		return []byte{0}
	}
}

func assertRetainedSingleZone(t *testing.T, built *instance) {
	t.Helper()
	if zones := built.acquired.RetainedView().Zones(); len(zones) != 1 {
		t.Fatalf("discovery published %d zones, want one", len(zones))
	}
}

func TestFactoryEnqueueAddressIdentityProbeFiltersResolvesAndDeduplicates(t *testing.T) {
	factory := retainedCallsFactory(t, func(frame protocol.Frame) []byte {
		if frame.Primary == 0x07 {
			return []byte{1, 'D', 'E', 'V', '0', '8', 1, 0, 1, 0}
		}
		return []byte{0}
	})
	built := constructRetainedCalls(t, factory, "identity", 0x31)
	awaitFactoryAdmission(t, built)
	startSteppedPassFixture(t, built, newIndexedSession(built.key))
	admitFactoryInstance(t, built, 0x33, 0x38)
	devices := built.substrate.Registry
	if err := devices.AliasAddresses(0x03, 0x08); err != nil {
		t.Fatal(err)
	}
	if err := devices.AliasAddresses(0x33, 0x38); err != nil {
		t.Fatal(err)
	}
	for _, addr := range []byte{0, 0xfe, 0xaa, 0x33, 0x38, 0x03, 0x08, 0x03, 0x15, 0x15} {
		if err := factory.EnqueueAddressIdentityProbe(built.key, addr); err != nil {
			t.Fatal(err)
		}
	}
	if got := retainedCallsFrames(built); len(got) != 0 {
		t.Fatalf("identity probe ran inline: %v", got)
	}
	drainRetainedCalls(t, built)
	var ids []string
	for _, frame := range retainedCallsFrames(built) {
		if frame == "33>08 0704:" || frame == "33>15 0704:" {
			ids = append(ids, frame)
		} else if frame[6:10] != "b509" {
			t.Errorf("unexpected identity request %s", frame)
		}
	}
	if want := []string{"33>08 0704:", "33>15 0704:"}; !slices.Equal(ids, want) {
		t.Fatalf("identity requests = %v, want %v", ids, want)
	}
}

func TestFactoryDiscoveryRejectsUnavailableInstances(t *testing.T) {
	factory := retainedCallsFactory(t, func(_ protocol.Frame) []byte { return []byte{0} })
	built := constructRetainedCalls(t, factory, "discovery", 0x31)
	assertDiscoveryUnavailable(t, factory, "unknown")
	assertDiscoveryUnavailable(t, factory, built.key)
	startSteppedPassFixture(t, built, newIndexedSession(built.key))
	if report := built.Stop(context.Background()); !report.Confirmed || report.Err != nil {
		t.Fatalf("Stop = %+v", report)
	}
	assertDiscoveryUnavailable(t, factory, built.key)
	if got := retainedCallsFrames(built); len(got) != 0 {
		t.Fatalf("unavailable discovery sent requests: %v", got)
	}
}

func assertDiscoveryUnavailable(t *testing.T, factory *Factory, key semdriver.InstanceKey) {
	t.Helper()
	if ok, err := factory.ConfirmB524Coherent(key, context.Background(), 0x15); ok || err == nil {
		t.Errorf("ConfirmB524Coherent(%q) = %t, %v", key, ok, err)
	}
	if err := factory.EnqueueDiscoveryRefresh(key); err == nil {
		t.Errorf("EnqueueDiscoveryRefresh accepted %q", key)
	}
	if err := factory.EnqueueAddressIdentityProbe(key, 0x15); err == nil {
		t.Errorf("EnqueueAddressIdentityProbe accepted %q", key)
	}
}

func retainedCallsFactory(t *testing.T, reply func(protocol.Frame) []byte) *Factory {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return NewFactoryWithTransport(func(_ context.Context, _ owner.Config) (owner.Substrate, error) {
		wire := &retainedCallsWire{reply: reply}
		bus := protocol.NewBus(wire, protocol.BusConfig{}, 0)
		bus.Run(ctx)
		devices := registry.NewDeviceRegistry(nil)
		for _, addr := range []byte{0x08, 0x15, 0x38} {
			info := registry.DeviceInfo{Address: addr}
			if addr == 0x08 {
				info.DeviceID = "BAI"
			}
			devices.Register(info)
		}
		return owner.Substrate{Bus: bus, Transport: wire, Registry: devices}, nil
	})
}

func constructRetainedCalls(t *testing.T, factory *Factory, name string, source byte) *instance {
	t.Helper()
	built := constructHeld(t, factory, planInstance(t, factory, name, source, time.Hour))
	built.HoldPolling()
	built.SetPollTiming(nil, func(context.Context, time.Duration) bool { return true })
	return built
}

func startAdmittedRetainedCalls(t *testing.T, factory *Factory, name string, source, companion byte) *instance {
	t.Helper()
	built := constructRetainedCalls(t, factory, name, 0x31)
	awaitFactoryAdmission(t, built)
	startSteppedPassFixture(t, built, newIndexedSession(built.key))
	admitFactoryInstance(t, built, source, companion)
	return built
}

func drainRetainedCalls(t *testing.T, built *instance) {
	t.Helper()
	wire := built.substrate.Transport.(*retainedCallsWire)
	wire.framesMu.Lock()
	before := len(wire.frames)
	wire.framesMu.Unlock()
	started := time.Now()
	defer func() {
		wire.framesMu.Lock()
		requests := len(wire.frames) - before
		wire.framesMu.Unlock()
		t.Logf("scheduled drain took %v for %d requests", time.Since(started), requests)
	}()
	// A drain can run discovery and every follow-up it enqueues before the queue is empty.
	ctx, cancel := context.WithTimeout(context.Background(), steppedRefreshWatchdog)
	defer cancel()
	if err := built.DrainSteppedTasks(ctx); err != nil || ctx.Err() != nil {
		t.Fatalf("scheduled work: %v (context: %v)", err, ctx.Err())
	}
}

func coherentRegisterReply(selector []byte, value ...byte) []byte {
	return append([]byte{1, selector[3], selector[2], selector[4], selector[5]}, value...)
}

type retainedCallsWire struct {
	steppedPassWire
	reply    func(protocol.Frame) []byte
	framesMu sync.Mutex
	frames   []string
}

func (w *retainedCallsWire) Write(symbols []byte) (int, error) {
	for _, symbol := range symbols {
		w.pending = append(w.pending, symbol)
		if w.replied {
			continue
		}
		b := symbol
		if w.escaped {
			w.escaped = false
			b += protocol.SymbolEscape
		} else if b == protocol.SymbolEscape {
			w.escaped = true
			continue
		}
		w.command = append(w.command, b)
		if len(w.command) >= 6 && len(w.command) == 6+int(w.command[4]) {
			w.replied = true
			w.respond()
		}
	}
	return len(symbols), nil
}

func (w *retainedCallsWire) respond() {
	frame := protocol.Frame{
		Source: w.command[0], Target: w.command[1], Primary: w.command[2],
		Secondary: w.command[3], Data: w.command[5 : len(w.command)-1],
	}
	w.framesMu.Lock()
	w.frames = append(w.frames, fmt.Sprintf("%02x>%02x %02x%02x:%x", frame.Source, frame.Target, frame.Primary, frame.Secondary, frame.Data))
	w.framesMu.Unlock()
	response := w.reply(frame)
	if response == nil {
		w.pending = append(w.pending, protocol.SymbolNack)
		return
	}
	telegram := append([]byte{byte(len(response))}, response...)
	w.pending = append(w.pending, protocol.SymbolAck)
	for _, b := range append(telegram, protocol.CRC(telegram)) {
		switch b {
		case protocol.SymbolEscape, protocol.SymbolSyn:
			w.pending = append(w.pending, protocol.SymbolEscape, b-protocol.SymbolEscape)
		default:
			w.pending = append(w.pending, b)
		}
	}
}

func retainedCallsFrames(built *instance) []string {
	wire, ok := built.substrate.Transport.(*retainedCallsWire)
	if !ok {
		return nil
	}
	wire.framesMu.Lock()
	defer wire.framesMu.Unlock()
	frames := wire.frames
	wire.frames = nil
	return frames
}
