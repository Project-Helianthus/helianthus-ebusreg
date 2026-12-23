package owner

import (
	"context"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

// The circuit special-function table documents 255 as "no action needed", so a
// live 255 replaces the retained code of the special function that ran before.
func TestVaillantCircuitSpecialFunctionNoActionReplacesRetainedCode(t *testing.T) {
	const target, source = byte(0x15), byte(0x31)
	identity := registry.DeviceInfo{Address: target, Manufacturer: "Vaillant", DeviceID: "controller-700", SerialNumber: t.Name()}
	at := time.Unix(1, 0)
	var code byte
	p := &vaillantSemanticPoller{
		reg: newTestRegistry(identity), controller: target, source: source,
		installationSession: &energyCatalogueSession{}, scheduler: engine.NewSemanticReadScheduler(),
		dhwStaleTTL: DefaultSemanticDHWStaleTTL, nowFn: func() time.Time { return at },
		pauseFn: func(context.Context, time.Duration) bool { return true },
	}
	p.sendFrameFn = func(_ context.Context, req protocol.Frame) (*protocol.Frame, error) {
		return &protocol.Frame{Data: []byte{0, req.Data[2], req.Data[4], req.Data[5], code}}, nil
	}
	for _, instance := range []byte{0, 10} {
		for _, value := range []byte{4, 255, 6, 0} {
			code, at = value, at.Add(time.Second)
			p.readB524ValueWithMaxAge(context.Background(), localCircuits.opcode, localCircuits.group, instance, circuitSpecialFunctionMode, 0)
			var got []heat.DHWReading
			for _, reading := range p.thermalControllerReadings(target, identity.SerialNumber) {
				if reading.Group == localCircuits.group && reading.Instance == instance && reading.Register == circuitSpecialFunctionMode {
					got = append(got, reading)
				}
			}
			if len(got) != 1 || got[0].Code == nil || *got[0].Code != int(value) || !got[0].ReceivedAt.Equal(at) {
				t.Fatalf("instance %d after code %d: retained %+v", instance, value, got)
			}
		}
	}
}
