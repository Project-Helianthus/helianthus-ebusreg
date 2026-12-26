// Package thermal defines eBUS rows and evaluators for thermal devices.
package thermal

import (
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/thermal"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

const (
	heatPump          = "heat_pump"
	heatPumpInterface = "heat_pump_interface_unit"

	// RefrigerantCycle is the interval between refrigerant poll cycles.
	RefrigerantCycle = 60 * time.Second
)

// B509Selector identifies a read by device class and request body.
type B509Selector struct {
	Class string
	Body  string
}

func direct(register string) B509Selector {
	return B509Selector{Class: heatPump, Body: "\x0d" + register}
}

func dataPoint(address string) B509Selector {
	return B509Selector{Class: heatPumpInterface, Body: "\x54\x02\x00" + address}
}

// B509Row describes a native reading, its wire layout, evidence and poll eligibility.
type B509Row struct {
	Selector                             B509Selector
	Name, Unit, Codec, Level, Unresolved string
	Scheduled                            bool
	Layout                               roweval.Layout
}

// interfaceValueOffset is the bit at which the value of a heat pump interface
// unit reply starts, after the head 02 01 REG TYPE.
const interfaceValueOffset = 32

// B509Rows returns the native refrigerant and compressor rows and the air inlet
// temperature of the heat pump interface unit. The layout of an interface unit
// row places its value in the whole reply, after the reply head.
func B509Rows() []B509Row {
	signedTemperatureLayout := func() roweval.Layout {
		l := layout(16, "signed")
		l.Sentinels = map[uint64]string{0x8000: "unavailable"}
		return l
	}
	uch := layout(8, "unsigned")
	word := layout(16, "unsigned")
	ulg := layout(32, "unsigned")
	unsignedLong := ulg
	unsignedLong.Sentinels = map[uint64]string{0xffffffff: "unavailable"}
	exp := layout(32, "float32")
	interfaceExp := exp
	interfaceExp.BitOffset = interfaceValueOffset
	interfaceWord := word
	interfaceWord.BitOffset = interfaceValueOffset
	raw := roweval.Layout{}
	// Direct pressure sensors put the bar value first and retain the trailing status in the raw reply.
	return []B509Row{
		{direct("\x8d\x00"), "refrigerant_superheat", "K", "temp", "Hypothesis", "", true, signedTemperatureLayout()},
		{direct("\x8e\x00"), "refrigerant_subcooling", "K", "temp", "Hypothesis", "", true, signedTemperatureLayout()},
		{direct("\x14\x00"), "refrigerant_high_pressure", "bar", "sensor", "Hypothesis", "absolute or gauge reference unresolved", true, exp},
		{direct("\x15\x00"), "refrigerant_low_pressure", "bar", "sensor", "Hypothesis", "absolute or gauge reference unresolved", true, exp},
		{direct("\xa8\x00"), "compressor_dhw_start_count", "count", "counter", "Hypothesis", "", true, unsignedLong},
		{direct("\xb4\x00"), "compressor_high_pressure_cutout_count", "count", "counter", "Hypothesis", "", true, unsignedLong},
		{direct("\xe4\x00"), "compressor_state", "", "UCH enum", "Hypothesis", "state symbols unresolved", false, uch},
		{direct("\xe9\x00"), "compressor_control_state", "", "UCH enum", "Hypothesis", "state symbols unresolved", false, uch},
		{direct("\xe6\x00"), "compressor_minimum_on_duration", "s", "seconds", "Hypothesis", "", false, unsignedLong},
		{direct("\xe7\x00"), "compressor_minimum_off_duration", "s", "seconds", "Hypothesis", "", false, unsignedLong},
		{direct("\xe8\x00"), "compressor_minimum_start_interval", "s", "seconds", "Hypothesis", "", false, unsignedLong},
		{direct("\xe9\x01"), "refrigerant_low_pressure_maximum", "", "ULG", "Hypothesis", "unit, limit or recorded maximum, and pressure side unresolved", false, ulg},
		{direct("\x80\x00"), "compressor_energy_integral", "", "value", "Hypothesis", "codec and unit unresolved", false, raw},
		{dataPoint("\x0d\x0a"), "compressor_speed", "rev/s", "EXP", "Hypothesis", "", true, interfaceExp},
		// The interface unit reports this pressure as a gauge pressure.
		{dataPoint("\x6a\x09"), "refrigerant_high_pressure", "bar", "EXP", "Hypothesis", "", true, interfaceExp},
		{dataPoint("\x98\x08"), "compressor_inlet_temperature", "°C", "tempv", "Hypothesis", "", true, interfaceExp},
		{dataPoint("\xa2\x08"), "compressor_outlet_temperature", "°C", "tempv", "Hypothesis", "", true, interfaceExp},
		{dataPoint("\xa7\x0e"), "refrigerant_evaporation_temperature", "°C", "tempv", "Hypothesis", "", true, interfaceExp},
		{dataPoint("\xc2\x0b"), "compressor_operating_time", "h", "word", "Hypothesis", "", true, interfaceWord},
		{dataPoint("\xc3\x0b"), "compressor_start_count", "count", "word", "Hypothesis", "", true, interfaceWord},
		{dataPoint("\xa6\x0e"), "refrigerant_condensation_temperature", "°C", "tempv", "Hypothesis", "diagnostic flow or condensation temperature unresolved", false, interfaceExp},
		{dataPoint("\xac\x08"), "electronic_expansion_valve_outlet_temperature", "°C", "tempv", "Hypothesis", "expansion valve outlet or environment-circuit heat-exchanger inlet unresolved", false, interfaceExp},
		{dataPoint("\xa9\x0e"), "refrigerant_superheat", "K", "tempv", "Hypothesis", "equivalence to register 8D00 unresolved", false, interfaceExp},
		{dataPoint("\xde\x08"), "air_inlet_temperature", "°C", "tempv", "Hypothesis", "", false, interfaceExp},
	}
}

// RefrigerantReads returns the scheduled B509 frames for the given device class.
func RefrigerantReads(class string, source, target byte) []protocol.Frame {
	var reads []protocol.Frame
	for _, row := range B509Rows() {
		if row.Scheduled && row.Selector.Class == class {
			reads = append(reads, protocol.Frame{Source: source, Target: target, Primary: 0xb5, Secondary: 0x09, Data: []byte(row.Selector.Body), FrameType: protocol.FrameTypeInitiatorTarget})
		}
	}
	return reads
}

// DecodeB509 returns the native quantity of a reading. The payload of a heat
// pump interface unit reading is the whole reply; a reply without a value, or a
// selector without a layout, gives none.
func DecodeB509(selector B509Selector, payload []byte) (semreg.Decimal, bool) {
	for _, row := range B509Rows() {
		if row.Selector != selector {
			continue
		}
		if row.Layout.Width == 0 || (selector.Class == heatPumpInterface && !interfaceReplyHasValue(selector.Body, payload)) {
			break
		}
		table := B509Table("")
		table.Bindings = nil
		out, err := roweval.Evaluate(table, roweval.Acquired[B509Selector]{Selector: selector, Payload: payload, Descriptors: descriptors[B509Selector]()})
		if err != nil || out.Native == nil || out.Native.Value == nil || out.Native.Value.Quantity == nil {
			break
		}
		return out.Native.Value.Quantity.Number, true
	}
	return semreg.Decimal{}, false
}

// B509Table returns the decodable native rows and the evaporation temperature binding.
// The table does not check the reply head of an interface unit reading; EvaluateB509 does.
func B509Table(policy semreg.PolicyID) roweval.Table[B509Selector] {
	selector := dataPoint("\xa7\x0e")
	table := roweval.Table[B509Selector]{}
	for _, row := range B509Rows() {
		if row.Layout.Width == 0 {
			continue
		}
		native := roweval.NativeRow[B509Selector]{ID: row.Name, Unit: row.Unit, At: row.Selector, Wire: row.Layout}
		switch {
		case row.Layout.Codec == "signed":
			native.Decode.Numeric = &roweval.Affine{Num: 1, Den: 16}
		case row.Codec == "seconds":
			native.Decode.Numeric = &roweval.Affine{Num: 1, Den: 2}
		}
		table.Native = append(table.Native, native)
		if row.Selector == selector {
			table.Bindings = append(table.Bindings, evaporationBinding(row.Name, policy))
		}
	}
	return table
}

func evaporationBinding(nativeID string, policy semreg.PolicyID) roweval.BindingRow {
	pack := thermal.New().Pack()
	ref := func(id semreg.DefinitionID) semreg.DefinitionRef {
		return semreg.DefinitionRef{Pack: pack, ID: id, Version: pack.Version}
	}
	return roweval.BindingRow{
		NativeID: nativeID, SubjectRole: "refrigerant",
		Service:    ref("thermal.service.refrigerant_circuit"),
		Capability: ref("thermal.capability.read.refrigerant_circuit"),
		Read: &roweval.ReadRow{
			Fact:       ref("thermal.measurement.refrigerant_evaporating_temperature"),
			Dimensions: map[semreg.DefinitionID]string{"thermal.dimension.refrigerant_circuit": "refrigerant_circuit"},
			Unit:       "unit.kelvin", Policy: policy,
			ToRegistry: roweval.Convert{Numeric: &roweval.Affine{Num: 1, Den: 1, Add: semreg.Decimal{Coefficient: "27315", Exponent10: -2}}},
		},
	}
}
