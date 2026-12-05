package owner

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"testing"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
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
		"zone_holiday_start_date":                           {"2026-12-20", []byte{20, 12, 26}},
		"zone_holiday_end_date":                             {"2015-01-01", []byte{1, 1, 15}},
		"zone_holiday_start_clock_time":                     {"00:00:00", []byte{0, 0, 0}},
		"zone_holiday_end_clock_time":                       {"18:45:00", []byte{18, 45, 0}},
		"heating_zone_operating_mode":                       {"manual", []byte{2, 0}},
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
			checkRegisteredIndexedControllerWrite(t, row, "controller-720", value.argument, value.payload, "match")
		})
	}
}

func TestRegisteredZoneOperatingModeOnBothFamilies(t *testing.T) {
	row, ok := writes.Operation("ebusreg.operation.zone_operating_mode")
	if !ok || row.Selector.Register != "0006" || row.Selector.Group != "03" {
		t.Fatalf("zone mode selector = %+v", row.Selector)
	}
	for _, family := range []string{"controller-700", "controller-720"} {
		for _, mode := range []struct {
			token string
			code  byte
		}{{"off", 0}, {"auto", 1}, {"manual", 2}} {
			t.Run(family+"/"+mode.token, func(t *testing.T) {
				checkRegisteredIndexedControllerWrite(t, row, family, mode.token, []byte{mode.code, 0}, "match")
			})
		}
	}
}

func TestRegisteredZoneHolidayAndModeDispositions(t *testing.T) {
	for _, setting := range []struct {
		id      string
		value   string
		payload []byte
	}{
		{"zone_holiday_start_date", "2026-12-20", []byte{20, 12, 26}},
		{"zone_holiday_end_date", "2015-01-01", []byte{1, 1, 15}},
		{"zone_holiday_start_clock_time", "00:00:00", []byte{0, 0, 0}},
		{"zone_holiday_end_clock_time", "18:45:00", []byte{18, 45, 0}},
		{"zone_operating_mode", "auto", []byte{1, 0}},
	} {
		row, ok := writes.Operation("ebusreg.operation." + setting.id)
		if !ok {
			t.Fatalf("missing operation %s", setting.id)
		}
		for _, outcome := range []string{"conflict", "short readback", "missing readback", "other zone", "rejection"} {
			t.Run(setting.id+"/"+outcome, func(t *testing.T) {
				checkRegisteredIndexedControllerWrite(t, row, "controller-720", setting.value, setting.payload, outcome)
			})
		}
	}
}

func TestRegisteredZoneOperatingModeRejectsReplacementController(t *testing.T) {
	row, ok := writes.Operation("ebusreg.operation.zone_operating_mode")
	if !ok {
		t.Fatal("missing zone mode operation")
	}
	checkRegisteredIndexedControllerWrite(t, row, "controller-720", "manual", []byte{2, 0}, "replacement")
}

