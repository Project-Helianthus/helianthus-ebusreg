package owner

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

type retainedIdentityScan func(context.Context, protocol.Frame) (*protocol.Frame, error)

func (s retainedIdentityScan) Send(ctx context.Context, request protocol.Frame) (*protocol.Frame, error) {
	return s(ctx, request)
}

func (f *scheduledRegisterObservationFixture) confirmRetainedIdentity(t *testing.T, respondingAddress byte, complete bool) {
	t.Helper()
	calls := 0
	source := f.poller.source
	bus := retainedIdentityScan(func(_ context.Context, request protocol.Frame) (*protocol.Frame, error) {
		calls++
		response := &protocol.Frame{Source: respondingAddress, Target: source, Primary: request.Primary, Secondary: request.Secondary}
		switch {
		case calls == 1 && request.Source == source && request.Target == f.tc.target && request.Primary == 7 && request.Secondary == 4:
			response.Data = append([]byte{0xb5}, []byte(f.identity.DeviceID)...)
			response.Data = append(response.Data, 1, 0, 1, 0)
		case calls >= 2 && calls <= 5 && request.Source == source && request.Target == respondingAddress &&
			request.Primary == 0xb5 && request.Secondary == 9 && bytes.Equal(request.Data, []byte{byte(0x24 + calls - 2)}):
			if !complete {
				return nil, ebuserrors.ErrNoSuchDevice
			}
			var serial [32]byte
			copy(serial[:], f.identity.SerialNumber)
			offset := (calls - 2) * 8
			response.Data = append([]byte{0}, serial[offset:offset+8]...)
		default:
			t.Fatalf("unexpected identification request %d: %+v", calls, request)
		}
		return response, nil
	})
	outcome, err := registry.ScanDirectedTarget(f.ctx, bus, f.poller.reg, source, f.tc.target)
	if err != nil || outcome != registry.DirectedScanResponded || complete && calls != 5 || !complete && calls != 2 {
		t.Fatalf("directed confirmation = %v, %v with %d requests", outcome, err, calls)
	}
}

func newRetainedBoilerObservation(t *testing.T) *scheduledRegisterObservationFixture {
	t.Helper()
	f := newScheduledRegisterObservationFixture(t, scheduledRegisterObservationCase{
		name: "boiler", point: "flow_temperature", target: 0x08,
		selector: native.RegisterSelector{Primary: 0xb5, Secondary: 9, Opcode: 0x0d, Register: 0x1800},
		request:  []byte{0x0d, 0x18, 0}, payload: []byte{0x80, 2},
	})
	return f
}

func (f *scheduledRegisterObservationFixture) acquireFlowObservation(t *testing.T) time.Duration {
	t.Helper()
	f.received = f.now
	if raw, ok := f.read(false); !ok || !bytes.Equal(raw, f.tc.payload) {
		t.Fatalf("scheduled flow read = %x, %v", raw, ok)
	}
	f.checkRetained(t, true)
	_, ttl := f.device.PointSample(f.tc.selector)
	if ttl <= 0 {
		t.Fatalf("flow freshness TTL = %v", ttl)
	}
	return ttl
}

func TestVaillantRetainedBoilerSurvivesDirectReconfirmation(t *testing.T) {
	f := newRetainedBoilerObservation(t)
	f.confirmRetainedIdentity(t, f.tc.target, true)
	before := f.poller.nativeDeviceWitness(f.tc.target)
	ttl := f.acquireFlowObservation(t)
	f.now = f.received.Add(ttl / 2)

	f.confirmRetainedIdentity(t, f.tc.target, true)
	after := f.poller.nativeDeviceWitness(f.tc.target)
	if before.RegistryProofGeneration != 2 || after.RegistryProofGeneration != 3 ||
		after.RegistryObservationGeneration <= before.RegistryObservationGeneration ||
		!after.Current || after.IdentityAuthority != before.IdentityAuthority {
		t.Fatalf("expected proof renewal at the same authority: %+v -> %+v", before, after)
	}
	got, ageLimit := f.device.PointSample(f.tc.selector)
	if !got.ReceivedAt.Equal(f.received) || ageLimit != ttl {
		t.Errorf("after proof %d -> %d, PointSample time = %v, TTL = %v; want %v, %v",
			before.RegistryProofGeneration, after.RegistryProofGeneration, got.ReceivedAt, ageLimit, f.received, ttl)
	}
	entries, err := f.device.Registers()
	if err != nil || len(entries) != 1 || !entries[0].ReceivedAt.Equal(f.received) {
		t.Errorf("after proof %d -> %d, Registers = %+v, %v", before.RegistryProofGeneration, after.RegistryProofGeneration, entries, err)
	}
	f.checkRetained(t, true)
	f.now = f.received.Add(ttl - time.Nanosecond)
	f.checkRetained(t, true)
	f.now = f.received.Add(ttl + time.Nanosecond)
	f.checkRetained(t, false)
	if f.acquisitions != 1 || f.unrelated != 0 || f.poller.tasks.seq != 0 {
		t.Fatalf("observation access used %d flow requests, %d other requests and %d queued tasks", f.acquisitions-1, f.unrelated, f.poller.tasks.seq)
	}
}

