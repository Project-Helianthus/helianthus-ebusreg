package owner

import (
	"context"
	"encoding/binary"
	"math"
	"strconv"
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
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

func TestVaillantDHWModeFeedsSharedSymbols(t *testing.T) {
	for _, tc := range []struct {
		family string
		code   byte
		token  string
	}{
		{family: "controller-700", code: 1, token: "auto"},
		{family: "controller-720", code: 2, token: "manual"},
		{family: "controller-720", code: 1, token: "auto"},
		{family: "controller-700", code: 2, token: "manual"},
	} {
		t.Run(tc.family+"/"+strconv.Itoa(int(tc.code)), func(t *testing.T) {
			const target, source = byte(0x15), byte(0x31)
			ctx := context.Background()
			identity := registry.DeviceInfo{Address: target, Manufacturer: "Vaillant", DeviceID: tc.family, SerialNumber: "mode-controller"}
			p := &vaillantSemanticPoller{
				reg: newTestRegistry(identity), controller: target, source: source,
				dhw: &vaillantDhwSnapshot{}, installationSession: &energyCatalogueSession{},
				installationCtx: ctx, scheduler: engine.NewSemanticReadScheduler(),
				dhwStaleTTL: DefaultSemanticDHWStaleTTL,
			}
			captured := &captureThermalPublisher{}
			p.RegisterThermalPublisher(&recordingThermalPublisher{capture: captured})
			p.sendFrameFn = func(_ context.Context, request protocol.Frame) (*protocol.Frame, error) {
				if request.Source != source || request.Target != target || request.Data[2] != localDHW.group ||
					request.Data[3] != dhwInstance || binary.LittleEndian.Uint16(request.Data[4:]) != dhwOperationMode {
					t.Fatalf("unexpected DHW mode request: %+v", request)
				}
				return &protocol.Frame{Data: []byte{0, localDHW.group, byte(dhwOperationMode), 0, tc.code}}, nil
			}
			if _, ok := p.readDhwUint16(ctx, dhwOperationMode); !ok {
				t.Fatal("DHW mode read failed")
			}
			if published, err := p.publishThermalGraph(); err != nil || !published {
				t.Fatalf("publish thermal graph: published=%v, err=%v", published, err)
			}
			if len(captured.statements) != 1 || len(captured.statements[0].DHWReadings) != 1 {
				t.Fatalf("DHW mode did not reach the thermal publisher: %+v", captured.statements)
			}
			reading := captured.statements[0].DHWReadings[0].Reading
			reading.Resource = "test-dhw"
			feed, ok := heat.FindFeed(heat.DhwFeeds(), "dhw.mode")
			if !ok {
				t.Fatal("missing DHW mode feed")
			}
			outcome := heat.Apply(feed, reading)
			if tc.token == "" {
				if outcome.Value != nil {
					t.Fatalf("unmapped DHW mode produced %+v", outcome.Value)
				}
				return
			}
			if outcome.Status != heat.StatusFed || outcome.Value == nil || outcome.Value.Kind != semreg.ValueSymbol ||
				outcome.Value.Symbol == nil || outcome.Value.Symbol.Namespace != "thermal.mode.dhw" || outcome.Value.Symbol.Token != tc.token {
				t.Fatalf("DHW mode produced %+v, want %q", outcome, tc.token)
			}
		})
	}
}
