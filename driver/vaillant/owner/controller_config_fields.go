package owner

import (
	"encoding/binary"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/input"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner/systemconfig"
)

type controllerConfigWrite struct {
	selector input.B524Selector
	spec     systemconfig.ConfigFieldSpec
	payload  []byte
}

const zoneSetbackTemperature = uint16(0x0009)

// The frost-protection mode is documented for heating circuits only.
const (
	circuitFrostProtectionMode = uint16(0x000E)
	heatingCircuitType         = uint16(1)
)

func activeHeatingCircuit(circuit *vaillantCircuitSnapshot) bool {
	return circuit != nil && circuit.Active && circuit.CircuitTypeRaw != nil && *circuit.CircuitTypeRaw == heatingCircuitType
}

var controllerZoneFields = map[string]systemconfig.ConfigFieldSpec{
	"heating_zone_room_setback_temperature_setpoint": {RegisterGroup: 3, RegisterAddr: zoneSetbackTemperature, ValueType: systemconfig.ValueFloat32},
	"heating_zone_room_manual_temperature_setpoint":  {RegisterGroup: 3, RegisterAddr: zoneTargetTemp, ValueType: systemconfig.ValueFloat32, Min: 5, Max: 30},
	"zone_room_temperature_setpoint_at_quick_veto":   {RegisterGroup: 3, RegisterAddr: zoneQuickVetoTemp, ValueType: systemconfig.ValueFloat32, Min: 5, Max: 30},
	"zone_quick_veto_time":                           {RegisterGroup: 3, RegisterAddr: zoneQuickVetoDuration, ValueType: systemconfig.ValueFloat32, Min: 0.5, Max: 12},
	"zone_room_temperature_setpoint_at_holiday":      {RegisterGroup: 3, RegisterAddr: zoneHolidaySetpoint, ValueType: systemconfig.ValueFloat32, Min: 5, Max: 30},
	"zone_holiday_start_date":                        {RegisterGroup: 3, RegisterAddr: zoneHolidayStartDate, ValueType: systemconfig.ValueHolidayDate},
	"zone_holiday_end_date":                          {RegisterGroup: 3, RegisterAddr: zoneHolidayEndDate, ValueType: systemconfig.ValueHolidayDate},
	"zone_holiday_start_clock_time":                  {RegisterGroup: 3, RegisterAddr: zoneHolidayStartTime, ValueType: systemconfig.ValueHolidayClockTime},
	"zone_holiday_end_clock_time":                    {RegisterGroup: 3, RegisterAddr: zoneHolidayEndTime, ValueType: systemconfig.ValueHolidayClockTime},
	"heating_zone_operating_mode":                    {RegisterGroup: 3, RegisterAddr: zoneHeatingOpMode, ValueType: systemconfig.ValueZoneOperatingMode},
}

var controllerCircuitFields = map[string]systemconfig.ConfigFieldSpec{
	"circuit_heating_curve_factor":                      {RegisterGroup: 2, RegisterAddr: circuitHeatingCurve, ValueType: systemconfig.ValueFloat32, Min: 0.1, Max: 4},
	"heating_circuit_flow_temperature_setpoint_maximum": {RegisterGroup: 2, RegisterAddr: circuitFlowTempMax, ValueType: systemconfig.ValueFloat32, Min: 15, Max: 80},
	"circuit_flow_temperature_setpoint_minimum":         {RegisterGroup: 2, RegisterAddr: circuitFlowTempMin, ValueType: systemconfig.ValueFloat32, Min: 5, Max: 30},
	"heating_circuit_outdoor_temperature_limit_maximum": {RegisterGroup: 2, RegisterAddr: circuitSummerLimit, ValueType: systemconfig.ValueFloat32, Min: 15, Max: 30},
	"circuit_room_temperature_influence_mode":           {RegisterGroup: 2, RegisterAddr: circuitRoomTempControl, ValueType: systemconfig.ValueEnumUint16, Enum: map[string]uint16{"off": 0, "modulating": 1, "thermostat": 2}},
	"circuit_cooling_enabled":                           {RegisterGroup: 2, RegisterAddr: circuitCoolingEnabled, ValueType: systemconfig.ValueBoolUint8},
	"circuit_frost_protection_mode":                     {RegisterGroup: 2, RegisterAddr: circuitFrostProtectionMode, ValueType: systemconfig.ValueUint16, Min: 0, Max: 1},
}

var controllerSystemFields = systemconfig.FieldSpecs()

func controllerWriteAccessRead(selector input.B524Selector) bool {
	if selector.Opcode != input.OpcodeLocal {
		return false
	}
	var fields map[string]systemconfig.ConfigFieldSpec
	switch selector.Group {
	case 0:
		if selector.Instance != 0 {
			return false
		}
		if selector.Register == systemInstallerName2 || selector.Register == systemInstallerPhone2 || selector.Register == systemOff {
			return true
		}
		fields = controllerSystemFields
	case 1:
		return selector.Instance == dhwInstance && (selector.Register == dhwOperationMode || selector.Register == dhwTargetTemp)
	case 2:
		fields = controllerCircuitFields
	case 3:
		fields = controllerZoneFields
	}
	for _, spec := range fields {
		if spec.Addr() == selector.Register {
			return true
		}
	}
	return false
}