func checkRegisteredIndexedControllerWrite(t *testing.T, row writes.Row, family, argument string, payload []byte, outcome string) {
	t.Helper()
	const source, target, position = 0x31, 0x15, 2
	selectorBytes, err := hex.DecodeString(row.Selector.Group + row.Selector.Register)
	if err != nil || len(selectorBytes) != 3 {
		t.Fatalf("invalid inventory selector %+v: %v", row.Selector, err)
	}
	group, regHi, regLo := selectorBytes[0], selectorBytes[1], selectorBytes[2]
	selector := input.B524Selector{Opcode: 2, Group: group, Instance: position, Register: binary.BigEndian.Uint16(selectorBytes[1:]), Operation: input.OperationRead}
	accessReply := append([]byte{2, group, regLo, regHi}, payload...)
	reply := bytes.Clone(accessReply)
	wantSends := 2
	var wantError string
	switch outcome {
	case "conflict":
		reply[len(reply)-1] ^= 1
		wantError = "B524 configuration readback mismatch"
	case "missing readback", "short readback", "other zone":
		wantError = "B524 configuration write sent, readback unverified"
		switch outcome {
		case "missing readback":
			reply = reply[:4]
		case "short readback":
			reply = reply[:len(reply)-1]
		case "other zone":
			reply = append([]byte{2, position + 1, group, regLo, regHi}, payload...)
		}
	case "rejection":
		wantSends = 1
	case "replacement":
		wantSends = 0
		wantError = errControllerConfigRoute.Error()
	case "match":
	default:
		t.Fatalf("unknown disposition %q", outcome)
	}
	wantWrite := append([]byte{source, target, 0xb5, 0x24, byte(6 + len(payload)), 2, 1, group, position, regLo, regHi}, payload...)
	wantRead := []byte{source, target, 0xb5, 0x24, 6, 2, 0, group, position, regLo, regHi}
	wire := &zoneWire{respond: func(frame []byte) []byte {
		switch {
		case bytes.Equal(frame, wantWrite):
			if outcome == "rejection" {
				return nil
			}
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
	identity := registry.DeviceInfo{Address: target, Manufacturer: "Vaillant", DeviceID: family, SerialNumber: "synthetic-controller"}
	p := &vaillantSemanticPoller{
		reg:    newTestRegistry(identity),
		source: source, controller: target, bus: bus, installationCtx: ctx, installationSession: &energyCatalogueSession{},
		zones:    map[byte]*vaillantZoneSnapshot{position: {Present: true}, position + 1: {Present: true}},
		circuits: map[byte]*vaillantCircuitSnapshot{position: {Active: true}},
	}
	witness := p.nativeDeviceWitness(target)
	request := protocol.Frame{Source: source, Target: target}
	if !controllerWriteAccessRead(selector) {
		t.Fatalf("normal reads do not track write access for %+v", selector)
	}
	p.observeControllerWriteAccess(request, selector, witness, accessReply)
	writer := boundControllerConfig{poller: p, target: target, authority: witness.IdentityAuthority}
	registered := writeMethodRegistry{methods: make(map[semdriver.MemberID]semdriver.NativeMethod)}
	if err := output.DeclareControllerConfigMethods(registered, semdriver.NodeRef{}, "test-scope", writer); err != nil {
		t.Fatal(err)
	}
	method := registered.methods[semdriver.MemberID(row.Operation)]
	if method == nil {
		t.Fatal("indexed controller operation was not registered")
	}
	if outcome == "replacement" {
		identity.SerialNumber = "synthetic-replacement"
		p.reg.Register(identity)
		replacement := p.nativeDeviceWitness(target)
		if !replacement.Current || replacement.IdentityAuthority == witness.IdentityAuthority {
			t.Fatal("fixture did not replace the identity authority")
		}
		p.observeControllerWriteAccess(request, selector, replacement, accessReply)
	}
	args := []byte(fmt.Sprintf(`{"index":%d,"value":%q}`, position, argument))
	result, err := method(ctx, args)
	frames := wire.sentFrames()
	switch {
	case outcome == "rejection":
		if !errors.Is(err, ebuserrors.ErrNACK) {
			t.Fatalf("write rejection = %v, frames %x", err, frames)
		}
	case wantError != "":
		if err == nil || err.Error() != wantError {
			t.Fatalf("write disposition = %v, want %q, frames %x", err, wantError, frames)
		}
	case err != nil || string(result) != `{"success":true}`:
		t.Fatalf("indexed field %s returned %q, %v, frames %x", row.Key, result, err, frames)
	}
	if len(frames) != wantSends || (wantSends >= 1 && !bytes.Equal(frames[0], wantWrite)) ||
		(wantSends == 2 && !bytes.Equal(frames[1], wantRead)) {
		t.Fatalf("frames %x, want %d from write %x followed by readback %x", frames, wantSends, wantWrite, wantRead)
	}
}
