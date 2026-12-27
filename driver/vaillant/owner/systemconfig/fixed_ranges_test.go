package systemconfig

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
)

// The expected ranges, registers and payload bytes are written out here and are
// not read from the specification table under test.
func TestSystemConfigFixedRanges(t *testing.T) {
	type accepted struct {
		raw     string
		payload []byte
	}
	fields := []struct {
		name       string
		register   uint16
		valueType  ValueType
		min, max   float64
		rangeText  string
		accepted   []accepted
		outOfRange []string
	}{
		{
			name: "room_humidity_limit_maximum", register: 0x000E, valueType: ValueUint16,
			min: 30, max: 80, rangeText: "out of range [30, 80]",
			accepted:   []accepted{{"30", []byte{0x1E, 0x00}}, {"80", []byte{0x50, 0x00}}},
			outOfRange: []string{"29", "81", "-30"},
		},
		{
			name: "heating_outdoor_bivalence_temperature_limit", register: 0x0023, valueType: ValueFloat32,
			min: -20, max: 30, rangeText: "out of range [-20, 30]",
			accepted:   []accepted{{"-20", []byte{0x00, 0x00, 0xA0, 0xC1}}, {"30", []byte{0x00, 0x00, 0xF0, 0x41}}},
			outOfRange: []string{"-21", "31"},
		},
		{
			name: "heating_flow_temperature_setpoint_maximum_at_heat_pump_fault", register: 0x0026, valueType: ValueFloat32,
			min: 20, max: 80, rangeText: "out of range [20, 80]",
			accepted:   []accepted{{"20", []byte{0x00, 0x00, 0xA0, 0x41}}, {"80", []byte{0x00, 0x00, 0xA0, 0x42}}},
			outOfRange: []string{"19", "81"},
		},
		{
			name: "dhw_flow_temperature_setpoint_maximum", register: 0x0046, valueType: ValueFloat32,
			min: 15, max: 80, rangeText: "out of range [15, 80]",
			accepted:   []accepted{{"15", []byte{0x00, 0x00, 0x70, 0x41}}, {"80", []byte{0x00, 0x00, 0xA0, 0x42}}},
			outOfRange: []string{"14", "81"},
		},
		{
			name: "installer_access_code", register: 0x0076, valueType: ValueUint16,
			min: 0, max: 999, rangeText: "out of range [0, 999]",
			accepted:   []accepted{{"0", []byte{0x00, 0x00}}, {"999", []byte{0xE7, 0x03}}},
			outOfRange: []string{"-1", "1000"},
		},
	}
	identities := []struct {
		name     string
		identity ControllerIdentity
	}{
		{"BASV0", boundTestBaseProfile},
		{"BASV2", boundTestExtendedProfile},
		{"unspecified", ControllerIdentity{}},
	}

	for _, field := range fields {
		for _, id := range identities {
			t.Run(field.name+"/"+id.name, func(t *testing.T) {
				for _, tc := range field.accepted {
					payload, spec, bound, err := EncodeSystemConfigValueForController(field.name, tc.raw, id.identity)
					if err != nil {
						t.Fatalf("%s: %v", tc.raw, err)
					}
					if !bytes.Equal(payload, tc.payload) {
						t.Errorf("%s: payload = %x; want %x", tc.raw, payload, tc.payload)
					}
					if spec.RegisterGroup != 0x00 || spec.RegisterAddr != field.register || spec.ValueType != field.valueType || spec.Min != field.min || spec.Max != field.max {
						t.Errorf("%s: spec = %+v; want register %#04x type %d range [%v, %v]", tc.raw, spec, field.register, field.valueType, field.min, field.max)
					}
					if bound != nil {
						t.Errorf("%s: controller-dependent bound = %+v; want none", tc.raw, *bound)
					}
				}
				for _, raw := range field.outOfRange {
					payload, _, bound, err := EncodeSystemConfigValueForController(field.name, raw, id.identity)
					if !errors.Is(err, ebuserrors.ErrInvalidPayload) || !strings.Contains(err.Error(), field.rangeText) {
						t.Errorf("%s: err = %v; want invalid payload %q", raw, err, field.rangeText)
					}
					if payload != nil {
						t.Errorf("%s: refused input produced payload %x", raw, payload)
					}
					if bound != nil {
						t.Errorf("%s: controller-dependent bound = %+v; want none", raw, *bound)
					}
				}
			})
		}
	}
}