func (p *vaillantSemanticPoller) encodeControllerConfig(surface string, index *byte, field, raw string) ([]controllerConfigWrite, error) {
	switch surface {
	case "set_system_config", "ebus_v1_semantic_system_set_config":
		if pair, ok := systemCStringPairSpecs[field]; ok {
			return encodeControllerConfigPair(field, raw, pair)
		}
		payload, spec, _, err := systemconfig.EncodeSystemConfigValueForController(field, raw, p.controllerB524Identity())
		if err != nil {
			return nil, err
		}
		return []controllerConfigWrite{newControllerConfigWrite(spec, 0, payload)}, nil
	case "thermal.operation.set_mode":
		spec := systemconfig.ConfigFieldSpec{RegisterGroup: 0, RegisterAddr: systemOff, ValueType: systemconfig.ValueBoolUint8}
		switch raw {
		case "off":
			return []controllerConfigWrite{newControllerConfigWrite(spec, 0, []byte{1})}, nil
		case "auto":
			return []controllerConfigWrite{newControllerConfigWrite(spec, 0, []byte{0})}, nil
		default:
			return nil, fmt.Errorf("unknown system switch value %q", raw)
		}
	case "ebusreg":
		if field == "heating_zone_room_setback_temperature_setpoint" {
			return encodeIndexedControllerConfig(controllerZoneFields, index, field, raw)
		}
		if field == "dhw_temperature_setpoint" && index == nil {
			return encodeDHWTargetConfig(raw)
		}
		if field == "dhw_operating_mode" && index == nil {
			spec := systemconfig.ConfigFieldSpec{RegisterGroup: localDHW.group, RegisterAddr: dhwOperationMode, ValueType: systemconfig.ValueDHWOperatingMode}
			payload, err := systemconfig.EncodeValue(spec, raw)
			if err != nil {
				return nil, err
			}
			return []controllerConfigWrite{newControllerConfigWrite(spec, dhwInstance, payload)}, nil
		}
		return nil, fmt.Errorf("unqualified controller setting %q", field)
	case "set_zone_config":
		return encodeIndexedControllerConfig(controllerZoneFields, index, field, raw)
	case "set_circuit_config":
		if field == "heating_circuit_flow_temperature_setpoint_minimum" {
			field = "circuit_flow_temperature_setpoint_minimum"
		}
		return encodeIndexedControllerConfig(controllerCircuitFields, index, field, raw)
	default:
		return nil, fmt.Errorf("unknown controller configuration surface %q", surface)
	}
}

func encodeDHWTargetConfig(raw string) ([]controllerConfigWrite, error) {
	kelvin, ok := new(big.Rat).SetString(strings.TrimSpace(raw))
	if !ok {
		return nil, fmt.Errorf("invalid DHW target temperature in kelvin")
	}
	celsius, _ := kelvin.Sub(kelvin, big.NewRat(27315, 100)).Float32()
	if math.IsInf(float64(celsius), 0) {
		return nil, fmt.Errorf("invalid DHW target temperature in kelvin")
	}
	spec := systemconfig.ConfigFieldSpec{RegisterGroup: localDHW.group, RegisterAddr: dhwTargetTemp, ValueType: systemconfig.ValueFloat32}
	payload := binary.LittleEndian.AppendUint32(nil, math.Float32bits(celsius))
	return []controllerConfigWrite{newControllerConfigWrite(spec, dhwInstance, payload)}, nil
}

func encodeIndexedControllerConfig(fields map[string]systemconfig.ConfigFieldSpec, index *byte, field, raw string) ([]controllerConfigWrite, error) {
	spec, ok := fields[field]
	if !ok || index == nil {
		return nil, fmt.Errorf("unqualified indexed controller setting %q", field)
	}
	payload, err := encodeIndexedControllerValue(spec, raw)
	if err != nil {
		return nil, err
	}
	return []controllerConfigWrite{newControllerConfigWrite(spec, *index, payload)}, nil
}

func encodeIndexedControllerValue(spec systemconfig.ConfigFieldSpec, raw string) ([]byte, error) {
	if spec.Group() != localZones.group || spec.Addr() != zoneSetbackTemperature {
		return systemconfig.EncodeValue(spec, raw)
	}
	// The setback row specifies float32 Celsius and gives no numeric range.
	value, err := strconv.ParseFloat(strings.TrimSpace(raw), 32)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return nil, fmt.Errorf("invalid setback temperature")
	}
	return binary.LittleEndian.AppendUint32(nil, math.Float32bits(float32(value))), nil
}

func newControllerConfigWrite(spec systemconfig.ConfigFieldSpec, instance byte, payload []byte) controllerConfigWrite {
	return controllerConfigWrite{spec: spec, payload: payload, selector: input.B524Selector{
		Opcode: input.OpcodeLocal, Group: spec.Group(), Instance: instance, Register: spec.Addr(), Operation: input.OperationRead,
	}}
}

func encodeControllerConfigPair(field, raw string, pair cstringPairSpec) ([]controllerConfigWrite, error) {
	spec := controllerSystemFields[field]
	payload, err := systemconfig.EncodeValue(spec, raw)
	if err != nil {
		return nil, err
	}
	if field == "installer_phone_number" && strings.ContainsFunc(strings.TrimSpace(raw), func(r rune) bool {
		return (r < '0' || r > '9') && r != '+' && r != '(' && r != ')' && r != ' '
	}) {
		return nil, fmt.Errorf("invalid installer phone character")
	}
	// The two native CStrings each carry six bytes plus a terminator.
	text := make([]byte, 12)
	copy(text, payload)
	first := newControllerConfigWrite(spec, 0, append(text[:6:6], 0))
	spec.RegisterAddr = pair.addr2
	return []controllerConfigWrite{first, newControllerConfigWrite(spec, 0, append(text[6:12:12], 0))}, nil
}
