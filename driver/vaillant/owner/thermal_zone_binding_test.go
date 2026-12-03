package owner

import (
	"context"
	"encoding/binary"
	"math"
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

func TestThermalZoneBindingNeedsCurrentExactSetpointReply(t *testing.T) {
	const target, source = byte(0x15), byte(0x31)
	identity := registry.DeviceInfo{Address: target, Manufacturer: "Vaillant", DeviceID: "controller-700", SerialNumber: t.Name()}
	p := &vaillantSemanticPoller{
		reg: newTestRegistry(identity), controller: target, source: source,
		installationSession: &energyCatalogueSession{}, scheduler: engine.NewSemanticReadScheduler(),
	}
	p.sendFrameFn = func(_ context.Context, request protocol.Frame) (*protocol.Frame, error) {
		group, instance := request.Data[2], request.Data[3]
		register := binary.LittleEndian.Uint16(request.Data[4:])
		reply := []byte{0, group, byte(register), byte(register >> 8)}
		if instance == 1 {
			return &protocol.Frame{Data: append(reply, 0)}, nil
		}
		return &protocol.Frame{Data: binary.LittleEndian.AppendUint32(reply, math.Float32bits(20.5))}, nil
	}
	statement := heat.Statement{ControllerSerial: identity.SerialNumber, Zones: []heat.Zone{{Instance: 0}, {Instance: 1}}}
	ctx := context.Background()
	p.readB524ValueWithMaxAge(ctx, localZones.opcode, localZones.group, 0, zoneFallbackManualTemp, 0)
	if got := p.thermalBoundZones(target, statement); len(got) != 0 {
		t.Fatalf("neighbouring selector bound zones %v", got)
	}
	for _, zone := range statement.Zones {
		p.readB524ValueWithMaxAge(ctx, localZones.opcode, localZones.group, zone.Instance, zoneTargetTemp, 0)
	}
	if got := p.thermalBoundZones(target, statement); len(got) != 1 || got[0] != 0 {
		t.Fatalf("exact setpoint reply bound zones %v", got)
	}
	mismatched := statement
	mismatched.ControllerSerial = "different-controller"
	if got := p.thermalBoundZones(target, mismatched); len(got) != 0 {
		t.Fatalf("mismatched controller statement retained zone bindings %v", got)
	}
	firstWitness := p.nativeDeviceWitness(target)
	p.reg = newTestRegistry(registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant", DeviceID: "BAI00", SerialNumber: "separate-boiler"}, identity)
	if current := p.nativeDeviceWitness(target); current == firstWitness {
		t.Fatal("fixture did not advance the exact witness")
	}
	if got := p.thermalBoundZones(target, statement); len(got) != 0 {
		t.Fatalf("replacement witness retained zone bindings %v", got)
	}
	p.readB524ValueWithMaxAge(ctx, localZones.opcode, localZones.group, 0, zoneTargetTemp, 0)
	if got := p.thermalBoundZones(target, statement); len(got) != 1 || got[0] != 0 {
		t.Fatalf("replacement witness did not acquire its own binding: %v", got)
	}
	p.SetSourceAndCompanion(source+1, 0)
	if got := p.thermalBoundZones(target, statement); len(got) != 0 {
		t.Fatalf("prior source retained zone bindings %v", got)
	}
}
