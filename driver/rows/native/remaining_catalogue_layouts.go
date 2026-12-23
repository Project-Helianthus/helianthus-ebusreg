package native

import "slices"

// The service pages of helianthus-docs-ebus state these candidate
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
	// replyFloat is a little-endian IEEE 754 binary32 number.
	replyFloat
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

// restAt takes every byte from a position. No reading of them is established.
func restAt(name string, position int) replyLayout {
	return opaqueAt(name, position, 0)
}

func longAt(name string, position int) replyLayout {
	return replyLayout{name: name, position: position, width: 4}
}

func floatAt(name string, position int) replyLayout {
	return replyLayout{name: name, position: position, width: 4, codec: replyFloat}
}

func (l replyLayout) orAbsent() replyLayout {
	l.optional = true
	return l
}

func (l replyLayout) named(labels map[uint64]string, other string) replyLayout {
	l.labels, l.other = labels, other
	return l
}

func feedbackAt(position int, other string) replyLayout {
	return byteAt("feedback", position).named(replyFeedback, other)
}

// replyFeedbackOnly is a reply whose one stated byte is a feedback.
var replyFeedbackOnly = []replyLayout{feedbackAt(3, "rejected")}

var replyEventTimes = []replyLayout{byteAt("parameter_config", 3), byteAt("value1", 4), byteAt("value2", 5),
	byteAt("value3", 6), byteAt("value4", 7), byteAt("value5", 8), byteAt("value6", 9), byteAt("value7", 10)}

var replyRegisterHeader = []replyLayout{byteAt("flags", 3), byteAt("group", 4), wordAt("register", 5),
	restAt("value", 7).orAbsent()}

