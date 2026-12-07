package owner

import (
	"context"
	"reflect"
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

func TestAcquisitionQueuesIdentityForResponderFaces(t *testing.T) {
	devices := registry.NewDeviceRegistry(nil)
	for _, addr := range []byte{0x08, 0x15, 0x38} {
		devices.Register(registry.DeviceInfo{Address: addr})
	}
	for _, pair := range [][2]byte{{0x03, 0x08}, {0x33, 0x38}} {
		if err := devices.AliasAddresses(pair[0], pair[1]); err != nil {
			t.Fatal(err)
		}
	}
	a := NewAcquisition(Config{}, Substrate{Registry: devices, Bus: &protocol.Bus{}})
	a.Admit(0x33, 0x38)
	type scan struct {
		source  byte
		targets []byte
	}
	var calls []scan
	original := registryScanDirectedFn
	t.Cleanup(func() { registryScanDirectedFn = original })
	registryScanDirectedFn = func(_ context.Context, _ registry.ScanBus, _ *registry.DeviceRegistry, source byte, targets []byte) ([]registry.DeviceEntry, error) {
		calls = append(calls, scan{source, targets})
		return nil, nil
	}
	for _, addr := range []byte{0, 0xfe, 0xaa, 0x33, 0x38, 0x03, 0x08, 0x15, 0x15} {
		a.EnqueueAddressIdentityProbe(addr)
	}
	if len(calls) != 0 {
		t.Fatalf("identity work ran before the queue drained: %v", calls)
	}
	if err := a.RunRefreshStep(context.Background(), "drain_tasks"); err != nil {
		t.Fatal(err)
	}
	a.EnqueueAddressIdentityProbe(0x08)
	a.EnqueueAddressIdentityProbe(0x15)
	if err := a.RunRefreshStep(context.Background(), "drain_tasks"); err != nil {
		t.Fatal(err)
	}
	want := []scan{{0x33, []byte{0x08}}, {0x33, []byte{0x15}}}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("directed identity scans = %v, want %v", calls, want)
	}
}
