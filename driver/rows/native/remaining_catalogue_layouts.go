package native

import "slices"

// The B504, B506 and B511 service pages of helianthus-docs-ebus state these candidate
// reply layouts. The names are descriptive and are not canonical names. A
// superseded row, an unused bit run and the unpositioned meanings are left out.

// replyCodec says how the bytes of a field are read.
type replyCodec byte

// The zero value reads an unsigned little-endian number.
const (
	// replyOpaque keeps the bytes: no reading of them is established.
	replyOpaque replyCodec = iota + 1
	replyBCD
	replyTime10
	replyTime30
	// replyOutside is a signed temperature that reserves raw 8000.
	replyOutside
	replySigned
	// replyExternal is a half-degree sensor that reserves raw FF for an error.
	replyExternal
	// replyOptionalHalf is a half-degree temperature whose raw FF is no value.
	replyOptionalHalf
)

func byteAt(name string, position int) replyLayout {
	return replyLayout{name: name, position: position, width: 1}
}

func wordAt(name string, position int) replyLayout {
	return replyLayout{name: name, position: position, width: 2}
}

func opaqueAt(name string, position, width int) replyLayout {
	return replyLayout{name: name, position: position, width: width, codec: replyOpaque}
}

func bcdAt(name string, position int) replyLayout {
	return replyLayout{name: name, position: position, width: 1, codec: replyBCD}
}

func timeAt(name string, position int, codec replyCodec) replyLayout {
	return replyLayout{name: name, position: position, width: 1, codec: codec}
}

func bitsAt(name string, position, bit, bits int) replyLayout {
	return replyLayout{name: name, position: position, width: 1, bit: bit, bits: bits}
}

func (l replyLayout) in(unit string) replyLayout {
	l.unit = unit
	return l
}

// times scales the raw number.
func (l replyLayout) times(factor float64) replyLayout {
	l.factor = factor
	return l
}

func (l replyLayout) signed() replyLayout {
	l.codec = replySigned
	return l
}

// halfAt is an unsigned byte in half degrees.
func halfAt(name string, position int) replyLayout {
	return byteAt(name, position).times(0.5).in("°C")
}

// replyFlags names consecutive bits of one byte, from bit 0.
func replyFlags(position int, names ...string) []replyLayout {
	layouts := make([]replyLayout, len(names))
	for bit, name := range names {
		layouts[bit] = bitsAt(name, position, bit, 1)
	}
	return layouts
}

// optionalHalfAt is halfAt for a byte that the observed replies send as FF when
// there is no value.
func optionalHalfAt(name string, position int) replyLayout {
	layout := halfAt(name, position)
	layout.codec = replyOptionalHalf
	return layout
}

// replyCompressorData is the candidate class 01 reply of B511. The observed
// replies give no temperature for outdoor raw 8000 or for FF in the return, DHW
// and tank bytes.
var replyCompressorData = slices.Concat(
	[]replyLayout{halfAt("flow_temperature", 3), optionalHalfAt("return_temperature", 4),
		{name: "outdoor_temperature", position: 5, width: 2, codec: replyOutside, factor: 1.0 / 256, unit: "°C"},
		optionalHalfAt("dhw_temperature", 7), optionalHalfAt("tank_temperature", 8)},
	replyFlags(9, "flame_heating", "flame_dhw_tapping", "flame_tank_loading", "chimney_sweep_test",
		"solar_pump_running", "flame_warm_start", "dhw_active", "cooling_test_mode"),
	replyFlags(10, "boiler_error", "maintenance_status", "legionella_protection", "resettable_error",
		"refill_heating_water", "remote_reset_screen_enabled"),
	[]replyLayout{{name: "external_sensor_temperature", position: 11, width: 1, codec: replyExternal, factor: 0.5, unit: "°C"}},
)

