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

func TestThermalBindingNeedsCurrentExactPositionReply(t *testing.T) {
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
		if group == localCircuits.group && register == circuitTypeRegister {
			return &protocol.Frame{Data: append(reply, 4, 0)}, nil
		}
		return &protocol.Frame{Data: binary.LittleEndian.AppendUint32(reply, math.Float32bits(20.5))}, nil
	}
	statement := heat.Statement{
		ControllerSerial: identity.SerialNumber,
		Zones:            []heat.Zone{{Instance: 0}, {Instance: 1}},
		Circuits:         []heat.Circuit{{Instance: 0}},
	}
	ctx := context.Background()
	p.readB524ValueWithMaxAge(ctx, localZones.opcode, localZones.group, 0, zoneFallbackManualTemp, 0)
	if got, _ := p.thermalBoundPositions(target, statement); len(got) != 0 {
		t.Fatalf("neighbouring selector bound zones %v", got)
	}
	for _, zone := range statement.Zones {
		p.readB524ValueWithMaxAge(ctx, localZones.opcode, localZones.group, zone.Instance, zoneTargetTemp, 0)
	}
	if got, circuits := p.thermalBoundPositions(target, statement); len(got) != 1 || got[0] != 0 || len(circuits) != 0 {
		t.Fatalf("zone setpoint reply bound zones %v, circuits %v", got, circuits)
	}
	p.readB524ValueWithMaxAge(ctx, localCircuits.opcode, localCircuits.group, 0, circuitTypeRegister, 0)
	if got, circuits := p.thermalBoundPositions(target, statement); len(got) != 1 || len(circuits) != 1 || circuits[0] != 0 {
		t.Fatalf("exact circuit reply bound zones %v, circuits %v", got, circuits)
	}
	mismatched := statement
	mismatched.ControllerSerial = "different-controller"
	if got, circuits := p.thermalBoundPositions(target, mismatched); len(got) != 0 || len(circuits) != 0 {
		t.Fatalf("mismatched controller statement retained zone bindings %v", got)
	}
	firstWitness := p.nativeDeviceWitness(target)
	p.reg = newTestRegistry(registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant", DeviceID: "BAI00", SerialNumber: "separate-boiler"}, identity)
	if current := p.nativeDeviceWitness(target); current == firstWitness {
		t.Fatal("fixture did not advance the exact witness")
	}
	if got, _ := p.thermalBoundPositions(target, statement); len(got) != 0 {
		t.Fatalf("replacement witness retained zone bindings %v", got)
	}
	p.readB524ValueWithMaxAge(ctx, localZones.opcode, localZones.group, 0, zoneTargetTemp, 0)
	if got, _ := p.thermalBoundPositions(target, statement); len(got) != 1 || got[0] != 0 {
		t.Fatalf("replacement witness did not acquire its own binding: %v", got)
	}
	p.SetSourceAndCompanion(source+1, 0)
	if got, _ := p.thermalBoundPositions(target, statement); len(got) != 0 {
		t.Fatalf("prior source retained zone bindings %v", got)
	}
}