func TestVaillantRetainedBoilerDoesNotReviveAfterIdentityInterruption(t *testing.T) {
	for _, tc := range []struct {
		name      string
		interrupt func(*testing.T, *scheduledRegisterObservationFixture)
	}{
		{"responding address", func(t *testing.T, f *scheduledRegisterObservationFixture) {
			f.confirmRetainedIdentity(t, 0x0a, true)
		}},
		{"manufacturer", func(_ *testing.T, f *scheduledRegisterObservationFixture) {
			changed := f.identity
			changed.Manufacturer = "Synthetic"
			f.poller.reg.Register(changed)
		}},
		{"device ID", func(_ *testing.T, f *scheduledRegisterObservationFixture) {
			changed := f.identity
			changed.DeviceID = "OTHER"
			f.poller.reg.Register(changed)
		}},
		{"replacement serial", func(_ *testing.T, f *scheduledRegisterObservationFixture) {
			changed := f.identity
			changed.SerialNumber = "test-replacement"
			f.poller.reg.Register(changed)
		}},
		{"conflicting qualification", func(_ *testing.T, f *scheduledRegisterObservationFixture) {
			changed := f.identity
			changed.MacAddress = "02:00:00:00:00:02"
			f.poller.reg.Register(changed)
		}},
		{"incomplete directed qualification", func(t *testing.T, f *scheduledRegisterObservationFixture) {
			f.confirmRetainedIdentity(t, f.tc.target, false)
		}},
		{"withdrawn authority with local last-known-good state", func(_ *testing.T, f *scheduledRegisterObservationFixture) {
			f.poller.reg.RegisterStaticSeed(registry.DeviceInfo{
				Address: f.tc.target, DeviceID: "OTHER",
			}, registry.SlotRoleSlave, f.now)
		}},
		{"directed loss", func(t *testing.T, f *scheduledRegisterObservationFixture) {
			bus := retainedIdentityScan(func(context.Context, protocol.Frame) (*protocol.Frame, error) {
				return nil, ebuserrors.ErrNoSuchDevice
			})
			if outcome, err := registry.ScanDirectedTarget(f.ctx, bus, f.poller.reg, f.poller.source, f.tc.target); outcome != registry.DirectedScanNoReply || err != nil {
				t.Fatalf("directed loss = %v, %v", outcome, err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRetainedBoilerObservation(t)
			f.identity.MacAddress = "02:00:00:00:00:01"
			f.poller.reg.Register(f.identity)
			f.acquireFlowObservation(t)
			before := f.poller.nativeDeviceWitness(f.tc.target)

			tc.interrupt(t, f)
			f.checkAbsent(t, f.point)
			if entries, err := f.device.Registers(); len(entries) != 0 || err == nil {
				t.Fatalf("interrupted route = %+v, %v", entries, err)
			}
			f.confirmRetainedIdentity(t, f.tc.target, true)
			after := f.poller.nativeDeviceWitness(f.tc.target)
			if !after.Current || after.IdentityAuthority != before.IdentityAuthority || after.RegistryProofGeneration <= before.RegistryProofGeneration {
				t.Fatalf("original identity was not qualified again: %+v -> %+v", before, after)
			}
			f.checkAbsent(t, f.point)
			if entries, err := f.device.Registers(); len(entries) != 0 || err != nil {
				t.Fatalf("reconfirmed route revived the earlier register: %+v, %v", entries, err)
			}
			if f.acquisitions != 1 || f.unrelated != 0 || f.poller.tasks.seq != 0 {
				t.Fatalf("observation access used %d flow requests, %d other requests and %d queued tasks", f.acquisitions-1, f.unrelated, f.poller.tasks.seq)
			}
			f.now = f.now.Add(time.Second)
			f.received = f.now
			if _, ok := f.read(true); !ok {
				t.Fatal("fresh scheduled read failed")
			}
			f.checkRetained(t, true)
		})
	}
}

func TestVaillantRetainedBoilerWithConcurrentReconfirmation(t *testing.T) {
	f := newRetainedBoilerObservation(t)
	ttl := f.acquireFlowObservation(t)
	f.now = f.received.Add(time.Second)
	start := make(chan struct{})
	var workers sync.WaitGroup
	workers.Add(2)
	go func() {
		defer workers.Done()
		<-start
		for range 200 {
			f.poller.reg.Register(f.identity)
		}
	}()
	go func() {
		defer workers.Done()
		<-start
		for range 200 {
			point, limit := f.device.PointSample(f.tc.selector)
			entries, err := f.device.Registers()
			if !point.ReceivedAt.Equal(f.received) || ttl != limit || err != nil ||
				len(entries) != 1 || !entries[0].ReceivedAt.Equal(f.received) {
				t.Errorf("concurrent renewal hid the retained reply: point=%+v TTL=%v registers=%+v error=%v", point, limit, entries, err)
				return
			}
		}
	}()
	close(start)
	workers.Wait()
	f.checkRetained(t, true)
	if f.acquisitions != 1 || f.unrelated != 0 || f.poller.tasks.seq != 0 {
		t.Fatal("concurrent retained reads issued acquisition work")
	}
}
