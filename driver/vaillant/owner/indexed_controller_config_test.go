package owner

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/input"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/writes"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type writeMethodRegistry struct {
	semdriver.NativeRegistry
	methods map[semdriver.MemberID]semdriver.NativeMethod
}

func (r writeMethodRegistry) Method(_ semdriver.NodeRef, spec semdriver.MethodSpec, method semdriver.NativeMethod) error {
	r.methods[spec.Local] = method
	return nil
}

func TestRegisteredIndexedControllerConfigWrites(t *testing.T) {
	values := map[string]struct {
		argument string
		payload  []byte
	}{
		"heating_zone_room_manual_temperature_setpoint":     {"20", []byte{0, 0, 0xa0, 0x41}},
		"zone_room_temperature_setpoint_at_quick_veto":      {"20", []byte{0, 0, 0xa0, 0x41}},
		"zone_quick_veto_time":                              {"2", []byte{0, 0, 0, 0x40}},
		"zone_room_temperature_setpoint_at_holiday":         {"20", []byte{0, 0, 0xa0, 0x41}},
		"heating_zone_room_setback_temperature_setpoint":    {"20", []byte{0, 0, 0xa0, 0x41}},
		"circuit_heating_curve_factor":                      {"1.5", []byte{0, 0, 0xc0, 0x3f}},
		"heating_circuit_flow_temperature_setpoint_maximum": {"45", []byte{0, 0, 0x34, 0x42}},
		"circuit_flow_temperature_setpoint_minimum":         {"20", []byte{0, 0, 0xa0, 0x41}},
		"heating_circuit_outdoor_temperature_limit_maximum": {"20", []byte{0, 0, 0xa0, 0x41}},
		"circuit_room_temperature_influence_mode":           {"thermostat", []byte{2, 0}},
		"circuit_cooling_enabled":                           {"true", []byte{1}},
	}
	rows, err := writes.Inventory()
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.Selector.Family != "local" || row.Selector.Instance != "binding" || row.Form == "unknown" {
			continue
		}
		t.Run(row.Operation, func(t *testing.T) {
			value, ok := values[row.Key]
			if !ok {
				t.Fatalf("no test input for indexed field %q", row.Key)
			}
			checkRegisteredIndexedControllerWrite(t, row, value.argument, value.payload)
		})
	}
}

func checkRegisteredIndexedControllerWrite(t *testing.T, row writes.Row, argument string, payload []byte) {
	t.Helper()
	const source, target, position = 0x31, 0x15, 2
	selectorBytes, err := hex.DecodeString(row.Selector.Group + row.Selector.Register)
	if err != nil || len(selectorBytes) != 3 {
		t.Fatalf("invalid inventory selector %+v: %v", row.Selector, err)
	}
	group, regHi, regLo := selectorBytes[0], selectorBytes[1], selectorBytes[2]
	selector := input.B524Selector{Opcode: 2, Group: group, Instance: position, Register: binary.BigEndian.Uint16(selectorBytes[1:]), Operation: input.OperationRead}
	reply := append([]byte{2, group, regLo, regHi}, payload...)
	wantWrite := append([]byte{source, target, 0xb5, 0x24, byte(6 + len(payload)), 2, 1, group, position, regLo, regHi}, payload...)
	wantRead := []byte{source, target, 0xb5, 0x24, 6, 2, 0, group, position, regLo, regHi}
	wire := &zoneWire{respond: func(frame []byte) []byte {
		switch {
		case bytes.Equal(frame, wantWrite):
			return []byte{0}
		case bytes.Equal(frame, wantRead):
			return reply
		default:
			return nil
		}
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bus := protocol.NewBus(wire, protocol.BusConfig{}, 1)
	bus.Run(ctx)
	p := &vaillantSemanticPoller{
		reg:    newTestRegistry(registry.DeviceInfo{Address: target, Manufacturer: "Vaillant", DeviceID: "controller-720", SerialNumber: "synthetic-controller"}),
		source: source, controller: target, bus: bus, installationCtx: ctx, installationSession: &energyCatalogueSession{},
		zones:    map[byte]*vaillantZoneSnapshot{position: {Present: true}},
		circuits: map[byte]*vaillantCircuitSnapshot{position: {Active: true}},
	}
	witness := p.nativeDeviceWitness(target)
	p.observeControllerWriteAccess(protocol.Frame{Source: source, Target: target}, selector, witness, reply)
	writer := boundControllerConfig{poller: p, target: target, authority: witness.IdentityAuthority}
	registered := writeMethodRegistry{methods: make(map[semdriver.MemberID]semdriver.NativeMethod)}
	if err := output.DeclareControllerConfigMethods(registered, semdriver.NodeRef{}, "test-scope", writer); err != nil {
		t.Fatal(err)
	}
	method := registered.methods[semdriver.MemberID(row.Operation)]
	if method == nil {
		t.Fatal("indexed controller operation was not registered")
	}
	args := []byte(fmt.Sprintf(`{"index":%d,"value":%q}`, position, argument))
	result, err := method(ctx, args)
	frames := wire.sentFrames()
	if err != nil || string(result) != `{"success":true}` {
		t.Fatalf("indexed field %s returned %q, %v, frames %x", row.Key, result, err, frames)
	}
	if len(frames) != 2 || !bytes.Equal(frames[0], wantWrite) || !bytes.Equal(frames[1], wantRead) {
		t.Fatalf("frames %x, want write %x followed by readback %x", frames, wantWrite, wantRead)
	}
}
