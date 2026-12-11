package owner

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner/b503session"
)

func TestLiveMonitorRejectsInvalidActionWithoutSessionManager(t *testing.T) {
	acquired := &Acquisition{}
	ctx := context.Background()
	if _, err := acquired.LiveMonitor(ctx, "0003", "", 0x15); err == nil || err.Code != "INVALID_ARGUMENT" {
		t.Errorf("invalid action without a manager = %v, want INVALID_ARGUMENT", err)
	}
	if _, err := acquired.LiveMonitor(ctx, "read", "", 0x15); err == nil || err.Code != "NOT_SUPPORTED" {
		t.Errorf("read without a manager = %v, want NOT_SUPPORTED", err)
	}
}

func TestAcquisitionB503AvailabilityProbesTheRequestedTarget(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		source     byte
		wireErr    error
	}{
		{name: "working bus", source: adapterSource, want: "AVAILABLE"},
		{name: "transport disconnected", source: adapterSource, wireErr: errors.New("ebus: transport closed"), want: "TRANSPORT_DOWN"},
		{name: "no admitted source", want: "TRANSPORT_DOWN"},
		{name: "unclassified bus failure", source: adapterSource, wireErr: errors.New("no reply"), want: "UNKNOWN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dispatcher, bus, manager := newTestDispatcher(t)
			dispatcher.sourceProvider = func() (byte, bool) { return tc.source, tc.source != 0 }
			acquired := &Acquisition{dispatcher: dispatcher, manager: manager}
			selector := [2]byte{0, 1}
			if tc.wireErr != nil {
				bus.setErr(selector, tc.wireErr)
			} else {
				bus.setResp(selector, []byte{1})
			}
			ctx := context.Background()
			const target = 0x15
			if got := acquired.AvailabilityAt(ctx, target); string(got) != tc.want {
				t.Errorf("explicit availability = %q, want %q", got, tc.want)
			}
			if got := acquired.Availability(ctx); string(got) != tc.want {
				t.Errorf("default availability = %q, want %q", got, tc.want)
			}
			var want []protocol.Frame
			if tc.source != 0 {
				want = []protocol.Frame{
					{Source: tc.source, Target: target, Primary: 0xb5, Secondary: 3, Data: []byte{0, 1}},
					{Source: tc.source, Target: 0x08, Primary: 0xb5, Secondary: 3, Data: []byte{0, 1}},
				}
			}
			if !reflect.DeepEqual(bus.calls, want) {
				t.Errorf("probe frames = %+v, want %+v", bus.calls, want)
			}
		})
	}
}

func TestAcquisitionB503ReportsContentionBeforeEnableEmission(t *testing.T) {
	dispatcher, bus, manager := newTestDispatcher(t)
	acquired := &Acquisition{dispatcher: dispatcher, manager: manager}
	ctx := context.Background()
	const target = 0x15
	transport := manager.TransportKey()
	_, err := manager.EnableOperation(ctx, target, func(ctx context.Context, target byte) b503session.DispatchOutcome {
		if got := acquired.AvailabilityAt(ctx, target); got != "SESSION_BUSY" {
			t.Errorf("availability before enable emission = %q, want SESSION_BUSY", got)
		}
		if _, err := acquired.LiveMonitor(ctx, "enable", "", target); err == nil || err.Code != "SESSION_BUSY" {
			t.Errorf("contending enable = %v, want SESSION_BUSY", err)
		}
		return b503session.DispatchOutcome{Transport: transport, Err: b503session.ErrTransportDown}
	})
	if !errors.Is(err, b503session.ErrTransportDown) {
		t.Fatalf("initial enable = %v, want transport down before emission", err)
	}
	if got := bus.callCount(); got != 0 {
		t.Errorf("operations before enable emission sent %d frames, want 0", got)
	}
}

func TestAcquisitionB503AvailabilityTracksSessionOwnershipAndRefresh(t *testing.T) {
	refreshEntered := make(chan struct{})
	refreshDone := make(chan struct{})
	manager := b503session.New(b503session.TransportKey{AdapterInstanceID: "test", TransportEpoch: 1}, 0,
		func(ctx context.Context) (b503session.TransportKey, error) {
			close(refreshEntered)
			select {
			case <-refreshDone:
				return b503session.TransportKey{}, b503session.ErrTransportDown
			case <-ctx.Done():
				return b503session.TransportKey{}, ctx.Err()
			}
		})
	bus := newB503DispatcherMockBus()
	bus.setResp([2]byte{0, 3}, []byte{1})
	dispatcher := NewRawFrameDispatcher(bus, adapterSource, nil, manager, 0)
	acquired := &Acquisition{dispatcher: dispatcher, manager: manager}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const target = 0x15
	if _, err := acquired.LiveMonitor(ctx, "enable", "", target); err != nil {
		t.Fatal(err)
	}
	if got := acquired.AvailabilityAt(ctx, target); got != "UNKNOWN" {
		t.Errorf("owned, fenced availability = %q, want UNKNOWN", got)
	}
	acquired.Runtime().EBusDriverActivated(2)
	readDone := make(chan *B503ReadError, 1)
	go func() {
		_, err := acquired.LiveMonitor(ctx, "read", "", target)
		readDone <- err
	}()
	select {
	case <-refreshEntered:
	case err := <-readDone:
		t.Fatalf("read completed before refresh: %v", err)
	case <-hangGuard(t):
		t.Fatal("read did not reach refresh")
	}
	if got := acquired.LiveMonitorSession(0x08); got.State != "Refreshing" || !got.Owned {
		t.Errorf("session during refresh = %+v", got)
	}
	if got := acquired.Availability(ctx); got != "UNKNOWN" {
		t.Errorf("refreshing availability = %q, want UNKNOWN", got)
	}
	if _, err := acquired.LiveMonitor(ctx, "read", "", target); err == nil || err.Code != "SESSION_BUSY" {
		t.Errorf("concurrent read during refresh = %v, want SESSION_BUSY", err)
	}
	close(refreshDone)
	select {
	case err := <-readDone:
		if err == nil || err.Code != "TRANSPORT_DOWN" {
			t.Errorf("read after failed refresh = %v, want TRANSPORT_DOWN", err)
		}
	case <-hangGuard(t):
		t.Fatal("read did not finish refresh")
	}
	if got := acquired.LiveMonitorSession(target); got.State != "Idle" || got.Owned {
		t.Errorf("session after failed refresh = %+v", got)
	}
	if got := acquired.AvailabilityAt(ctx, target); got != "UNKNOWN" {
		t.Errorf("cleanup-fenced availability = %q, want UNKNOWN", got)
	}
	want := []protocol.Frame{{Source: adapterSource, Target: target, Primary: 0xb5, Secondary: 3, Data: []byte{0, 3}}}
	if !reflect.DeepEqual(bus.calls, want) {
		t.Errorf("session-gated operations emitted frames: %+v, want only enable: %+v", bus.calls, want)
	}
}
