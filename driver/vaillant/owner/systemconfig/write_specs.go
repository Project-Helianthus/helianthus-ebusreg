package systemconfig

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
)

// OpcodeLocal is the opcode local value of the Vaillant owner.
const OpcodeLocal = byte(0x02)

// Instance is the instance value of the Vaillant owner.
const Instance = byte(0x00)

// ValueType is the value type type of the Vaillant owner.
type ValueType int

const (
	// ValueFloat32 is the value float32 value of the Vaillant owner.
	ValueFloat32 ValueType = iota
	// ValueUint16 is the value uint16 value of the Vaillant owner.
	ValueUint16
	// ValueBoolUint8 is the value bool uint8 value of the Vaillant owner.
	ValueBoolUint8
	// ValueEnumUint16 is the value enum uint16 value of the Vaillant owner.
	ValueEnumUint16
	// ValueCString is the value cstring value of the Vaillant owner.
	ValueCString
	// ValueDateThreeByte is the value date three byte value of the Vaillant owner.
	ValueDateThreeByte
	// ValueHolidayDate accepts the holiday cancellation date.
	ValueHolidayDate
	// ValueHolidayClockTime encodes hours, minutes and seconds.
	ValueHolidayClockTime
	// ValueZoneOperatingMode encodes the driver zone mode as an unsigned word.
	ValueZoneOperatingMode
	// ValueDHWOperatingMode encodes the hot water mode as an unsigned word.
	ValueDHWOperatingMode
)

// ConfigFieldSpec describes a B524 register for config mutations.
type ConfigFieldSpec struct {
	RegisterGroup byte
	RegisterAddr  uint16
	ValueType     ValueType
	Min           float64
	Max           float64
	MaxLen        int
	Enum          map[string]uint16
}

// System config keys are the canonical register names of the B524 OP02 GG00
// catalog. installer_name and installer_phone_number each hold one text that
// the writer splits across a prefix and a suffix register; the address below
// is the prefix register.
var systemConfigFieldSpecs = map[string]ConfigFieldSpec{
	"frost_protection_delay_time":                                  {RegisterGroup: 0x00, RegisterAddr: 0x0003, ValueType: ValueUint16, Min: 0, Max: 12},
	"dhw_outdoor_bivalence_temperature_limit":                      {RegisterGroup: 0x00, RegisterAddr: 0x0001, ValueType: ValueFloat32, Min: unmatchedDHWBivalenceMinC, Max: unmatchedDHWBivalenceMaxC},
	"room_humidity_limit_maximum":                                  {RegisterGroup: 0x00, RegisterAddr: 0x000E, ValueType: ValueUint16, Min: 30, Max: 80},
	"adaptive_heating_curve_enabled":                               {RegisterGroup: 0x00, RegisterAddr: 0x0014, ValueType: ValueBoolUint8},
	"heating_outdoor_bivalence_temperature_limit":                  {RegisterGroup: 0x00, RegisterAddr: 0x0023, ValueType: ValueFloat32, Min: -20.0, Max: 30.0},
	"heating_flow_temperature_setpoint_maximum_at_heat_pump_fault": {RegisterGroup: 0x00, RegisterAddr: 0x0026, ValueType: ValueFloat32, Min: 20.0, Max: 80.0},
	"dhw_flow_temperature_setpoint_maximum":                        {RegisterGroup: 0x00, RegisterAddr: 0x0046, ValueType: ValueFloat32, Min: 15.0, Max: 80.0},
	"maintenance_date":                                             {RegisterGroup: 0x00, RegisterAddr: 0x002C, ValueType: ValueDateThreeByte},
	"installer_name":                                               {RegisterGroup: 0x00, RegisterAddr: 0x006C, ValueType: ValueCString, MaxLen: 12},
	"installer_phone_number":                                       {RegisterGroup: 0x00, RegisterAddr: 0x006F, ValueType: ValueCString, MaxLen: 12},
	"installer_access_code":                                        {RegisterGroup: 0x00, RegisterAddr: 0x0076, ValueType: ValueUint16, Min: 0, Max: 999},
}

// EncodeSystemConfigValue implements the encode system config value step of the Vaillant owner.
func EncodeSystemConfigValue(fieldName, rawValue string) ([]byte, ConfigFieldSpec, error) {
	spec, err := resolveConfigFieldSpec("system", fieldName, systemConfigFieldSpecs)
	if err != nil {
		return nil, ConfigFieldSpec{}, err
	}
	payload, err := EncodeValue(spec, rawValue)
	if err != nil {
		return nil, ConfigFieldSpec{}, err
	}
	return payload, spec, nil
}

