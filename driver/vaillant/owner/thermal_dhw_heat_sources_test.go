package owner

import (
	"context"
	"encoding/binary"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/thermal"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

const (
	dhwTestController = byte(0x15)
	dhwTestBoiler     = byte(0x08)
	dhwTestSource     = byte(0x31)
)

func dhwSourcePoller(identity registry.DeviceInfo) *vaillantSemanticPoller {
	return &vaillantSemanticPoller{
		reg: newTestRegistry(identity), controller: dhwTestController, boilerAddress: identity.Address, source: dhwTestSource,
		installationSession: &energyCatalogueSession{}, scheduler: engine.NewSemanticReadScheduler(),
		dhwStaleTTL: DefaultSemanticDHWStaleTTL, registerSweep: registerSweepState{},
		tasks: newSemanticTaskScheduler(), configInterval: DefaultSemanticDHWStaleTTL / 2,
	}
}

func dhwSourceDraft(p *vaillantSemanticPoller) thermalDraft {
	return thermalDraft{controller: p.controller, boilerAddress: p.boilerAddress}
}

func TestVaillantDHWDemandReadMakesTheBoilerAHeatSource(t *testing.T) {
	ctx := context.Background()
	identity := registry.DeviceInfo{Address: dhwTestBoiler, Manufacturer: "Vaillant", DeviceID: "BAI00", SerialNumber: t.Name()}
	p := dhwSourcePoller(identity)
	hot := heat.Statement{HotWater: true}
	var payload []byte
	p.sendFrameFn = func(_ context.Context, request protocol.Frame) (*protocol.Frame, error) {
		reply := append([]byte{request.Data[1], request.Data[2]}, payload...)
		return &protocol.Frame{Data: reply}, nil
	}
	read := func(register uint16, value ...byte) {
		payload = value
		p.readB509ValueLive(ctx, dhwTestBoiler, register)
	}
	boilers := func() []heat.DHWBoilerDemand {
		t.Helper()
		found, pumps := p.thermalDHWHeatSources(dhwSourceDraft(p), hot)
		if len(pumps) != 0 {
			t.Fatalf("a boiler was taken for a heat pump: %+v", pumps)
		}
		return found
	}
	expect := func(demand bool) {
		t.Helper()
		got := boilers()
		if len(got) != 1 || got[0].Demand != demand || len(got[0].Reply) == 0 || got[0].ReceivedAt.IsZero() ||
			got[0].FreshFor <= 0 || got[0].FreshFor >= got[0].RetainFor {
			t.Fatalf("demand %t = %+v", demand, got)
		}
	}

	read(boilerB509DhwDemandActive+1, 1)
	read(boilerB509DhwDemandActive)
	if got := boilers(); len(got) != 0 {
		t.Fatalf("a neighbouring register or an empty reply is a reading: %+v", got)
	}
	read(boilerB509DhwDemandActive, 1)
	expect(true)
	captured := &captureThermalPublisher{}
	p.dhw, p.installationCtx = &vaillantDhwSnapshot{}, ctx
	p.RegisterThermalPublisher(&recordingThermalPublisher{capture: captured})
	if published, err := p.publishThermalGraph(); err != nil || !published {
		t.Fatalf("publish thermal graph: published=%v, err=%v", published, err)
	}
	if len(captured.statements) != 1 || len(captured.statements[0].DHWBoilerDemands) != 1 || !captured.statements[0].DHWBoilerDemands[0].Demand {
		t.Fatalf("the demand did not reach the thermal publisher: %+v", captured.statements)
	}
	read(boilerB509DhwDemandActive, 0xF0)
	expect(false)
	read(boilerB509DhwDemandActive)
	expect(false)

	if found, _ := p.thermalDHWHeatSources(dhwSourceDraft(p), heat.Statement{}); len(found) != 0 {
		t.Fatal("demand without a hot-water circuit")
	}
	p.controller = 0
	if len(boilers()) != 0 {
		t.Fatal("demand without a controller")
	}
	p.controller, p.boilerAddress = dhwTestController, dhwTestBoiler+1
	if len(boilers()) != 0 {
		t.Fatal("demand of an address that is no longer the boiler")
	}
	p.boilerAddress = dhwTestBoiler
	p.reg.Register(identity)
	if len(boilers()) != 0 {
		t.Fatal("demand carried across witness generations")
	}
	read(boilerB509DhwDemandActive, 1)
	expect(true)
	p.source++
	if len(boilers()) != 0 {
		t.Fatal("demand served to another source")
	}
	p.source--
	p.SetSourceAndCompanion(dhwTestSource+1, 0)
	p.SetSourceAndCompanion(dhwTestSource, 0)
	if len(boilers()) != 0 {
		t.Fatal("demand carried across a source rebind")
	}
}

func TestVaillantHeatPumpHotWaterRegisterMakesItAHeatSource(t *testing.T) {
	for _, tc := range []struct {
		name, deviceID string
		register       native.RegisterSelector
		payload        []byte
		source         bool
	}{
		{"heat pump starts", "EHP00", heatPumpDHWStartsSelector, []byte{7, 0, 0, 0}, true},
		{"interface unit time", "HMU00", heatPumpDHWTimeSelector, []byte{7, 0, 0, 0}, true},
		{"not available", "EHP00", heatPumpDHWStartsSelector, []byte{0xff, 0xff, 0xff, 0xff}, false},
		{"short", "EHP00", heatPumpDHWStartsSelector, []byte{7, 0}, false},
		{"register of the other class", "EHP00", heatPumpDHWTimeSelector, []byte{7, 0, 0, 0}, false},
		{"not a heat pump", "BAI00", heatPumpDHWStartsSelector, []byte{7, 0, 0, 0}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			identity := registry.DeviceInfo{Address: dhwTestBoiler, Manufacturer: "Vaillant", DeviceID: tc.deviceID, SerialNumber: "pump"}
			p := dhwSourcePoller(identity)
			// A heat pump is found by its own address, not as the boiler.
			p.boilerAddress = 0
			p.sendFrameFn = func(_ context.Context, request protocol.Frame) (*protocol.Frame, error) {
				if tc.register.Opcode == 0x54 {
					reply := []byte{request.Data[1], 1, request.Data[3], request.Data[4]}
					return &protocol.Frame{Data: append(reply, tc.payload...)}, nil
				}
				return &protocol.Frame{Data: append([]byte{request.Data[1], request.Data[2]}, tc.payload...)}, nil
			}
			read := native.RegisterRead{Selector: tc.register}
			if !p.sweepRegister(context.Background(), sweepKey{dhwTestBoiler, tc.register}, read) {
				t.Fatal("sweep did not run")
			}
			boilers, pumps := p.thermalDHWHeatSources(dhwSourceDraft(p), heat.Statement{HotWater: true})
			if len(boilers) != 0 || (len(pumps) == 1) != tc.source {
				t.Fatalf("boilers %+v, heat pumps %+v, want a source %t", boilers, pumps, tc.source)
			}
			if tc.source && binary.LittleEndian.Uint16(pumps[0].Reply[len(pumps[0].Reply)-4:]) != 7 {
				t.Fatalf("reply was not kept: %x", pumps[0].Reply)
			}
		})
	}
}