// sixteenthAt and fineAt are signed words in 1/16 and 1/256 degrees.
func sixteenthAt(name string, position int) replyLayout {
	return wordAt(name, position).signed().times(1.0 / 16).in("°C")
}

func fineAt(name string, position int) replyLayout {
	return wordAt(name, position).signed().times(1.0 / 256).in("°C")
}

// sixteenths is a run of consecutive signed words in 1/16 degrees from position 3.
func sixteenths(names ...string) []replyLayout {
	layouts := make([]replyLayout, len(names))
	for i, name := range names {
		layouts[i] = sixteenthAt(name, 3+2*i)
	}
	return layouts
}

// replyLegacyDateTime is the 8-byte date and time form of B504 operation 00. It
// has no second and no weekday.
var replyLegacyDateTime = []replyLayout{
	byteAt("clock_state", 3), bcdAt("hour", 4), bcdAt("minute", 5), bcdAt("day", 6), bcdAt("month", 7), bcdAt("year", 8),
	{name: "outside_temperature", position: 9, width: 2, codec: replyOutside, factor: 1.0 / 256, unit: "°C"},
}

var replyProgramPeriod = []replyLayout{
	timeAt("start1", 3, replyTime10), timeAt("stop1", 4, replyTime10),
	timeAt("start2", 5, replyTime10), timeAt("stop2", 6, replyTime10),
	timeAt("start3", 7, replyTime10), timeAt("stop3", 8, replyTime10),
	byteAt("mode", 9),
}