// Group implements the group step of the Vaillant owner.
func (s ConfigFieldSpec) Group() byte { return s.RegisterGroup }

// Addr implements the addr step of the Vaillant owner.
func (s ConfigFieldSpec) Addr() uint16 { return s.RegisterAddr }

// FieldSpecs implements the system config field specs step of the Vaillant owner.
func FieldSpecs() map[string]ConfigFieldSpec {
	out := make(map[string]ConfigFieldSpec, len(systemConfigFieldSpecs))
	for name, spec := range systemConfigFieldSpecs {
		out[name] = spec
	}
	return out
}
func resolveConfigFieldSpec(scope, fieldName string, specs map[string]ConfigFieldSpec) (ConfigFieldSpec, error) {
	if spec, ok := specs[fieldName]; ok {
		return spec, nil
	}
	allowed := make([]string, 0, len(specs))
	for key := range specs {
		allowed = append(allowed, key)
	}
	sort.Strings(allowed)
	return ConfigFieldSpec{}, fmt.Errorf("unknown %s field %q (allowed: %s): %w", scope, fieldName, strings.Join(allowed, ", "), ebuserrors.ErrInvalidPayload)
}

// EncodeValue implements the encode value step of the Vaillant owner.
func EncodeValue(spec ConfigFieldSpec, raw string) ([]byte, error) {
	// Reject non-finite numeric input before range comparisons or conversion:
	// NaN makes both comparisons false and must never become a bus payload.
	if spec.ValueType == ValueFloat32 || spec.ValueType == ValueUint16 {
		if value, err := strconv.ParseFloat(strings.TrimSpace(raw), 64); err == nil && (math.IsNaN(value) || math.IsInf(value, 0)) {
			return nil, fmt.Errorf("numeric value %q must be finite: %w", raw, ebuserrors.ErrInvalidPayload)
		}
	}
	switch spec.ValueType {
	case ValueFloat32:
		value, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
		if err != nil {
			return nil, fmt.Errorf("invalid float value %q: %w", raw, ebuserrors.ErrInvalidPayload)
		}
		if value < spec.Min || value > spec.Max {
			return nil, fmt.Errorf("value %.4g out of range [%.4g, %.4g]: %w", value, spec.Min, spec.Max, ebuserrors.ErrInvalidPayload)
		}
		payload := make([]byte, 4)
		binary.LittleEndian.PutUint32(payload, math.Float32bits(float32(value)))
		return payload, nil
	case ValueUint16:
		value, err := parseIntegerString(strings.TrimSpace(raw))
		if err != nil {
			return nil, fmt.Errorf("invalid integer value %q: %w", raw, ebuserrors.ErrInvalidPayload)
		}
		if float64(value) < spec.Min || float64(value) > spec.Max {
			return nil, fmt.Errorf("value %d out of range [%.0f, %.0f]: %w", value, spec.Min, spec.Max, ebuserrors.ErrInvalidPayload)
		}
		payload := make([]byte, 2)
		binary.LittleEndian.PutUint16(payload, uint16(value))
		return payload, nil
	case ValueBoolUint8:
		parsed, ok := parseBoolString(raw)
		if !ok {
			return nil, fmt.Errorf("invalid boolean value %q (expected true/false): %w", raw, ebuserrors.ErrInvalidPayload)
		}
		if parsed {
			return []byte{1}, nil
		}
		return []byte{0}, nil
	case ValueEnumUint16:
		key := strings.ToLower(strings.TrimSpace(raw))
		if spec.Enum == nil {
			return nil, fmt.Errorf("missing enum mapping: %w", ebuserrors.ErrInvalidPayload)
		}
		mapped, ok := spec.Enum[key]
		if !ok {
			return nil, fmt.Errorf("invalid enum value %q (allowed: %s): %w", raw, strings.Join(sortedEnumKeys(spec.Enum), ", "), ebuserrors.ErrInvalidPayload)
		}
		payload := make([]byte, 2)
		binary.LittleEndian.PutUint16(payload, mapped)
		return payload, nil
	case ValueCString:
		return encodeCStringValue(raw, spec.MaxLen)
	case ValueDateThreeByte:
		if strings.TrimSpace(raw) == "2015-01-01" {
			return nil, fmt.Errorf("sentinel date 2015-01-01 rejected: %w", ebuserrors.ErrInvalidPayload)
		}
		return encodeDateThreeByteValue(raw)
	case ValueHolidayDate:
		return encodeDateThreeByteValue(raw)
	case ValueHolidayClockTime:
		return encodeHolidayClockTime(raw)
	case ValueZoneOperatingMode:
		return encodeZoneOperatingMode(raw)
	case ValueDHWOperatingMode:
		return encodeDHWOperatingMode(raw)
	default:
		return nil, fmt.Errorf("unsupported value encoding: %w", ebuserrors.ErrInvalidPayload)
	}
}