// The register sweep and the refrigerant task together read the two registers
// of a heat pump that name hot water, under the selectors the retention matches.
func TestVaillantHeatPumpHotWaterSelectorsAreRead(t *testing.T) {
	for _, tc := range []struct {
		deviceID string
		want     native.RegisterSelector
	}{{"EHP00", heatPumpDHWStartsSelector}, {"HMU00", heatPumpDHWTimeSelector}} {
		t.Run(tc.deviceID, func(t *testing.T) {
			p := dhwSourcePoller(registry.DeviceInfo{Address: dhwTestBoiler, Manufacturer: "Vaillant", DeviceID: tc.deviceID, SerialNumber: "pump"})
			p.controller, p.boilerAddress = 0, 0
			asked := false
			p.sendFrameFn = func(_ context.Context, request protocol.Frame) (*protocol.Frame, error) {
				if tc.want.Opcode == 0x54 && request.Data[0] == 0x54 {
					reply := []byte{request.Data[1], 1, request.Data[3], request.Data[4], 1, 0, 0, 0}
					asked = asked || binary.BigEndian.Uint16(request.Data[3:]) == tc.want.Register
					return &protocol.Frame{Data: reply}, nil
				}
				asked = asked || (request.Data[0] == tc.want.Opcode && binary.BigEndian.Uint16(request.Data[1:]) == tc.want.Register)
				return &protocol.Frame{Data: []byte{request.Data[1], request.Data[2], 1, 0, 0, 0}}, nil
			}
			p.sweepRegisters(context.Background())
			p.refreshRefrigerant(context.Background())
			p.controller = dhwTestController
			_, pumps := p.thermalDHWHeatSources(dhwSourceDraft(p), heat.Statement{HotWater: true})
			if !asked || len(pumps) != 1 || pumps[0].Register != tc.want.Register {
				t.Fatalf("asked %t, heat pumps %+v", asked, pumps)
			}
		})
	}
}

// A heat pump stays a source of hot water when the configured stale time is
// shorter than the refrigerant cycle that read its register.
func TestVaillantHeatPumpHotWaterSourceWithAShortStaleTime(t *testing.T) {
	for _, stale := range []time.Duration{time.Second, thermal.RefrigerantCycle, DefaultSemanticDHWStaleTTL} {
		t.Run(stale.String(), func(t *testing.T) {
			p := dhwSourcePoller(registry.DeviceInfo{Address: dhwTestBoiler, Manufacturer: "Vaillant", DeviceID: "EHP00", SerialNumber: "pump"})
			p.boilerAddress, p.dhwStaleTTL = 0, stale
			p.sendFrameFn = func(_ context.Context, request protocol.Frame) (*protocol.Frame, error) {
				return &protocol.Frame{Data: []byte{request.Data[1], request.Data[2], 1, 0, 0, 0}}, nil
			}
			p.refreshRefrigerant(context.Background())
			_, pumps := p.thermalDHWHeatSources(dhwSourceDraft(p), heat.Statement{HotWater: true})
			if len(pumps) != 1 || pumps[0].FreshFor != thermal.RefrigerantCycle ||
				pumps[0].RetainFor != max(stale, 2*thermal.RefrigerantCycle) {
				t.Fatalf("heat pumps %+v", pumps)
			}
		})
	}
}
