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
	RefrigerantCycle  = 60 * time.Second
)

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

type B509Row struct {
	Selector                             B509Selector
	Name, Unit, Codec, Level, Unresolved string
	Scheduled                            bool
	Layout                               roweval.Layout
}

func B509Rows() []B509Row {
	d2c := func() roweval.Layout {
		l := layout(16, "signed")
		l.Sentinels = map[uint64]string{0x8000: "unavailable"}
		return l
	}
	uch := layout(8, "unsigned")
	word := layout(16, "unsigned")
	ulg := layout(32, "unsigned")
	exp := layout(32, "float32")
	raw := roweval.Layout{}
	return []B509Row{
		{direct("\x8d\x00"), "refrigerant_superheat", "K", "temp", "Hypothesis", "codec layout unresolved", true, raw},
		{direct("\x8e\x00"), "refrigerant_subcooling", "K", "temp", "Hypothesis", "codec layout unresolved", true, raw},
		{direct("\x14\x00"), "refrigerant_high_pressure", "bar", "sensor", "Hypothesis", "codec layout and absolute or gauge reference unresolved", true, raw},
		{direct("\x15\x00"), "refrigerant_low_pressure", "bar", "sensor", "Hypothesis", "codec layout and absolute or gauge reference unresolved", true, raw},
		{direct("\xa8\x00"), "compressor_dhw_start_count", "count", "counter", "Hypothesis", "codec layout unresolved", true, raw},
		{direct("\xb4\x00"), "compressor_high_pressure_cutout_count", "count", "counter", "Hypothesis", "codec layout unresolved", true, raw},
		{direct("\xe4\x00"), "compressor_state", "", "UCH enum", "Hypothesis", "state symbols unresolved", false, uch},
		{direct("\xe9\x00"), "compressor_control_state", "", "UCH enum", "Hypothesis", "state symbols unresolved", false, uch},
		{direct("\xe6\x00"), "compressor_minimum_on_duration", "s", "seconds", "Hypothesis", "codec layout unresolved", false, raw},
		{direct("\xe7\x00"), "compressor_minimum_off_duration", "s", "seconds", "Hypothesis", "codec layout unresolved", false, raw},
		{direct("\xe8\x00"), "compressor_minimum_start_interval", "s", "seconds", "Hypothesis", "codec layout unresolved", false, raw},
		{direct("\xe9\x01"), "refrigerant_low_pressure_maximum", "", "ULG", "Hypothesis", "unit, limit or recorded maximum, and pressure side unresolved", false, ulg},
		{direct("\x80\x00"), "compressor_energy_integral", "", "value", "Hypothesis", "codec and unit unresolved", false, raw},
		{dataPoint("\x0d\x0a"), "compressor_speed", "", "EXP", "Hypothesis", "revolutions per minute or per second unresolved", true, exp},
		{dataPoint("\x6a\x09"), "refrigerant_high_pressure", "bar", "EXP", "Hypothesis", "absolute or gauge reference unresolved", true, exp},
		{dataPoint("\x98\x08"), "compressor_inlet_temperature", "°C", "tempv", "Hypothesis", "", true, d2c()},
		{dataPoint("\xa2\x08"), "compressor_outlet_temperature", "°C", "tempv", "Hypothesis", "", true, d2c()},
		{dataPoint("\xa7\x0e"), "refrigerant_evaporation_temperature", "°C", "tempv", "Hypothesis", "", true, d2c()},
		{dataPoint("\xc2\x0b"), "compressor_operating_time", "h", "word", "Hypothesis", "", true, word},
		{dataPoint("\xc3\x0b"), "compressor_start_count", "count", "word", "Hypothesis", "", true, word},
		{dataPoint("\xa6\x0e"), "refrigerant_condensation_temperature", "°C", "tempv", "Hypothesis", "diagnostic flow or condensation temperature unresolved", false, d2c()},
		{dataPoint("\xac\x08"), "electronic_expansion_valve_outlet_temperature", "°C", "tempv", "Hypothesis", "expansion valve outlet or environment-circuit heat-exchanger inlet unresolved", false, d2c()},
		{dataPoint("\xa9\x0e"), "refrigerant_superheat", "K", "tempv", "Hypothesis", "equivalence to register 8D00 unresolved", false, d2c()},
	}
}

func RefrigerantReads(class string, source, target byte) []protocol.Frame {
	var reads []protocol.Frame
	for _, row := range B509Rows() {
		if row.Scheduled && row.Selector.Class == class {
			reads = append(reads, protocol.Frame{Source: source, Target: target, Primary: 0xb5, Secondary: 0x09, Data: []byte(row.Selector.Body), FrameType: protocol.FrameTypeInitiatorTarget})
		}
	}
	return reads
}

func B509Table(policy semreg.PolicyID) roweval.Table[B509Selector] {
	selector := dataPoint("\xa7\x0e")
	table := roweval.Table[B509Selector]{}
	for _, row := range B509Rows() {
		if row.Layout.Width == 0 {
			continue
		}
		native := roweval.NativeRow[B509Selector]{ID: row.Name, Unit: row.Unit, At: row.Selector, Wire: row.Layout}
		if row.Layout.Codec == "signed" {
			native.Decode.Numeric = &roweval.Affine{Num: 1, Den: 16}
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