func encodeCStringValue(raw string, maxLen int) ([]byte, error) {
	trimmed := strings.TrimSpace(raw)
	for i := 0; i < len(trimmed); i++ {
		b := trimmed[i]
		if b < 0x20 || b > 0x7E {
			return nil, fmt.Errorf("invalid byte 0x%02X at position %d (only printable ASCII 0x20-0x7E allowed): %w", b, i, ebuserrors.ErrInvalidPayload)
		}
	}
	if maxLen > 0 && len(trimmed) > maxLen {
		return nil, fmt.Errorf("string length %d exceeds maxLen %d: %w", len(trimmed), maxLen, ebuserrors.ErrInvalidPayload)
	}
	padLen := len(trimmed) + 1
	if maxLen > 0 && padLen < maxLen+1 {
		padLen = maxLen + 1
	}
	payload := make([]byte, padLen)
	copy(payload, trimmed)
	return payload, nil
}

func encodeDateThreeByteValue(raw string) ([]byte, error) {
	trimmed := strings.TrimSpace(raw)
	t, err := time.Parse("2006-01-02", trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid date %q (expected YYYY-MM-DD): %w", raw, ebuserrors.ErrInvalidPayload)
	}
	year := t.Year()
	if year < 2000 || year > 2099 {
		return nil, fmt.Errorf("year %d out of range [2000, 2099]: %w", year, ebuserrors.ErrInvalidPayload)
	}
	return []byte{byte(t.Day()), byte(t.Month()), byte(year - 2000)}, nil
}

func encodeHolidayClockTime(raw string) ([]byte, error) {
	const layout = "15:04:05"
	value := strings.TrimSpace(raw)
	t, err := time.Parse(layout, value)
	if err != nil || t.Format(layout) != value {
		return nil, fmt.Errorf("invalid clock time %q (expected HH:MM:SS): %w", raw, ebuserrors.ErrInvalidPayload)
	}
	// The nonzero write layout is a hypothesis based on the inverse read codec.
	return []byte{byte(t.Hour()), byte(t.Minute()), byte(t.Second())}, nil
}

func encodeZoneOperatingMode(raw string) ([]byte, error) {
	switch raw {
	case "off":
		return []byte{0, 0}, nil
	case "auto":
		return []byte{1, 0}, nil
	case "manual":
		// Code 2 carries the native label Day on controller-700.
		return []byte{2, 0}, nil
	default:
		return nil, fmt.Errorf("invalid zone operating mode %q (expected off, auto or manual): %w", raw, ebuserrors.ErrInvalidPayload)
	}
}

func encodeDHWOperatingMode(raw string) ([]byte, error) {
	// Native labels for codes 0, 1, and 2 are Off, Auto, and Day on
	// controller-700 and Off, TimeControlled, and Manual on controller-720.
	switch strings.TrimPrefix(raw, "thermal.mode.dhw.") {
	case "off":
		return []byte{0, 0}, nil
	case "auto":
		return []byte{1, 0}, nil
	case "manual":
		return []byte{2, 0}, nil
	default:
		return nil, fmt.Errorf("invalid DHW operating mode %q (expected off, auto or manual): %w", raw, ebuserrors.ErrInvalidPayload)
	}
}

func parseBoolString(raw string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true", "1", "on", "yes":
		return true, true
	case "false", "0", "off", "no":
		return false, true
	default:
		return false, false
	}
}

func parseIntegerString(raw string) (int, error) {
	if raw == "" {
		return 0, fmt.Errorf("empty integer")
	}
	if strings.ContainsAny(raw, ".eE") {
		value, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return 0, err
		}
		if math.IsNaN(value) || math.IsInf(value, 0) || math.Trunc(value) != value {
			return 0, fmt.Errorf("not an integer")
		}
		return int(value), nil
	}
	return strconv.Atoi(raw)
}

