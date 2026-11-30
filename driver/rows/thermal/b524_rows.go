package thermal

import (
	"encoding/binary"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/input"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

// B524QuickMode associates a special-function code with its name and optional overrun.
type B524QuickMode struct {
	Code    byte
	Name    string
	Overrun semreg.DefinitionID
}

// B524QuickModes returns the documented system special-function modes.
func B524QuickModes() []B524QuickMode {
	return []B524QuickMode{
		{0x00, "dormant", ""},
		{0x01, "ventilation", "thermal.overrun.one_time_ventilation"},
		{0x02, "party", "thermal.overrun.party"},
		{0x03, "away", "thermal.overrun.one_day_away"},
		{0x04, "one_day_at_home", "thermal.overrun.one_day_at_home"},
	}
}

// B524SystemQuickMode resolves a documented mode code from the system special-function register.
func B524SystemQuickMode(operation, group, instance byte, register uint16, value byte) (B524QuickMode, bool) {
	if operation == 0x02 && group == 0 && instance == 0 && register == 0x0074 {
		for _, mode := range B524QuickModes() {
			if mode.Code == value {
				return mode, true
			}
		}
	}
	return B524QuickMode{}, false
}

// FrostLimits describes the permitted range and increment for a frost setting.
type FrostLimits struct {
	Min, Max, Step uint16
}

// B524FrostWriteRow describes the selector, applicability and documented limits of a frost write.
type B524FrostWriteRow struct {
	Name           string
	Group          byte
	Register       uint16
	HeatingCircuit bool
	SpecLimits     FrostLimits
}

// B524FrostWrites returns the rows for the frost delay and circuit frost mode.
func B524FrostWrites() []B524FrostWriteRow {
	return []B524FrostWriteRow{
		{"frost_protection_delay_time", 0x00, 0x0003, false, FrostLimits{0, 12, 1}},
		{"circuit_frost_protection_mode", 0x02, 0x000e, true, FrostLimits{0, 1, 1}},
	}
}

// Request encodes an applicable, device-declared write within the device limits when supplied.
// It uses the documented limits when device limits are absent.
func (r B524FrostWriteRow) Request(instance byte, circuitType uint16, declaredWritable bool, value uint16, deviceLimits *FrostLimits) ([]byte, bool) {
	if !declaredWritable || r.HeatingCircuit && circuitType != 1 || !r.HeatingCircuit && instance != 0 {
		return nil, false
	}
	limits := r.SpecLimits
	if deviceLimits != nil {
		limits = *deviceLimits
	}
	if limits.Step == 0 || value < limits.Min || value > limits.Max || (value-limits.Min)%limits.Step != 0 {
		return nil, false
	}
	selector := input.B524Selector{Opcode: 0x02, Operation: 0x01, Group: r.Group, Instance: instance, Register: r.Register}
	return selector.WithValue(binary.LittleEndian.AppendUint16(nil, value)), true
}

// Readback compares the returned two-byte value with the requested setting.
func (r B524FrostWriteRow) Readback(value uint16, payload []byte) operation.ReadbackRelation {
	if len(payload) != 2 {
		return operation.ReadbackInconclusive
	}
	if binary.LittleEndian.Uint16(payload) != value {
		return operation.ReadbackContradicts
	}
	return operation.ReadbackConfirms
}