// replyOperationLayouts holds the layouts by secondary and operation. The B504
// operations 02 to 08 are the weekday blocks of the program-period form.
var replyOperationLayouts = map[byte]map[byte][]replyLayout{
	0x04: {
		0x00: {byteAt("clock_state", 3), bcdAt("second", 4), bcdAt("minute", 5), bcdAt("hour", 6), bcdAt("day", 7), bcdAt("month", 8), bcdAt("weekday", 9), bcdAt("year", 10),
			{name: "outside_temperature", position: 11, width: 2, codec: replyOutside, factor: 1.0 / 256, unit: "°C"}},
		0x01: {byteAt("desired_temperature", 3).in("°C"), byteAt("operating_mode", 4), byteAt("floor_drying_day", 5).in("d"), byteAt("floor_drying_temperature", 6).in("°C"),
			byteAt("teleswitch_operating_mode", 7), bitsAt("circuit_type", 8, 0, 7), bitsAt("circuit_configured", 8, 7, 1), timeAt("energy_save_time", 9, replyTime30),
			byteAt("circuit_state", 10), byteAt("teleswitch_port", 11)},
		0x02: replyProgramPeriod, 0x03: replyProgramPeriod, 0x04: replyProgramPeriod, 0x05: replyProgramPeriod,
		0x06: replyProgramPeriod, 0x07: replyProgramPeriod, 0x08: replyProgramPeriod,
		0x09: {byteAt("desired_day_temperature", 3).in("°C"), byteAt("desired_night_temperature", 4).in("°C"), wordAt("heating_curve", 5).times(0.01),
			bitsAt("circuit_type", 7, 0, 7), bitsAt("circuit_configured", 7, 7, 1), byteAt("outside_switch_off_temperature", 8).in("°C"), byteAt("pump_disable_time", 9).in("min"),
			byteAt("minimum_flow_temperature", 10).in("°C"), byteAt("maximum_flow_temperature", 11).in("°C"), byteAt("preheating_time", 12).in("h"), byteAt("preheating_time2", 13).times(5).in("min")},
		0x0a: {sixteenthAt("actual_temperature", 3), byteAt("mixer_state", 5), byteAt("pump", 6), byteAt("circulation_pump", 7), byteAt("desired_flow_temperature", 8).in("°C")},
		0x0b: {byteAt("reload_delay", 3).in("min"), byteAt("pump_overrun", 4).in("min"), bitsAt("legionella_protection_enabled", 5, 0, 1), bitsAt("parallel_filling_enabled", 6, 0, 1)},
		0x0c: {byteAt("maximum_pre_cut_off", 3).in("min"), byteAt("frost_protection_delay", 4).in("h"), byteAt("temperature_excess", 5).in("K")},
		0x0d: {byteAt("desired_flow_temperature", 3).in("°C"), byteAt("dhw_request", 4), fineAt("temperature", 5), byteAt("desired_temperature", 7).in("°C")},
		0x0e: {bitsAt("circuit_type", 3, 0, 7), bitsAt("circuit_configured", 3, 7, 1), byteAt("operating_mode", 4),
			bitsAt("teleswitch", 5, 0, 1), bitsAt("pump_active", 5, 1, 1), bitsAt("dhw_circulation_pump", 5, 2, 1), bitsAt("dhw_request_only", 5, 3, 1), bitsAt("dhw_loading_enabled", 5, 4, 1),
			byteAt("circuit_state", 6), byteAt("circuit_substate", 7), halfAt("desired_temperature", 8), halfAt("desired_flow_temperature", 9), fineAt("temperature", 10),
			opaqueAt("circuit_dependent_value", 12, 1)},
		0x0f: append(sixteenths("storage_sensor1", "storage_sensor2", "storage_sensor3", "storage_sensor4"),
			bitsAt("relay1", 11, 0, 1), bitsAt("relay2", 11, 1, 1), bitsAt("relay3", 11, 2, 1), bitsAt("relay4", 11, 3, 1),
			bitsAt("legionella_pump", 11, 4, 1), bitsAt("electric_cartridge", 11, 5, 1), bitsAt("circulation_pump", 11, 6, 1), byteAt("solar_status", 12)),
		0x10: sixteenths("storage_sensor1", "storage_sensor2", "storage_sensor3", "storage_sensor4", "return_sensor"),
		0x11: {byteAt("storage1_maximum_temperature", 3).in("°C"), byteAt("storage1_switch_on_difference", 4).in("K"), byteAt("storage1_cut_off_difference", 5).in("K"),
			byteAt("storage2_maximum_temperature", 6).in("°C"), byteAt("storage2_switch_on_difference", 7).in("K"), byteAt("storage2_cut_off_difference", 8).in("K"),
			byteAt("storage3_maximum_temperature", 9).in("°C"), byteAt("storage3_switch_on_difference", 10).in("K"), byteAt("storage3_cut_off_difference", 11).in("K"),
			bitsAt("not_connected", 12, 0, 2), bitsAt("priority_storage1", 12, 2, 2), bitsAt("priority_storage2", 12, 4, 2), bitsAt("priority_storage3", 12, 6, 2)},
		0x12: {sixteenthAt("collector1_temperature", 3), bitsAt("collector1_pump", 5, 0, 1), wordAt("pump1_operating_time", 6).in("h"),
			sixteenthAt("collector2_temperature", 8), bitsAt("collector2_pump", 10, 0, 1), wordAt("pump2_operating_time", 11).in("h")},
		0x13: {wordAt("collector_yield", 3).in("kWh"), byteAt("unlabelled_5", 5), opaqueAt("flow_rate", 6, 2), byteAt("unlabelled_8", 8),
			byteAt("duty_cycle_control", 9), byteAt("mains_output_type", 10), byteAt("hydraulic_plan", 11)},
		0x14: {wordAt("yield1", 3), wordAt("yield2", 5), wordAt("yield_a", 7), wordAt("yield_b", 9)},
		0x15: {byteAt("setpoint_detection_time", 3).in("h")},
		0x17: {byteAt("dhw_status", 3)},
		0x18: {byteAt("desired_flow_temperature", 3).in("°C"), byteAt("desired_flow_temperature_unsuppressed", 4).in("°C"), byteAt("dhw_request", 5), fineAt("temperature", 6), byteAt("desired_temperature", 8).in("°C")},
		0x19: {byteAt("weekday", 3), halfAt("comfort_temperature1", 4), halfAt("comfort_temperature2", 5), halfAt("comfort_temperature3", 6)},
		0x20: {halfAt("flow_setpoint", 3), halfAt("flow_temperature", 4), halfAt("room_setpoint", 5), halfAt("room_temperature", 6), sixteenthAt("flow_temperature_offset", 7), sixteenthAt("room_temperature_offset", 9)},
		0x21: {byteAt("maximum_solar_temperature", 3).in("°C"), byteAt("protection_temperature", 4).in("°C"), byteAt("state", 5), byteAt("solar_tank_state", 6).in("%"), byteAt("current_solar_yield", 7).in("%")},
		0x22: {byteAt("hour", 3).in("h"), byteAt("minute", 4).in("min"), byteAt("protection_day", 5)},
		0x23: {byteAt("tank_loading_offset", 3).in("K")},
		0x24: {byteAt("summer_mode_offset", 3).in("K")},
		0x25: {byteAt("switch_on_difference", 3).in("K"), byteAt("cut_off_difference", 4).in("K")},
		0x26: {byteAt("operating_mode", 3), bitsAt("quick_veto_active", 4, 0, 1), bitsAt("auto_on_active", 4, 1, 1), bitsAt("auto_off_active", 4, 2, 1),
			byteAt("status_info", 5), halfAt("current_setpoint", 6), bitsAt("setpoint_adjustable", 7, 0, 1), sixteenthAt("corrected_room_temperature", 8)},
		0x27: {byteAt("status_operating_mode", 3), bitsAt("no_symbol", 4, 0, 1), bitsAt("ice_symbol", 4, 1, 1), bitsAt("ice_symbol_flashing", 4, 2, 1), bitsAt("heat_pump_error", 4, 3, 1),
			halfAt("day_setpoint", 5), halfAt("night_setpoint", 6)},
		0x28: {opaqueAt("solar_yield", 3, 3)},
		0x29: {bitsAt("heating_supported", 3, 0, 1), bitsAt("cooling_supported", 3, 1, 1), bitsAt("parallel_loading_supported", 3, 2, 1), bitsAt("dhw_supported", 3, 3, 1)},
		0x2a: {byteAt("preheating_time", 3).times(5).in("min")},
		0x2b: {byteAt("solar_circuit1_minimum_temperature", 3).in("°C"), byteAt("solid_fuel_boiler_minimum_temperature", 4).in("°C")},
		0x2c: {byteAt("solar_frost_protection", 3).signed().times(1).in("°C")},
		0x2d: {byteAt("desired_capacity", 3).times(0.1).in("kW"), byteAt("desired_mode", 4), halfAt("desired_temperature", 5), sixteenthAt("room_temperature", 6)},
		0x2e: {halfAt("desired_day_temperature", 3), sixteenthAt("room_temperature", 4), byteAt("operating_mode", 6), byteAt("selected_climate_mode", 7), byteAt("desired_climate_mode", 8),
			timeAt("energy_save_time", 9, replyTime30), byteAt("circuit_state", 10)},
		0x2f: {halfAt("night_cooling_setpoint", 3), halfAt("night_heating_setpoint", 4), halfAt("vacation_cooling_setpoint", 5), halfAt("vacation_heating_setpoint", 6)},
		0x30: {fineAt("condensing_temperature", 3), fineAt("subcooling_temperature", 5), fineAt("evaporating_temperature", 7), byteAt("desired_capacity", 9).times(0.1).in("kW")},
		0x31: {byteAt("cooling_request", 3), byteAt("desired_working_mode", 4)},
		0x32: {halfAt("desired_room_day_setpoint", 3), byteAt("outside_shutdown_offset", 4).times(0.5).in("K"), byteAt("cooling_start_offset", 5).times(0.5).in("K"),
			byteAt("cooling_operating_mode", 6), byteAt("circuit_state", 7), byteAt("cooling_message", 8), fineAt("outdoor_average_temperature", 9),
			byteAt("heat_sink_supported", 11), byteAt("system_supported", 12)},
		0x33: {fineAt("outdoor_average_temperature", 3)},
		0x34: {byteAt("pending", 3), byteAt("solar_tank1_maximum_reached", 4), byteAt("solar_tank2_maximum_reached", 5)},
		0x35: {byteAt("extended_solar_logging", 3)},
		0x36: {byteAt("preheating_time2", 3).times(5).in("min")},
		0x37: {bitsAt("dhw_request", 3, 0, 1), bitsAt("heating_request", 3, 1, 1), bitsAt("cooling_request", 3, 2, 1), byteAt("desired_flow_temperature", 4).in("°C")},
	},
	// Class 02 has a competing reading, which typedViews returns beside these.
	0x11: {
		0x01: replyCompressorData,
		0x02: {byteAt("status_info", 3), halfAt("ch_setpoint_lower_limit", 4), halfAt("ch_setpoint_upper_limit", 5),
			halfAt("dhw_setpoint_lower_limit", 6), halfAt("dhw_setpoint_upper_limit", 7), halfAt("dhw_setpoint", 8)},
	},
	0x06: {
		0x04: sixteenths("vf1", "vf2", "rf", "sp1", "sp2"),
		0x05: sixteenths("sp3", "sp4", "kol1", "kol2", "yield_sensor"),
		0x06: {bitsAt("circulation_pump_input", 3, 0, 1), bitsAt("teleswitch_input", 4, 0, 1), sixteenthAt("outside_temperature", 5), sixteenthAt("vf3", 7), sixteenthAt("kf", 9)},
		0x07: append(sixteenths("outside_temperature", "vfb", "vfa", "t4"), byteAt("anode_state", 11)),
		0x08: {byteAt("check_type", 3), opaqueAt("check", 4, 2)},
		0x0a: sixteenths("compressor_ptc", "mixed_flow_temperature", "mixed_return_temperature", "flow_temperature", "return_temperature"),
		// The unit of several quantities of 0B and 0C is unresolved.
		0x0b: {wordAt("brine_pressure", 3), sixteenthAt("free_power", 5).in(""), sixteenthAt("dhw_temperature", 7), sixteenthAt("outside_temperature", 9), sixteenthAt("pressure_switch", 11).in("")},
		0x0c: {sixteenthAt("condenser_temperature", 3), wordAt("water_pressure", 5), wordAt("compressor_low_pressure", 7), wordAt("compressor_high_pressure", 9), sixteenthAt("humidity", 11).in("")},
		0x0d: sixteenths("cooling_temperature", "air_outlet_temperature", "evaporator_temperature", "outlet_temperature", "inlet_temperature"),
		0x0e: sixteenths("heating_return_temperature", "heating_flow_temperature", "unlabelled_7", "unlabelled_9", "unlabelled_11"),
		0x11: {byteAt("length", 3)},
		0x17: {byteAt("register_value", 3)},
		0x1c: sixteenths("discharge_temperature", "suction_temperature", "coil_temperature", "air_inlet_temperature", "pipe_temperature"),
		0x1d: {sixteenthAt("module_temperature", 3), wordAt("dc_bus_current", 5).in("mA"), wordAt("u_current", 7).in("mA"), wordAt("v_current", 9).in("mA"), wordAt("dc_bus_voltage", 11).times(0.1).in("mV")},
		0x1e: sixteenths("coil_temperature", "air_inlet_temperature", "pipe_temperature"),
		0x1f: append(sixteenths("ntc1", "ntc2", "ntc3", "ntc4"), wordAt("water_pressure", 11).times(1.0/16).in("bar")),
		0x20: {sixteenthAt("frequency_input1", 3).in("l/min"), sixteenthAt("frequency_input2", 5).in("l/min")},
	},
}
