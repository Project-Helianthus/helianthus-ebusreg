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

func TestVaillantDHWFeedUsesCurrentQualifiedRead(t *testing.T) {
	const target, source = byte(0x15), byte(0x31)
	identity := registry.DeviceInfo{Address: target, Manufacturer: "Vaillant", DeviceID: "controller-700", SerialNumber: t.Name()}
	p := &vaillantSemanticPoller{
		reg: newTestRegistry(identity), controller: target, source: source,
		installationSession: &energyCatalogueSession{}, scheduler: engine.NewSemanticReadScheduler(),
		dhwStaleTTL: DefaultSemanticDHWStaleTTL,
	}
	statement := heat.Statement{ControllerPresent: true, ControllerSerial: identity.SerialNumber, HotWater: true}
	ctx := context.Background()
	p.sendFrameFn = func(_ context.Context, request protocol.Frame) (*protocol.Frame, error) {
		if request.Source != source || request.Target != target {
			t.Fatalf("read from/to %02x/%02x", request.Source, request.Target)
		}
		group := request.Data[2]
		register := binary.LittleEndian.Uint16(request.Data[4:])
		reply := []byte{0, group, byte(register), byte(register >> 8)}
		if register == dhwCurrentTemp {
			return &protocol.Frame{Data: append(reply, 0)}, nil
		}
		return &protocol.Frame{Data: binary.LittleEndian.AppendUint32(reply, math.Float32bits(45.5))}, nil
	}
	for _, read := range []struct {
		opcode, group, instance byte
		register                uint16
	}{
		{localDHW.opcode + 1, localDHW.group, dhwInstance, dhwTargetTemp},
		{localDHW.opcode, localDHW.group + 1, dhwInstance, dhwTargetTemp},
		{localDHW.opcode, localDHW.group, dhwInstance + 1, dhwTargetTemp},
		{localDHW.opcode, localDHW.group, dhwInstance, dhwTargetTemp - 1},
	} {
		p.readB524ValueWithMaxAge(ctx, read.opcode, read.group, read.instance, read.register, 0)
	}
	if got := p.thermalDHWReadings(target, statement); len(got) != 0 {
		t.Fatalf("neighbouring selector supplied DHW evidence: %+v", got)
	}
	p.readDhwFloat(ctx, dhwTargetTemp)
	p.readDhwFloat(ctx, dhwCurrentTemp)
	got := p.thermalDHWReadings(target, statement)
	if len(got) != 1 || got[0].Register != dhwTargetTemp || got[0].Text != "45.5" ||
		got[0].Family != "controller-700" || got[0].ReceivedAt.IsZero() || len(got[0].Reply) != 8 {
		t.Fatalf("valid setting and malformed temperature yielded %+v", got)
	}

	p.controller++
	if got := p.thermalDHWReadings(target, statement); len(got) != 0 {
		t.Fatal("reading carried across controller change")
	}
	p.controller = target
	p.reg.Register(identity)
	if got := p.thermalDHWReadings(target, statement); len(got) != 0 {
		t.Fatal("reading carried across witness generations")
	}
	p.readB524ValueWithMaxAge(ctx, localDHW.opcode, localDHW.group, dhwInstance, dhwTargetTemp, 0)
	if len(p.thermalDHWReadings(target, statement)) != 1 {
		t.Fatal("new witness could not acquire its own reading")
	}
	p.SetSourceAndCompanion(source+1, 0)
	p.SetSourceAndCompanion(source, 0)
	if got := p.thermalDHWReadings(target, statement); len(got) != 0 {
		t.Fatal("reading carried across source rebind")
	}
}