var replyDescriptionHeader = []replyLayout{byteAt("system_type", 3), wordAt("address", 4)}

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
	// Operation 02 of B503 replies with one byte in the category form.
	0x03: {0x02: {byteAt("reply_byte", 3)}},
	0x07: {
		0x02: {sixteenthAt("collector1_temperature", 3), sixteenthAt("collector2_temperature", 5), byteAt("collector_pump1_duty", 7).in("%"),
			byteAt("collector_pump2_duty", 8).in("%"), sixteenthAt("yield_sensor_temperature", 9)},
		0x03: {byteAt("desired_boiler1_flow_temperature", 3).in("°C"), byteAt("desired_boiler2_flow_temperature", 4).in("°C"), bitsAt("dhw_demand", 5, 0, 1),
			byteAt("desired_boiler_temperature_from_solar", 6).in("°C"), halfAt("storage_temperature1", 7), halfAt("storage_temperature2", 8),
			halfAt("storage_temperature3", 9), halfAt("storage_temperature4", 10)},
		0x04: {byteAt("dhw_loading", 3).named(map[uint64]string{0: "not-active", 1: "active"}, "")},
		0x05: {bitsAt("heating_supported", 3, 0, 1), bitsAt("cooling_supported", 3, 1, 1), bitsAt("modulating", 4, 0, 1),
			bitsAt("variable_efficiency", 4, 1, 1), byteAt("primary_energy_type", 5)},
		// The scaling of the capacity output is unresolved.
		0x06: {byteAt("climate_mode", 3), byteAt("primary_energy_cost", 4), sixteenthAt("flow_temperature", 5), byteAt("efficiency", 7).times(0.1).in("kW"),
			byteAt("capacity_output", 8), byteAt("energy_cost_limit", 9), byteAt("capacity_at_cost_limit", 10).times(0.1).in("kW"),
			byteAt("maximum_capacity", 11).times(0.1).in("kW")},
		0x07: {byteAt("asc_status", 3)},
		0x08: {wordAt("efficiency", 3).in("%")},
		0x09: {wordAt("coefficient_of_performance", 3).in("%")},
		0x0a: {halfAt("maximum_heating_flow_setpoint", 3), halfAt("maximum_dhw_setpoint", 4), bitsAt("cooling_available", 5, 0, 1),
			bitsAt("heating_available", 5, 1, 1), bitsAt("noise_reduction_supported", 5, 2, 1)},
		0x0b: {bitsAt("system_flow_present", 3, 0, 1)},
	},
	0x08: {0x0a: {feedbackAt(3, "not-accepted")}, 0x0b: {feedbackAt(3, "not-accepted")}},
	0x09: {
		0x04: {opaqueAt("serial", 3, 22)},
		0x18: {opaqueAt("sensor_error_blocks", 3, 4), bitsAt("temperature_error", 7, 0, 1), opaqueAt("temperature_error_blocks", 8, 2)},
		0x24: {byteAt("leading", 3), opaqueAt("serial_characters", 4, 8)},
		0x25: {opaqueAt("serial_characters", 3, 9)},
		0x26: {opaqueAt("serial_characters", 3, 9)},
		0x27: {opaqueAt("serial_characters", 3, 2), opaqueAt("filler", 5, 7)},
		0x28: {opaqueAt("identity_byte", 3, 1), byteAt("product_number", 4), opaqueAt("version", 5, 2), wordAt("product_number_word", 7).orAbsent(),
			byteAt("build", 9).orAbsent(), opaqueAt("identity_string", 10, 5).orAbsent()},
		0x29: {wordAt("address", 3), restAt("value", 5)},
		0x54: {byteAt("bus_address", 3), byteAt("feedback_flags", 4), wordAt("address", 5), restAt("value", 7).orAbsent()},
	},
	// Both B513 operation 04 readings start with the address.
	0x13: {0x04: {wordAt("address", 3)}},
	0x14: {0x05: {byteAt("register", 3), byteAt("feedback_flags", 4), opaqueAt("value", 5, 2)}},
	0x1a: {0x04: {byteAt("sequence", 3)}},
	0x1b: {
		0x06: {byteAt("raw_a", 3), byteAt("raw_b", 4), byteAt("raw_c", 5)},
		0x07: replyFeedbackOnly, 0x09: replyFeedbackOnly, 0x0a: replyFeedbackOnly, 0x0d: replyFeedbackOnly, 0x0e: replyFeedbackOnly,
		0x08: {byteAt("block_feedback", 3).named(map[uint64]string{0: "rejected", 0x33: "block-unavailable", 0x55: "accepted", 0xaa: "protected"}, "")},
		0x0c: {byteAt("state", 3).named(map[uint64]string{0: "hardware-init", 1: "wait-programming-request", 2: "check-application-crc", 3: "preparation", 4: "active", 5: "application-running"}, "")},
	},
	0x20: {
		0x01: {byteAt("status", 3)},
		0x05: {byteAt("status", 3), byteAt("version", 4), byteAt("maximum_block_length", 5), byteAt("maximum_variable_count", 6),
			byteAt("current_variable_count", 7), byteAt("maximum_block_count", 8), byteAt("current_block_count", 9), byteAt("error_code", 10)},
		0x07: {longAt("reserved_identifier", 3), wordAt("reserved_offset", 7), restAt("data", 9).orAbsent()},
	},
	0x16: {
		0x03: {opaqueAt("network_id", 3, 2), byteAt("channel", 5)},
		0x0f: {feedbackAt(3, "rejected"), opaqueAt("time_and_date", 4, 7)},
		0x11: {byteAt("version", 3), byteAt("build", 4), byteAt("total_energies", 5), byteAt("days", 6), byteAt("daily_energies", 7),
			byteAt("months", 8), byteAt("monthly_energies", 9), byteAt("years", 10), byteAt("yearly_energies", 11)},
		0x12: replyFlags(3, "request_not_supported", "energy_type_not_available", "operation_mode_not_available"),
		// The type and scale of the second word are not established.
		0x14: {byteAt("status", 3), floatAt("power", 4).in("W"), opaqueAt("second_word", 8, 4).orAbsent()},
		0x19: replyFeedbackOnly,
		0x1a: {longAt("yield", 3).in("kWh")},
	},
	// The operation is the first request byte. An event reply echoes no selector.
	0x24: {
		0x00: {floatAt("value", 3)},
		0x01: replyDescriptionHeader,
		0x03: {byteAt("parameter_config", 3), timeAt("start1", 4, replyTime10), timeAt("stop1", 5, replyTime10), timeAt("start2", 6, replyTime10),
			timeAt("stop2", 7, replyTime10), timeAt("start3", 8, replyTime10), timeAt("stop3", 9, replyTime10)},
		0x04: {byteAt("feedback", 3).named(map[uint64]string{0: "success"}, "failure")},
		0x07: append(slices.Clone(replyDescriptionHeader), restAt("data", 6).orAbsent()),
		0x08: {byteAt("zone_binding", 3), byteAt("special_function_status", 4), byteAt("heating_mode", 5), byteAt("cooling_mode", 6),
			byteAt("status_info", 7), byteAt("frost_protection", 8), byteAt("heating_temperature", 9), byteAt("cooling_temperature", 10)},
		0x09: replyEventTimes, 0x0b: replyEventTimes,
	},
	0x25: {
		0x00: {byteAt("layer", 3), wordAt("radio_domain", 4), byteAt("sender_role", 7), byteAt("receiver_role", 8), byteAt("request_id", 9)},
		0x01: {restAt("data", 3)},
		0x02: {restAt("data", 3)},
	},
	// The meaning of the operation 03 byte is not established.
	0x31: {0x01: {feedbackAt(3, "not-accepted")}, 0x03: {opaqueAt("uninterpreted", 3, 1)}},
	// B555 replies carry no service prefix: position 0 is the status byte.
	0x55: {
		0x00: {byteAt("flags", 0)},
		0xa3: {byteAt("status", 0).named(map[uint64]string{0: "available", 3: "unavailable"}, ""), byteAt("maximum_slots", 1),
			byteAt("time_resolution", 2).in("min"), byteAt("setpoint_step", 3), byteAt("setpoint_unit", 4), byteAt("setpoint_count", 5),
			byteAt("minimum_temperature", 6).in("°C"), byteAt("maximum_temperature", 7).in("°C"), byteAt("time_program_mode", 8)},
		0xa6: {byteAt("status", 0).named(map[uint64]string{0: "accepted", 1: "illegal-request", 2: "write-response-unknown",
			3: "not-supported", 4: "preceding-slot-empty", 5: "slots-not-ascending", 6: "validation-failure", 7: "different-initiator"}, "unknown-failure")},
	},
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
		0x0f: {byteAt("zone_binding", 3), byteAt("special_function", 4), byteAt("heating_mode", 5), byteAt("status_flags", 6),
			halfAt("wish_temperature", 7), byteAt("quick_veto_hour", 8), byteAt("quick_veto_minute", 9), byteAt("event_end_hour", 10),
			byteAt("event_end_minute", 11)},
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
