package driver

import (
	"context"
	"slices"
	"testing"
	"time"

	buserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner/b503session"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

func TestFactoryB503LiveMonitorSharesTheInstanceSession(t *testing.T) {
	var first, second *instance
	factory := retainedCallsFactory(t, func(frame protocol.Frame) []byte {
		built := first
		if frame.Source == 0x33 {
			built = second
		}
		if !built.mu.TryLock() {
			t.Error("instance lock held during B503 exchange")
		} else {
			built.mu.Unlock()
		}
		return []byte{0xab, 0x01}
	})
	first = startAdmittedRetainedCalls(t, factory, "first", 0x10, 0x19)
	second = startAdmittedRetainedCalls(t, factory, "second", 0x33, 0x38)
	ctx := context.Background()
	const target = 0x15
	assertFactoryB503Session(t, factory, "first", target, "Idle", false)
	if got, err := factory.AvailabilityAt("first", ctx, target); err != nil || got != "UNKNOWN" {
		t.Fatalf("restart-fenced availability = %q, %v", got, err)
	}
	_, restartErr := factory.LiveMonitor("first", ctx, "enable", "", target)
	if restartErr == nil || restartErr.Code != "UNKNOWN" {
		t.Fatalf("restart-fenced enable = %v", restartErr)
	}
	if got := retainedCallsFrames(first); len(got) != 0 {
		t.Fatalf("restart-fenced availability and enable sent frames: %v", got)
	}
	releaseB503TestFence(t, first)
	releaseB503TestFence(t, second)
	if got, err := factory.Availability("first", ctx); err != nil || got != "AVAILABLE" {
		t.Fatalf("first default availability = %q, %v", got, err)
	}
	if got, err := factory.AvailabilityAt("second", ctx, 0x38); err != nil || got != "AVAILABLE" {
		t.Fatalf("second explicit availability = %q, %v", got, err)
	}

	enabled, err := factory.LiveMonitor("first", ctx, "enable", "", target)
	if err != nil || enabled.IssuerToken == "" || enabled.RawHex != "" || enabled.Disabled {
		t.Fatalf("enable did not issue an ownership token: %v", err)
	}
	assertFactoryB503Session(t, factory, "first", 0x08, "Active", true)
	assertFactoryB503Session(t, factory, "second", target, "Idle", false)
	if got, err := factory.AvailabilityAt("first", ctx, target); err != nil || got != "UNKNOWN" {
		t.Errorf("owned, fenced explicit availability = %q, %v, want UNKNOWN", got, err)
	}
	if got, err := factory.Availability("first", ctx); err != nil || got != "UNKNOWN" {
		t.Errorf("owned, fenced default availability = %q, %v, want UNKNOWN", got, err)
	}
	assertFactoryB503Denials(t, factory, enabled.IssuerToken, target)
	assertFactoryB503Session(t, factory, "first", target, "Active", true)
	if got, want := retainedCallsFrames(first), []string{"10>08 b503:0001", "10>15 b503:0003"}; !slices.Equal(got, want) {
		t.Errorf("first instance frames before owner read and disable = %v, want %v", got, want)
	}
	read, err := factory.LiveMonitor("first", ctx, "read", "", target)
	if err != nil || read.RawHex != "ab01" || read.Disabled || read.IssuerToken != "" {
		t.Fatalf("read did not return the raw monitor bytes: %v", err)
	}
	disabled, err := factory.LiveMonitor("first", ctx, "disable", enabled.IssuerToken, target)
	if err != nil || !disabled.Disabled || disabled.IssuerToken != "" || disabled.RawHex != "" {
		t.Fatalf("authenticated disable did not succeed: %v", err)
	}
	assertFactoryB503Session(t, factory, "first", target, "Idle", false)
	if got, err := factory.Availability("first", ctx); err != nil || got != "UNKNOWN" {
		t.Fatalf("unsettled availability = %q, %v", got, err)
	}
	if got, want := retainedCallsFrames(first), []string{"10>15 b503:0003", "10>15 b503:0003"}; !slices.Equal(got, want) {
		t.Errorf("first instance frames after owner read and disable = %v, want %v", got, want)
	}
	if got, want := retainedCallsFrames(second), []string{"33>38 b503:0001"}; !slices.Equal(got, want) {
		t.Errorf("second instance frames = %v, want %v", got, want)
	}
}

func assertFactoryB503Denials(t *testing.T, factory *Factory, token string, target byte) {
	t.Helper()
	for _, tc := range []struct {
		name, key, action, token, want string
		target                         byte
	}{
		{name: "second enable", key: "first", action: "enable", target: target, want: "UNKNOWN"},
		{name: "wrong token", key: "first", action: "disable", token: "unrelated", target: target, want: "SESSION_BUSY"},
		{name: "wrong target", key: "first", action: "disable", token: token, target: 0x08, want: "SESSION_BUSY"},
		{name: "wrong instance", key: "second", action: "disable", token: token, target: target, want: "SESSION_BUSY"},
		{name: "missing token", key: "first", action: "disable", target: target, want: "INVALID_ARGUMENT"},
		{name: "raw action", key: "first", action: "0003", target: target, want: "INVALID_ARGUMENT"},
	} {
		_, err := factory.LiveMonitor(tc.key, context.Background(), tc.action, tc.token, tc.target)
		if err == nil || err.Code != tc.want {
			t.Errorf("%s error = %v, want %s", tc.name, err, tc.want)
		}
	}
}

func TestFactoryB503LiveMonitorReleasesAnIdleSession(t *testing.T) {
	frames := make(chan struct{}, 2)
	factory := retainedCallsFactory(t, func(protocol.Frame) []byte {
		select {
		case frames <- struct{}{}:
		default:
			t.Error("unexpected additional B503 exchange")
		}
		return []byte{1, 0}
	})
	built := startAdmittedRetainedCalls(t, factory, "idle", 0x10, 0x19)
	releaseB503TestFence(t, built)
	if window := b503session.SetIdleTimeoutForTest(built.acquired.History(), time.Second); window != 30*time.Second {
		t.Fatalf("product idle window = %s, want 30s", window)
	}
	ctx := context.Background()
	const target = 0x15
	if _, err := factory.LiveMonitor("idle", ctx, "enable", "", target); err != nil {
		t.Fatal(err)
	}
	select {
	case <-frames:
	default:
		t.Fatal("enable did not send a frame")
	}
	assertFactoryB503Session(t, factory, "idle", target, "Active", true)
	select {
	case <-frames:
	case <-time.After(40 * time.Second):
		t.Fatal("idle release did not send the defensive disable")
	}
	assertFactoryB503Session(t, factory, "idle", target, "Idle", false)
	if _, err := factory.LiveMonitor("idle", ctx, "read", "", target); err == nil || err.Code != "SESSION_BUSY" {
		t.Fatalf("read after idle release = %v, want SESSION_BUSY", err)
	}
	if got, want := retainedCallsFrames(built), []string{"10>15 b503:0003", "10>15 b503:0003"}; !slices.Equal(got, want) {
		t.Errorf("idle frames = %v, want %v", got, want)
	}
}

func TestFactoryB503LiveMonitorReleasesOnlyTheWithdrawnGeneration(t *testing.T) {
	factory := retainedCallsFactory(t, func(protocol.Frame) []byte { return []byte{1, 0} })
	built := startAdmittedRetainedCalls(t, factory, "withdraw", 0x10, 0x19)
	releaseB503TestFence(t, built)
	runtime := built.acquired.Runtime()
	runtime.EBusDriverActivated(2)
	ctx := context.Background()
	const target = 0x15
	if _, err := factory.LiveMonitor("withdraw", ctx, "enable", "", target); err != nil {
		t.Fatal(err)
	}
	runtime.EBusDriverWithdrawn(1)
	assertFactoryB503Session(t, factory, "withdraw", target, "Active", true)
	runtime.EBusDriverWithdrawn(2)
	assertFactoryB503Session(t, factory, "withdraw", target, "Idle", false)
	if _, err := factory.LiveMonitor("withdraw", ctx, "read", "", target); err == nil || err.Code != "SESSION_BUSY" {
		t.Fatalf("read after withdrawal = %v, want SESSION_BUSY", err)
	}
	if _, err := factory.LiveMonitor("withdraw", ctx, "enable", "", target); err == nil || err.Code != "UNKNOWN" {
		t.Fatalf("enable after withdrawal = %v, want UNKNOWN", err)
	}
	if got, want := retainedCallsFrames(built), []string{"10>15 b503:0003"}; !slices.Equal(got, want) {
		t.Errorf("withdrawal frames = %v, want %v", got, want)
	}
}

func TestFactoryB503LiveCallsRejectMissingAndInactiveInstances(t *testing.T) {
	factory := retainedCallsFactory(t, func(protocol.Frame) []byte { return nil })
	built := constructRetainedCalls(t, factory, "known", 0)
	ctx := context.Background()
	const target = 0x15
	assertRejected := func(key, want string) {
		t.Helper()
		_, monitorErr := factory.LiveMonitor(key, ctx, "enable", "", target)
		if monitorErr == nil || monitorErr.Error() != want {
			t.Errorf("LiveMonitor(%q) error = %v, want %q", key, monitorErr, want)
		}
		_, sessionErr := factory.LiveMonitorSession(key, target)
		_, defaultErr := factory.Availability(key, ctx)
		_, explicitErr := factory.AvailabilityAt(key, ctx, target)
		for _, err := range []error{sessionErr, defaultErr, explicitErr} {
			if err == nil || err.Error() != want {
				t.Errorf("instance %q error = %v, want %q", key, err, want)
			}
		}
	}
	assertRejected("unknown", `instance "unknown" was not constructed by this factory`)
	assertRejected("known", `instance "known" is not running`)
	awaitFactoryAdmission(t, built)
	startSteppedPassFixture(t, built, newIndexedSession(built.key))
	releaseB503TestFence(t, built)
	if got, err := factory.AvailabilityAt("known", ctx, target); err != nil || got != "TRANSPORT_DOWN" {
		t.Fatalf("availability without an admitted source = %q, %v", got, err)
	}
	if report := built.Stop(ctx); !report.Confirmed || report.Err != nil {
		t.Fatalf("stop = %+v", report)
	}
	assertRejected("known", `instance "known" is not running`)
	if got := retainedCallsFrames(built); len(got) != 0 {
		t.Fatalf("inactive calls sent frames: %v", got)
	}
}

func TestFactoryB503LiveAvailabilityReportsTransportDown(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		wire := &disconnectedB503Wire{}
		bus := protocol.NewBus(wire, protocol.BusConfig{}, 0)
		bus.Run(ctx)
		return owner.Substrate{Bus: bus, Transport: wire, Registry: registry.NewDeviceRegistry(nil)}, nil
	})
	built := constructRetainedCalls(t, factory, "disconnected", 0x10)
	startSteppedPassFixture(t, built, newIndexedSession(built.key))
	releaseB503TestFence(t, built)
	if got, err := factory.Availability("disconnected", ctx); err != nil || got != "TRANSPORT_DOWN" {
		t.Fatalf("availability with a disconnected wire = %q, %v", got, err)
	}
}

type disconnectedB503Wire struct{ steppedPassWire }

func (*disconnectedB503Wire) StartArbitration(byte) error { return buserrors.ErrTransportClosed }

func releaseB503TestFence(t *testing.T, built *instance) {
	t.Helper()
	manager := built.acquired.History()
	b503session.ReleaseRestartFenceForTest(manager)
	t.Cleanup(func() { manager.ResetForRestart() })
}

func assertFactoryB503Session(t *testing.T, factory *Factory, key string, target byte, state string, owned bool) {
	t.Helper()
	got, err := factory.LiveMonitorSession(key, target)
	if err != nil || got.State != state || got.Owned != owned {
		t.Fatalf("session %q = %+v, %v, want %s owned=%t", key, got, err, state, owned)
	}
}
