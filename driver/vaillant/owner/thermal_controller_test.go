package owner

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

func TestVaillantControllerFactsRetainOnlyExactLiveReplies(t *testing.T) {
	const target, source = byte(0x15), byte(0x31)
	identity := registry.DeviceInfo{Address: target, Manufacturer: "Vaillant", DeviceID: "controller-720", SerialNumber: t.Name()}
	at := time.Unix(1, 0)
	p := &vaillantSemanticPoller{
		reg: newTestRegistry(identity), controller: target, source: source,
		installationSession: &energyCatalogueSession{}, scheduler: engine.NewSemanticReadScheduler(),
		dhwStaleTTL: DefaultSemanticDHWStaleTTL, nowFn: func() time.Time { return at },
		pauseFn: func(context.Context, time.Duration) bool { return true },
	}
	p.sendFrameFn = func(_ context.Context, req protocol.Frame) (*protocol.Frame, error) {
		group, instance := req.Data[2], req.Data[3]
		register := binary.LittleEndian.Uint16(req.Data[4:])
		header := []byte{0, group, byte(register), byte(register >> 8)}
		if instance == 1 {
			// The native view accepts this one-based alias. It does not
			// establish identity for a thermal fact at position one.
			header = []byte{0, 2, group, byte(register), byte(register >> 8)}
		}
		return &protocol.Frame{Data: binary.LittleEndian.AppendUint32(header, math.Float32bits(19.5))}, nil
	}
	ctx := context.Background()
	p.readB524ValueWithMaxAge(ctx, localZones.opcode, localZones.group, 0, zoneFallbackManualTemp, 0)
	p.readB524ValueWithMaxAge(ctx, localZones.opcode, localZones.group, 1, zoneTargetTemp, 0)
	if got := p.thermalControllerReadings(target, identity.SerialNumber); len(got) != 0 {
		t.Fatalf("adjacent register or echoed position fed a controller fact: %+v", got)
	}
	p.readB524ValueWithMaxAge(ctx, localZones.opcode, localZones.group, 0, zoneTargetTemp, 0)
	at = at.Add(time.Second)
	got := p.thermalControllerReadings(target, identity.SerialNumber)
	if len(got) != 1 || got[0].Register != zoneTargetTemp || got[0].Text != "19.5" ||
		!got[0].ReceivedAt.Equal(at.Add(-time.Second)) || !got[0].EvaluatedAt.Equal(at) {
		t.Fatalf("exact read lost value or receipt time: %+v", got)
	}
	p.SetSourceAndCompanion(source+1, 0)
	p.SetSourceAndCompanion(source, 0)
	if got := p.thermalControllerReadings(target, identity.SerialNumber); len(got) != 0 {
		t.Fatalf("source rebind carried old observation: %+v", got)
	}
}

func TestVaillantSweptSetbackKeepsItsOwnRole(t *testing.T) {
	const target, source = byte(0x15), byte(0x31)
	identity := registry.DeviceInfo{Address: target, Manufacturer: "Vaillant", DeviceID: "controller-720", SerialNumber: t.Name()}
	at := time.Unix(1, 0)
	p := &vaillantSemanticPoller{
		reg: newTestRegistry(identity), controller: target, source: source,
		installationSession: &energyCatalogueSession{}, nowFn: func() time.Time { return at },
		dhwStaleTTL: DefaultSemanticDHWStaleTTL,
	}
	rows := native.RegisterSweep("controller", "controller-720", map[native.RegisterGroup][]byte{{Opcode: 2, Group: 3}: {1}}, nil)
	for _, row := range rows {
		if row.Selector.Group != 3 || row.Selector.Register != 0x0009 {
			continue
		}
		request := row.Request(source, target)
		reply := []byte{2, 3, 0x09, 0, 0, 0, 0x80, 0x41}
		p.observeSweptControllerRead(request, row, p.nativeDeviceWitness(target), reply, at, time.Minute)
		got := p.thermalControllerReadings(target, identity.SerialNumber)
		if len(got) != 1 || got[0].Register != 0x0009 || got[0].Instance != 1 || got[0].Text != "16" {
			t.Fatalf("setback sweep lost its own role: %+v", got)
		}
		payload, err := p.encodeControllerConfig("set_zone_config", &row.Selector.Instance, "heating_zone_room_setback_temperature_setpoint", "16")
		if err != nil || len(payload) != 1 || payload[0].selector.Register != 0x0009 ||
			!bytes.Equal(payload[0].payload, reply[4:]) {
			t.Fatalf("setback encoding = %+v, %v", payload, err)
		}
		return
	}
	t.Fatal("no source-backed setback row in native sweep")
}