func sortedEnumKeys(values map[string]uint16) []string {
	out := make([]string, 0, len(values))
	for key := range values {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

// ConfirmDecodableReadback implements the confirm decodable readback step of the Vaillant owner.
func ConfirmDecodableReadback(spec ConfigFieldSpec, payload []byte) error {
	switch spec.ValueType {
	case ValueFloat32:
		if len(payload) < 4 {
			return fmt.Errorf("float32 payload too short: %w", ebuserrors.ErrInvalidPayload)
		}
		raw := binary.LittleEndian.Uint32(payload[:4])
		value := float64(math.Float32frombits(raw))
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return fmt.Errorf("float32 payload invalid: %w", ebuserrors.ErrInvalidPayload)
		}
		return nil
	case ValueUint16:
		_, ok := decodePayloadUint16(payload)
		if !ok {
			return fmt.Errorf("uint16 payload invalid: %w", ebuserrors.ErrInvalidPayload)
		}
		return nil
	case ValueBoolUint8:
		if len(payload) < 1 {
			return fmt.Errorf("bool payload too short: %w", ebuserrors.ErrInvalidPayload)
		}
		if payload[0] > 1 {
			return fmt.Errorf("bool payload out of range: %w", ebuserrors.ErrInvalidPayload)
		}
		return nil
	case ValueCString:
		return nil
	case ValueDateThreeByte, ValueHolidayDate:
		if len(payload) < 3 {
			return fmt.Errorf("date payload too short: %w", ebuserrors.ErrInvalidPayload)
		}
		return nil
	case ValueHolidayClockTime:
		if len(payload) < 3 {
			return fmt.Errorf("clock time payload too short: %w", ebuserrors.ErrInvalidPayload)
		}
		return nil
	case ValueZoneOperatingMode:
		if len(payload) < 2 {
			return fmt.Errorf("zone operating mode payload too short: %w", ebuserrors.ErrInvalidPayload)
		}
		return nil
	case ValueDHWOperatingMode:
		if len(payload) < 2 {
			return fmt.Errorf("DHW operating mode payload too short: %w", ebuserrors.ErrInvalidPayload)
		}
		return nil
	case ValueEnumUint16:
		value, ok := decodePayloadUint16(payload)
		if !ok {
			return fmt.Errorf("enum payload invalid: %w", ebuserrors.ErrInvalidPayload)
		}
		for _, candidate := range spec.Enum {
			if value == candidate {
				return nil
			}
		}
		return fmt.Errorf("enum payload unknown value %d: %w", value, ebuserrors.ErrInvalidPayload)
	default:
		return fmt.Errorf("unsupported readback decode: %w", ebuserrors.ErrInvalidPayload)
	}
}

// ConfigReadbackMatchesWrite implements the config readback matches write step of the Vaillant owner.
func ConfigReadbackMatchesWrite(spec ConfigFieldSpec, written, readback []byte) bool {
	switch spec.ValueType {
	case ValueFloat32:
		if len(written) < 4 || len(readback) < 4 {
			return false
		}
		return binary.LittleEndian.Uint32(readback[:4]) == binary.LittleEndian.Uint32(written[:4])
	case ValueUint16, ValueEnumUint16:
		want, okWant := decodePayloadUint16(written)
		got, okGot := decodePayloadUint16(readback)
		return okWant && okGot && want == got
	case ValueBoolUint8:
		return len(written) > 0 && len(readback) > 0 && (readback[0] == 0 || readback[0] == 1) && readback[0] == written[0]
	case ValueCString:
		wTrimmed := bytes.TrimRight(written, "\x00")
		rTrimmed := bytes.TrimRight(readback, "\x00")
		return bytes.Equal(wTrimmed, rTrimmed)
	case ValueDateThreeByte, ValueHolidayDate, ValueHolidayClockTime:
		if len(written) < 3 || len(readback) < 3 {
			return false
		}
		return bytes.Equal(written[:3], readback[:3])
	case ValueZoneOperatingMode, ValueDHWOperatingMode:
		return len(written) >= 2 && len(readback) >= 2 && bytes.Equal(written[:2], readback[:2])
	default:
		return false
	}
}

func decodePayloadUint16(payload []byte) (uint16, bool) {
	if len(payload) == 0 {
		return 0, false
	}
	if len(payload) == 1 {
		return uint16(payload[0]), true
	}
	return binary.LittleEndian.Uint16(payload[:2]), true
}
