package native

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// replyFormRow is one reply format that a Vaillant service page of
// helianthus-docs-ebus states.
type replyFormRow struct {
	service, operation string
	form               string // the reply form on the page
	reply              string // a synthetic or recorded reply in that form
	subselector        int    // -1 when the request has none
	// want lists the decoded members, as path or path=value.
	want []string
	// reason is the reason the reply answers. A form without a member to check
	// needs one.
	reason string
}

func form(service, operation, page, reply string, want ...string) replyFormRow {
	return replyFormRow{service: service, operation: operation, form: page, reply: reply, subselector: -1, want: want}
}

// unplaced is a form for which no page states a position.
func unplaced(service, operation, page, reply string) replyFormRow {
	row := form(service, operation, page, reply)
	row.reason = replyReasonPosition
	return row
}

func (r replyFormRow) because(reason string) replyFormRow {
	r.reason = reason
	return r
}

func (r replyFormRow) selecting(subselector byte) replyFormRow {
	r.subselector = int(subselector)
	return r
}

// replyForms is the table of the documented reply forms. Write replies that
// carry no data byte have no row.
var replyForms = []replyFormRow{
	form("B501", "-", "legacy positive status", "b50100", "identity.field=\"status\""),
	form("B502", "-", "legacy return data", "b50200", "identity.field=\"data\""),

	form("B503", "00", "category form, five code slots", "b503001901ffffffffffffffff", "codes.0=281").selecting(1),
	form("B503", "00", "repeated code list", "b50300190100 02", "list_codes.1=512").selecting(1),
	form("B503", "00 03", "HMU live monitor status and function", "b503000105", "live_monitor.status=1", "live_monitor.function=5").selecting(3),
	form("B503", "01", "history entry, 8-byte body", "b50301013412010125 1901", "fields.marker").selecting(1),
	form("B503", "02", "1-byte body", "b5030201", "fields.reply_byte.number=1"),
	form("B503", "03", "reply not established", "b5030300", "views.0.view=\"reset-acceptance\"").because(replyReasonPosition),
	unplaced("B503", "04", "reply not established", "b5030400"),
	unplaced("B503", "05", "reply not established", "b5030500"),
	form("B503", "06", "reset feedback", "b5030600", "feedback=0"),
	form("B503", "07", "write feedback", "b5030701", "label=\"accepted\""),

	form("B504", "00", "date, time and outside temperature", "b5040001453012181204260002", "fields.outside_temperature.value=2"),
	form("B504", "00", "8-byte date and time", "b5040001301218120 40002", "fields.hour"),
	form("B504", "01", "circuit operating data", "b504012d0100000000003c00", "fields.desired_temperature.number=45"),
	form("B504", "02", "program period", "b50402000000000000 01", "fields.mode"),
	form("B504", "03", "program period", "b50403000000000000 01", "fields.mode"),
	form("B504", "04", "program period", "b50404000000000000 01", "fields.mode"),
	form("B504", "05", "program period", "b50405000000000000 01", "fields.mode"),
	form("B504", "06", "program period", "b50406000000000000 01", "fields.mode"),
	form("B504", "07", "program period", "b50407000000000000 01", "fields.mode"),
	form("B504", "08", "program period", "b50408000000000000 01", "fields.mode"),
	form("B504", "09", "heating-circuit parameters", "b50409140f64000005143c010203", "fields.heating_curve"),
	form("B504", "09", "5 data bytes", "b504090102030405").because(replyReasonPosition),
	form("B504", "0a", "mixer circuit data", "b5040a9001000000 2d", "fields.actual_temperature.value=25"),
	form("B504", "0b", "DHW parameters", "b5040b0a140101", "fields.reload_delay"),
	form("B504", "0c", "pre-cut-off parameters", "b5040c0a0205", "fields.temperature_excess"),
	form("B504", "0d", "heat demand", "b5040d2d0100192d", "fields.temperature"),
	form("B504", "0d", "1 data byte", "b5040d01").because(replyReasonPosition),
	form("B504", "0e", "circuit state", "b5040e01010000000000001900", "fields.temperature"),
	form("B504", "0f", "solar storage data", "b5040f90019001900190010003", "fields.storage_sensor1"),
	form("B504", "10", "solar sensors", "b504109001900190019001 9001", "fields.return_sensor"),
	form("B504", "11", "solar storage limits", "b50411500a05500a05500a05e4", "fields.priority_storage3"),
	form("B504", "12", "collector data", "b5041290010164009001016400", "fields.pump2_operating_time"),
	form("B504", "13", "solar yield data", "b50413010005010200050101", "fields.hydraulic_plan"),
	form("B504", "14", "yield counters", "b504140100020003000400", "fields.yield_b.number=4"),
	form("B504", "15", "detection time", "b5041505", "fields.setpoint_detection_time"),
	form("B504", "16", "corrected outside temperature, competing scales", "b504160019", "views.0.result", "views.1.result"),
	form("B504", "17", "DHW status", "b5041701", "fields.dhw_status"),
	form("B504", "18", "DHW demand", "b504182d2d0100192d", "fields.temperature"),
	form("B504", "19", "comfort setpoints", "b5041901282a2c", "fields.comfort_temperature3"),
	form("B504", "20", "room and flow setpoints", "b50420282a2c2e90019001", "fields.room_temperature_offset", "views.0.result"),
	form("B504", "21", "solar protection", "b504215a5f013c0a", "fields.current_solar_yield", "views.0.result"),
	form("B504", "22", "protection time", "b504220c1e01", "fields.protection_day"),
	form("B504", "23", "tank loading offset", "b5042305", "fields.tank_loading_offset"),
	form("B504", "24", "summer offset", "b5042405", "fields.summer_mode_offset"),
	form("B504", "25", "switching differences", "b504250a05", "fields.cut_off_difference"),
	form("B504", "26", "zone state", "b504260101012c019001", "fields.corrected_room_temperature", "views.0.result"),
	form("B504", "27", "display status", "b50427010228 2a", "fields.night_setpoint"),
	form("B504", "28", "solar yield", "b50428010203", "fields.solar_yield"),
	form("B504", "29", "supported functions", "b504290f", "fields.dhw_supported"),
	form("B504", "2a", "preheating time", "b5042a06", "fields.preheating_time.value=30"),
	form("B504", "2b", "minimum temperatures", "b5042b1e28", "fields.solid_fuel_boiler_minimum_temperature"),
	form("B504", "2c", "frost protection", "b5042cf6", "fields.solar_frost_protection.value=-10"),
	form("B504", "2d", "capacity and room", "b5042d0a01289001", "fields.room_temperature"),
	form("B504", "2e", "climate mode", "b5042e28900101010124 01", "fields.circuit_state"),
	form("B504", "2f", "setback setpoints", "b5042f28282828", "fields.vacation_heating_setpoint"),
	form("B504", "30", "refrigerant temperatures", "b504300019001900190a", "fields.desired_capacity"),
	form("B504", "31", "cooling request", "b504310103", "fields.desired_working_mode"),
	form("B504", "32", "cooling parameters", "b5043228020201010100190101", "fields.system_supported"),
	form("B504", "33", "average outdoor temperature", "b504330019", "fields.outdoor_average_temperature.value=25"),
	form("B504", "34", "solar flags", "b50434010000", "fields.solar_tank2_maximum_reached"),
	form("B504", "35", "solar logging", "b5043501", "fields.extended_solar_logging"),
	form("B504", "36", "preheating time 2", "b5043606", "fields.preheating_time2.value=30"),
	form("B504", "37", "demand flags", "b50437072d", "fields.desired_flow_temperature"),

	form("B505", "30", "feedback", "b5053001", "fields.feedback.label=\"accepted\""),
	form("B505", "31", "feedback", "b5053101", "fields.feedback"),
	form("B505", "5d", "feedback", "b5055d01", "fields.feedback"),
	form("B505", "5e", "feedback", "b5055e01", "fields.feedback"),
	form("B505", "5f", "feedback", "b5055f01", "fields.feedback"),
	form("B505", "60", "feedback", "b5056001", "fields.feedback"),
	form("B505", "61", "error flag", "b5056101", "fields.cascade_error.label=\"on\""),

	form("B506", "04", "sensor values", "b506049001900190019001 9001", "fields.sp2"),
	form("B506", "05", "sensor values", "b506059001900190019001 9001", "fields.yield_sensor"),
	form("B506", "06", "inputs and sensors", "b506060101900190019001", "fields.kf"),
	form("B506", "07", "sensor values", "b506079001900190019001 01", "fields.anode_state"),
	form("B506", "08", "check result", "b50608010203", "fields.check"),
	form("B506", "0a", "sensor values", "b5060a9001900190019001 9001", "fields.return_temperature"),
	form("B506", "0b", "sensor values", "b5060b9001900190019001 9001", "fields.pressure_switch"),
	form("B506", "0c", "sensor values", "b5060c9001900190019001 9001", "fields.humidity"),
	form("B506", "0d", "sensor values", "b5060d9001900190019001 9001", "fields.inlet_temperature"),
	form("B506", "0e", "sensor values", "b5060e9001900190019001 9001", "fields.unlabelled_11"),
	form("B506", "11", "parameter length", "b5061101", "fields.length").selecting(0),
	form("B506", "17", "register value", "b5061701", "fields.register_value"),
	form("B506", "19", "teach-in status", "b5061900", "fields.teach_in_status"),
	form("B506", "1a", "connection", "b5061ab5", "fields.connection.label=\"ok\""),
	form("B506", "1b", "detection and RSSI", "b5061b0140", "fields.rssi"),
	form("B506", "1c", "sensor values", "b5061c9001900190019001 9001", "fields.pipe_temperature"),
	form("B506", "1d", "inverter values", "b5061d9001 0100 0200 0300 0400", "fields.dc_bus_voltage"),
	form("B506", "1e", "sensor values", "b5061e900190019001", "fields.pipe_temperature"),
	form("B506", "1f", "NTC values and pressure", "b5061f9001900190019001 1000", "fields.water_pressure.value=1"),
	form("B506", "20", "frequency inputs", "b5062090019001", "fields.frequency_input2"),

	form("B507", "02", "solar circuit state", "b50702900190013228 9001", "fields.yield_sensor_temperature.value=25"),
	form("B507", "03", "boiler state", "b507032d32012850525456", "fields.storage_temperature4.value=43"),
	form("B507", "04", "DHW loading status", "b5070401", "fields.dhw_loading.label=\"active\""),
	form("B507", "05", "static data", "b50705030101", "fields.primary_energy_type"),
	form("B507", "06", "operational data", "b50706010a9001325064 2832", "fields.capacity_output", "views.0.result.fields.capacity.raw"),
	form("B507", "07", "ASC status", "b5070701", "fields.asc_status"),
	form("B507", "08", "efficiency", "b507086400", "fields.efficiency.number=100", "views.0.result.fields.preference.raw"),
	form("B507", "09", "coefficient of performance", "b507096400", "fields.coefficient_of_performance"),
	form("B507", "09 31", "heat-pump load", "b507090a", "percent=5").selecting(0x31),
	form("B507", "0a", "setpoint limits and availability", "b5070a5a7807", "fields.noise_reduction_supported"),
	form("B507", "0b", "system flow present", "b5070b01", "fields.system_flow_present"),

	form("B508", "0a", "feedback", "b5080a01", "fields.feedback.label=\"accepted\""),
	form("B508", "0b", "feedback", "b5080b00", "fields.feedback.label=\"not-accepted\""),

	form("B509", "04", "22-character field", "b50904"+strings.Repeat("41", 22), "fields.serial.raw"),
	unplaced("B509", "06", "feedback or prefix only", "b5090601"),
	unplaced("B509", "07", "16-bit or 32-bit value", "b509070100"),
	form("B509", "0d", "register data, three competing forms", "b5090d0d18002a", "views.0.alternative=\"data-only\"", "views.1.alternative=\"address-only\"", "views.2.result.fields.data.raw"),
	form("B509", "0d", "emulated room temperature register, temperature and status", "b5090d580100", "views.0.result.fields.data.raw"),
	unplaced("B509", "13", "Boolean", "b5091301"),
	form("B509", "18", "error blocks", "b509180102030401 0506", "fields.temperature_error_blocks"),
	form("B509", "24", "serial window", "b509240031323334353637 38", "fields.serial_characters"),
	form("B509", "25", "serial window; overview status window", "b50925313233343536373839", "fields.serial_characters", "views.0.alternative=\"status-window\"", "views.0.result.fields.status.number=49"),
	form("B509", "26", "serial window; overview status window", "b50926313233343536373839", "fields.serial_characters", "views.0.result.fields.serial_characters.raw"),
	form("B509", "27", "serial window", "b509274e31ffffffffffffff", "fields.serial_characters", "fields.filler", "views.0.result.fields.status.number=78"),
	form("B509", "28", "product number, NN 4 to 12", "b50928010201020300044142434445", "fields.identity_string"),
	form("B509", "29", "address and data", "b50929180 02a00", "fields.address.number=24", "fields.value.raw"),
	unplaced("B509", "32", "bounded width alternative", "b5093200"),
	unplaced("B509", "33", "five words", "b5093300"),
	unplaced("B509", "34", "response address and data", "b5093478563412aa"),
	unplaced("B509", "35", "write status", "b5093501"),
	unplaced("B509", "39", "16-bit value", "b509390100"),
	unplaced("B509", "41", "0F or F0", "b509410f"),
	unplaced("B509", "44", "one byte", "b5094401"),
	form("B509", "54", "address byte, feedback, address, data", "b509540201de0876238040", "fields.value.value=4.004328727722168"),
	form("B509", "54", "reply without value", "b5095402085b09", "fields.feedback_flags.number=8"),
	unplaced("B509", "59", "quantities", "b5095901"),

	unplaced("B50A", "00", "room action and temperature, no offset", "b50a00019001"),
	unplaced("B50C", "00", "four digits, no offset", "b50c0031323334"),
	unplaced("B50C", "01", "signed value, no offset", "b50c010100"),
	unplaced("B50C", "02", "circuit name, no offset", "b50c0241"),

	form("B50E", "00", "rule index echo", "b50e000100", "fields.rule_index"),
	form("B50E", "01", "optional index echo", "b50e01ffff", "fields.rule_index.label=\"all-cleared\""),
	form("B50E", "02", "data type and value row", "b50e0200000000000000000001aa", "fields.data_type", "fields.value_row"),
	form("B50E", "02", "uint8 with inverse byte", "b50e02000000000000000000 0901fe", "views.0.result.fields.inverse.raw"),
	form("B50E", "02", "uint32 with inverse bytes", "b50e02000000000000000000 0d01020304fefdfcfb", "views.0.result.fields.inverse.raw"),
	form("B50E", "02", "temperature with state byte", "b50e02000000000000000000 11900100", "views.0.result.fields.status.label=\"okay\""),
	form("B50E", "03", "buffer part", "b50e030000000002 00aabb", "fields.data"),
	form("B50E", "04", "feedback", "b50e0401", "fields.feedback"),
	form("B50E", "05", "versions and capacities", "b50e05010264 0000040000", "fields.buffer_size"),
	form("B50E", "06", "rule counts", "b50e06 0100 0200", "fields.active_rules"),
	form("B50E", "07", "mode and status", "b50e07e102", "fields.status.label=\"write-memory\""),

	form("B50F", "00", "temperatures and errors without offsets; overview feedback", "b50f00010000000000000000 1234", "views.0.view=\"thermal-fields\"", "views.1.result.fields.feedback"),
	form("B50F", "01", "temperatures and errors without offsets; overview feedback", "b50f01010000000000000000 1234", "views.1.result.fields.feedback"),
	form("B50F", "02", "status containers", "b50f02010203040506 0708 1234", "views.1.result.fields.status_container_1", "views.2.result.fields.feedback"),
	form("B50F", "03", "demand and integrity", "b50f03011234", "views.0.view=\"demand\"", "views.1.result.fields.feedback"),

	form("B510", "00", "feedback and capability", "b5100001 4000", "fields.heat_pump_supported.number=1"),
	form("B510", "01", "feedback", "b5100101", "fields.feedback"),
	form("B510", "02", "feedback", "b5100201", "fields.feedback"),
	form("B510", "05", "feedback", "b5100501", "fields.feedback"),

	form("B511", "00", "nine-byte and twelve-position readings", "b511009001 0f 64 30 010203 64", "views.0.result", "views.1.result", "views.2.result.fields.flow_temperature.value=25"),
	form("B511", "01", "compressor operating data", "b51101464200 80ffff0100ff", "fields.flow_temperature.value=35"),
	form("B511", "02", "setpoint limits, competing reading", "b51102010203040506", "fields.dhw_setpoint", "views.0.alternative=\"community-status02\""),
	unplaced("B511", "03", "operational data, no offsets", "b5110301"),
	unplaced("B511", "04", "zeolite data, no offsets", "b5110401"),
	unplaced("B511", "05", "data for p2, no offsets", "b5110501"),
	unplaced("B511", "06", "AI-BMU data, no offsets", "b5110601"),
	form("B511", "07", "current power and state", "b511070153 00e1082d00000000", "views.0.result", "views.1.result"),
	unplaced("B511", "08", "fresh-water station, no offsets", "b5110801"),
	unplaced("B511", "09", "solar station AI, no offsets", "b5110901"),
	unplaced("B511", "0a", "solar station BMU, no offsets", "b5110a01"),
	unplaced("B511", "0b", "recovery ventilation, no offsets", "b5110b01"),
	unplaced("B511", "0c", "standby information, no offsets", "b5110c01"),
	unplaced("B511", "0d", "shift-load storage, no offsets", "b5110d01"),
	unplaced("B511", "0e", "communication module, no offsets", "b5110e01"),
	form("B511", "0f", "appliance controller data", "b5110f010000002a0c1e0d00", "fields.wish_temperature.value=21", "fields.event_end_minute"),
	unplaced("B511", "18", "runtime and cycles, no offsets", "b5111801"),

	form("B512", "01", "six outputs", "b51201000102030405", "views.0.result.fields"),
	form("B512", "02", "valve, contact, tank, error", "b5120232019001ffff", "views.0.result.results.tank.number=25"),
	form("B512", "03", "status and raw temperature", "b51203009001", "views.0.result.results.status.number=0"),
	form("B512", "04", "acceptance, position unknown", "b5120401").because(replyReasonPosition),
	form("B512", "06", "DHW state", "b5120600645000", "positive.setpoint.value=50"),
	form("B512", "07", "power limits", "b512071020", "fields.maximum_power"),
	form("B512", "08", "setpoint and release", "b51208500001", "fields.setpoint"),
	form("B512", "09", "release", "b5120900", "fields.release"),
	unplaced("B512", "0a", "no typed body", "b5120a00"),
	form("B512", "0b", "fan readings", "b5120b0201040301 9001900190 01", "views.0.result.fields.fan1"),
	form("B512", "0c", "feedback", "b5120c01", "views.0.result.fields.feedback.label=\"accepted\""),
	form("B512", "0d", "digital and temperatures", "b5120d0190019001", "views.0.result.fields.temperature2"),
	form("B512", "0e", "temperature, humidity, air quality", "b5120e900150060100", "views.0.result.fields.humidity"),
	form("B512", "0f", "temperatures, input, pressure, backup", "b5120ffa02003a020fff", "views.0.result.fields.temperature1.number=47.625", "views.0.result.fields.pressure.number=1.5"),
	form("B512", "10", "status, phases, ADC, board", "b512100132 00"+strings.Repeat("0100", 6)+"01", "views.0.result.fields.board"),
	form("B512", "11", "status and setpoint", "b512110132", "views.0.result.fields.setpoint.number=50"),
	form("B512", "12", "LED bits", "b5121201", "views.0.result.fields.flags.raw"),
	unplaced("B512", "13", "observed reply of unknown meaning", "b5121302ff"),

	form("B513", "00", "device number and complement, no offsets", "b51300"+"3412cbed").because(replyReasonPosition),
	form("B513", "04", "address, value, minimum, maximum, default", "b513040000 2a00 0100 6400 0500", "fields.address.number=0", "views.0.result.fields.default.number=5"),
	form("B513", "04", "up to two ignored bytes after the address", "b513040000 eeee 2a00 0100 6400 0500", "views.1.alternative=\"two-ignored-bytes\"", "views.1.result.fields.value.number=42"),
	form("B513", "05", "feedback, position unknown", "b5130501").because(replyReasonPosition),
	form("B513", "06", "feedback", "b5130601", "views.0.result"),
	form("B513", "07", "appliance information", "b51307010203040506070809", "views.0.result"),

	unplaced("B514", "00", "test mode and feedback", "b514000101"),
	unplaced("B514", "01", "answer and feedback", "b514010101"),
	unplaced("B514", "02", "current function and value", "b51402010001"),
	unplaced("B514", "03", "flag bytes", "b5140301"),
	unplaced("B514", "04", "flag bytes", "b5140401"),
	form("B514", "05", "register, 00, signed value /10", "b514053f007a00", "fields.register.number=63", "fields.value.value=12.2", "fields.value.unit=\"bar\""),
	form("B514", "05", "22 FC is no value", "b514054500 22fc", "fields.value.label=\"no-value\""),
	form("B514", "05", "register without an established divisor", "b51405010032 00", "fields.value.label=\"scale-unknown\""),
	form("B514", "06", "self-test type and state, no positions", "b514060102", "views.0.result").because(replyReasonPosition),
	form("B514", "07", "data, no positions", "b5140701", "views.0.result").because(replyReasonPosition),
	form("B514", "08", "pressure and flow", "f51408011000080020000164 00", "views.0.result.fields.flow"),

	form("B515", "-", "read reply with day and channel", "b515000106121e242a3000", "fields.mode"),
	form("B515", "-", "template form", "b5152484000000000 1").because(replyReasonPosition),
	form("B515", "-", "write reply, the weekday", "b51501", "views.0.result.fields.weekday.label=\"tuesday\"").because(replyReasonShort),

	form("B516", "03", "network id and channel", "b51603010205", "fields.channel"),
	form("B516", "0f", "feedback and seven bytes", "b5160f0101020304050607", "fields.time_and_date"),
	form("B516", "10", "energy statistics", "b5161000000003038734005 45d46", "value_kwh"),
	form("B516", "11", "statistics configuration", "b51611010203040506070809", "fields.yearly_energies.number=9"),
	form("B516", "12", "clear results", "b5161205", "fields.operation_mode_not_available.number=1"),
	form("B516", "14", "status and two words", "b516140100 00004400000000", "fields.power.value=512", "views.0.result.complete_two_word=true"),
	form("B516", "18", "summary yield, competing ignored byte", "b516180210270000", "views.0.result.fields.yield", "views.1.result.fields.ignored"),
	form("B516", "19", "reset feedback", "b5161901", "fields.feedback"),
	form("B516", "1a", "month yield", "b5161a10270000", "fields.yield.number=10000"),
	unplaced("B516", "02", "solar sensor, no offsets", "b5160201"),
	unplaced("B516", "05", "RF room temperature, no offsets", "b5160501"),
	unplaced("B516", "06", "RF status page, no offsets", "b5160601"),
	unplaced("B516", "07", "RF ping, no offsets", "b5160701"),
	unplaced("B516", "08", "displayed message, no offsets", "b5160801"),
	unplaced("B516", "0a", "RF set parameter, no offsets", "b5160a01"),
	unplaced("B516", "0b", "RF set parameter, no offsets", "b5160b01"),
	unplaced("B516", "0c", "RF read parameter, no offsets", "b5160c01"),
	unplaced("B516", "0d", "RF statistic parameter, no offsets", "b5160d01"),
	unplaced("B516", "0e", "RF pool data, no offsets", "b5160e01"),

	form("B517", "-", "tunnel prefix", "b51701", "grade"),
	form("B519", "00", "CRC without a position; overview CRC at 3", "b5190055", "state=\"Unknown\"", "overview_crc.number=85"),
	form("B519", "01", "CRC without a position; overview CRC at 3", "b5190155", "overview_crc.number=85"),
	form("B519", "02", "CRC without a position; overview CRC at 3", "b5190255", "overview_crc.number=85"),
	form("B519", "04", "CRC without a position; overview CRC at 3", "b5190455", "overview_crc.number=85"),
	form("B519", "07", "CRC without a position; overview CRC at 3", "b5190755", "overview_crc.number=85"),
	form("B519", "08", "CRC without a position; overview CRC at 3", "b5190855", "overview_crc.number=85"),
	form("B519", "03", "data", "b51903aa", "fields.opaque"),

	form("B51A", "00", "acknowledgement", "b51a000101", "views.0.result"),
	form("B51A", "01", "mirror handshake", "b51a01010134120100020300", "views.0.result"),
	form("B51A", "02", "mirror get", "b51a020100aabb", "views.0.result"),
	form("B51A", "03", "mirror put", "b51a030101", "views.0.result"),
	form("B51A", "04", "sequence and register table", "b51a040107c0cfc07b3c00b01b20000000", "fields.sequence.number=1", "views.0.result.results.enable.flags"),
	form("B51A", "05", "observed register read", "b51a05ff083e9001", "views.3.alternative=\"register-read\"", "views.3.result.fields.class.label=\"temperature\"", "views.3.result.fields.value.number=400"),
	form("B51A", "05", "observed value not available", "b51a05ff01", "views.3.result.fields.status.label=\"not-available\""),
	form("B51A", "05", "register read, pressure word", "b51a05ff082c8000", "views.3.result.fields.value.value=2"),
	form("B51A", "05", "register read, utilization word", "b51a05ff0838f0ff", "views.3.result.fields.value.value=-1"),
	form("B51A", "05", "register read, COP word", "b51a054d08192300", "views.3.result.fields.value.value=3.5"),
	form("B51A", "05", "register read, signed power byte", "b51a05ff0835f6", "views.3.result.fields.value.number=-10"),
	form("B51A", "05", "register read, signed temperature word", "b51a05ff083ef0ff", "views.3.result.fields.value.number=-16"),
	form("B51A", "05", "register read, counter word", "b51a05a10828ffff", "views.3.result.fields.value.number=65535"),
	form("B51A", "05", "register read, hours, energy width", "b51a05ff082701020304", "views.3.result.fields.value.number=67305985"),
	form("B51A", "05", "register read, energy, energy width", "b51a05ff082601020304", "views.3.result.fields.value.number=67305985"),
	form("B51A", "05", "register read, flow", "b51a05ff080e01020304", "views.3.result.fields.value.raw"),
	form("B51A", "05", "diagnostic point configuration", "b51a050101", "views.2.view=\"four-byte\""),
	form("B51A", "06", "save, one or two value bytes", "b51a0601020304050607", "views.0.alternative=\"value-width-1\"", "views.1.alternative=\"value-width-2\""),

	form("B51B", "06", "three raw bytes", "b51b06010203", "fields.raw_c"),
	form("B51B", "07", "feedback", "b51b0701", "fields.feedback"),
	form("B51B", "08", "block feedback", "b51b0855", "fields.block_feedback.label=\"accepted\""),
	form("B51B", "09", "feedback", "b51b0901", "fields.feedback"),
	form("B51B", "0a", "feedback", "b51b0a01", "fields.feedback"),
	form("B51B", "0b", "CRC, left to the local catalogue", "b51b0b3412").because(replyReasonLocal),
	form("B51B", "0c", "state", "b51b0c04", "fields.state.label=\"active\""),
	form("B51B", "0d", "feedback", "b51b0d01", "fields.feedback"),
	form("B51B", "0e", "feedback", "b51b0e01", "fields.feedback"),

	form("B51C", "-", "positive prefix F5", "f501", "candidates.0.table"),
	form("B51D", "-", "positive prefix F5", "f501", "candidates.0.table"),

	form("B520", "00", "ADC and temperatures", "b52000010090019001900190010000 10003200", "views.0.result.fields.vortex"),
	form("B520", "01", "status", "b5200101", "fields.status"),
	form("B520", "02", "positive or negative", "b520020102", "views.0.result.fields.status", "views.1.result.fields.error"),
	form("B520", "03", "block data or error", "b520030102aabb", "views.0.result.fields.data", "views.1.result.fields.error"),
	form("B520", "04", "positive or negative", "b520040102", "views.1.result.fields.error"),
	form("B520", "05", "service limits", "b520050102030405060708", "fields.error_code"),
	form("B520", "06", "block data or errors", "b520060102 03aa", "views.0.result.fields.data", "views.1.result.fields.read_error"),
	form("B520", "07", "reserved identifier, offset, data", "b520077856341234120001", "fields.data"),

	form("B521", "-", "status bytes", "b521000102", "views.0.result"),
	form("B522", "-", "positive flags", "b5220001", "views.0.result"),

	form("B523", "00", "configuration feedback", "b5230001", "feedback=1"),
	form("B523", "01", "relay feedback", "01", "fields"),
	form("B523", "02", "mixer feedback and movement", "019c", "fields"),
	form("B523", "03", "sensor values", "b52303"+strings.Repeat("9001", 8), "status-zero-valid.fields"),
	form("B523", "04", "configuration feedback", "b5230401", "feedback=1"),
	form("B523", "05", "relay feedback", "01", "fields"),
	form("B523", "06", "sensor values", "b52306"+strings.Repeat("9001", 8), "status-zero-valid.fields"),
	form("B523", "07", "sensor values", "b52307"+strings.Repeat("9001", 8), "status-zero-valid.fields"),

	form("B524", "00", "float32 value", "b524000000803f", "fields.value.value=1"),
	form("B524", "01", "description of a parameter", "b52401000400 01000200 0300", "fields.step"),
	form("B524", "02", "flags, group, register, value", "b524020101020 02a", "views.0.result.fields.value.raw"),
	form("B524", "02", "reply with an opcode echo", "b524020201010200 2a", "views.1.result.fields.value.raw"),
	form("B524", "03", "timer read", "b524030000363c48 4e54", "fields.stop3"),
	form("B524", "04", "timer write feedback", "b5240400", "fields.feedback.label=\"success\""),
	unplaced("B524", "05", "no layout known", "b5240500"),
	form("B524", "06", "flags, group, register, value", "b5240601020500 0100", "views.0.result.fields.value.raw"),
	form("B524", "07", "description of a device parameter", "b524070102000001", "fields.data"),
	form("B524", "08", "zone status", "b524080102030405060708", "fields.cooling_temperature"),
	form("B524", "09", "event", "b5240901020304050607 08", "fields.value7"),
	unplaced("B524", "0a", "event write", "b5240a00"),
	form("B524", "0b", "event setpoint", "b5240b01020304050607 08", "fields.value7"),
	unplaced("B524", "0c", "event setpoint write", "b5240c00"),

	form("B525", "00", "radio header", "b52500010200 00050607", "fields.request_id", "views.0.alternative=\"overview-status\"", "views.0.result.fields.status.logical_position=6"),
	form("B525", "01", "opaque data", "b52501aa", "fields.data"),
	form("B525", "02", "opaque data", "b52502aa", "fields.data"),
	form("B525", "03", "RSSI and quality", "b525030180", "views.0.result"),
	unplaced("B525", "04", "bytes and feedback without positions", "b5250401"),
	form("B525", "10", "spectrum block", "b52510", "views.0.view=\"spectrum-block\""),
	form("B525", "11", "spectrum block", "b52511", "views.0.view=\"spectrum-block\""),
	form("B525", "12", "spectrum block", "b52512", "views.0.view=\"spectrum-block\""),
	form("B525", "13", "spectrum block", "b52513", "views.0.view=\"spectrum-block\""),
	form("B525", "14", "spectrum block", "b52514", "views.0.view=\"spectrum-block\""),
	form("B525", "15", "spectrum block", "b52515", "views.0.view=\"spectrum-block\""),
	form("B525", "16", "spectrum block", "b52516", "views.0.view=\"spectrum-block\""),
	form("B525", "17", "spectrum block", "b52517", "views.0.view=\"spectrum-block\""),
	form("B525", "18", "configuration", "b5251801", "views.0.result.fields.configuration.raw"),
	form("B525", "19", "configuration", "b5251901", "views.0.result.fields.configuration.raw"),
	form("B525", "1a", "configuration", "b5251a01", "views.0.result.fields.configuration.raw"),
	form("B525", "1b", "configuration", "b5251b01", "views.0.result.fields.configuration.raw"),

	form("B531", "01", "feedback", "b5310101", "fields.feedback.label=\"accepted\""),
	form("B531", "02", "minimum and maximum words", "b5310201000200", "fields.maximum_raw.number=2"),
	form("B531", "03", "one byte of unknown meaning", "b5310301", "fields.uninterpreted"),

	form("B555", "00", "EM status flags", "03", "fields.flags.number=3"),
	unplaced("B555", "04", "service identifier byte", "f5"),
	unplaced("B555", "06", "service identifier byte", "f5"),
	form("B555", "a0", "availability", "0000000000000000", "fields"),
	form("B555", "a1", "reserved", "000000000000", "name=\"reserved\""),
	form("B555", "a2", "reserved", "000000000000", "name=\"reserved\""),
	form("B555", "a3", "timer configuration", "000c0a05010c051e00", "fields.maximum_temperature.number=30"),
	form("B555", "a4", "weekday counts", "000102030405060708", "fields.sunday"),
	form("B555", "a5", "daily interval", "0006001600d200", "fields.setpoint_raw"),
	form("B555", "a6", "write status", "06", "fields.status.label=\"validation-failure\""),
	form("B555", "a7", "visibility", "0000000000000000", "fields"),
	form("B555", "a8", "reserved", "000000000000", "name=\"reserved\""),
	form("B555", "a9", "reserved", "000000000000", "name=\"reserved\""),
}

func replyFormInput(t *testing.T, row replyFormRow) catalogueReplyInput {
	t.Helper()
	logical, err := hex.DecodeString(strings.ReplaceAll(row.reply, " ", ""))
	if err != nil {
		t.Fatalf("%s %s %q: %v", row.service, row.operation, row.form, err)
	}
	input := remainingInput(row.service, logical)
	if row.operation != "-" {
		operation, err := hex.DecodeString(strings.Fields(row.operation)[0])
		if err != nil {
			t.Fatal(err)
		}
		input.Operation = operation[0]
	}
	if row.subselector >= 0 {
		subselector := byte(row.subselector)
		input.Subselector = &subselector
	}
	return input
}

// Every documented reply form gives the members of its row, or answers with a
// reason. A form that has neither fails.
func TestEveryDocumentedReplyFormHasFieldsOrAReason(t *testing.T) {
	method := catalogueMethod(t)
	for _, row := range replyForms {
		t.Run(row.service+" "+row.operation+" "+row.form, func(t *testing.T) {
			if len(row.want) == 0 && row.reason == "" {
				t.Fatal("the form has no member to check and no reason")
			}
			input := replyFormInput(t, row)
			reply := method(input)
			if !bytes.Equal(reply.Raw, input.Logical) {
				t.Fatalf("raw = %x, want %x", reply.Raw, input.Logical)
			}
			if reply.Reason != row.reason {
				t.Errorf("reason = %q, want %q; decode %s", reply.Reason, row.reason, reply.Decode)
			}
			for _, want := range row.want {
				path, value, exact := strings.Cut(want, "=")
				if !reply.Found {
					t.Fatalf("reply not found, want %s", want)
				}
				got := decodedPath(t, reply.Decode, path)
				if got == "absent" || (exact && got != value) {
					t.Errorf("%s = %s, want %q; decode %s", path, got, value, reply.Decode)
				}
			}
		})
	}
}

// Every layout, competing reading and unplaced operation has a row in the table.
func TestEveryReplyDecoderEntryHasADocumentedForm(t *testing.T) {
	covered := map[[2]byte]bool{}
	for _, row := range replyForms {
		input := replyFormInput(t, row)
		covered[[2]byte{input.Secondary, input.Operation}] = true
	}
	check := func(secondary byte, operation byte, entry string) {
		if !covered[[2]byte{secondary, operation}] {
			t.Errorf("%s B5%02X operation %02x has no row", entry, secondary, operation)
		}
	}
	for secondary, operations := range replyOperationLayouts {
		for operation := range operations {
			check(secondary, operation, "layout")
		}
	}
	for secondary, operations := range replyAlternatives {
		for operation := range operations {
			if secondary != 0x15 {
				check(secondary, operation, "alternative")
			}
		}
	}
	for secondary, operations := range replyUnplaced {
		for _, operation := range slices.Compact(slices.Clone(operations)) {
			check(secondary, operation, "unplaced")
		}
	}
}

// An observed register read does not select among the readings, and a client may
// name one.
func TestCompetingReplyReadingsAreNotSelected(t *testing.T) {
	method := catalogueMethod(t)
	input := remainingInput("B51A", []byte{0xb5, 0x1a, 0x05, 0xff, 0x08, 0x2c, 0x80, 0x00})
	reply := method(input)
	for path, want := range map[string]string{
		"views.0.alternative": `"range"`, "views.1.alternative": `"enum"`, "views.2.alternative": `"four-byte"`,
		"views.3.result.fields.value.value": "2", "views.3.result.fields.class.raw": `"LA=="`,
	} {
		if got := decodedPath(t, reply.Decode, path); got != want {
			t.Errorf("%s = %s, want %s", path, got, want)
		}
	}
	overlap := remainingInput("B511", []byte{0xb5, 0x11, 0x00, 1, 2, 3, 4, 5, 6, 7, 8, 9})
	overlap.Variant = "op00-fan"
	if got := decodedPath(t, method(overlap).Decode, "views.1"); got != "absent" {
		t.Errorf("a second reading stayed beside the named view: %s", got)
	}
	input.Variant = "register-read"
	reply = method(input)
	if got := decodedPath(t, reply.Decode, "views.0.alternative"); got != `"register-read"` {
		t.Errorf("named reading = %s", got)
	}
	if got := decodedPath(t, reply.Decode, "views.1"); got != "absent" {
		t.Errorf("a second reading stayed beside the named one: %s", got)
	}
}

// A status-only B524 register reply names no byte.
func TestStatusOnlyRegisterReplyNamesNoByte(t *testing.T) {
	reply := catalogueMethod(t)(remainingInput("B524", []byte{0xb5, 0x24, 0x02, 0x00}))
	if reply.Reason != replyReasonShort || reply.Found {
		t.Errorf("found=%t reason=%q decode %s", reply.Found, reply.Reason, reply.Decode)
	}
}

// The address that a B513 operation 04 reply starts with narrows the dictionary.
func TestValuerangeReplyAddressNarrowsTheDictionary(t *testing.T) {
	method := catalogueMethod(t)
	reply := method(remainingInput("B513", []byte{0xb5, 0x13, 0x04, 0, 0, 42, 0, 1, 0, 100, 0, 5, 0}))
	if reply.Reason != "" {
		t.Errorf("reason = %q", reply.Reason)
	}
	if got := decodedPath(t, reply.Decode, "candidates.1"); got != "absent" {
		t.Errorf("more than one dictionary row for one address: %s", got)
	}
}

// documentedShorterReplies names, by the row of a form, each logical length
// below the whole row at which a page documents another reply.
var documentedShorterReplies = map[string]map[int]string{
	"B504 00 date, time and outside temperature": {11: "8-byte date and time"},
	"B504 09 heating-circuit parameters":         {8: "5 data bytes, positions unknown"},
	"B504 0d heat demand":                        {4: "1 data byte, position unknown"},
	// The current-code list of B503 is any number of whole codes, so every even
	// body length of a category form is a list.
	"B503 00 category form, five code slots":          {3: "empty list", 5: "list of 1", 7: "list of 2", 9: "list of 3", 11: "list of 4"},
	"B503 00 repeated code list":                      {3: "empty list", 5: "list of 1"},
	"B503 00 03 HMU live monitor status and function": {3: "empty list"},
	// B519 states no position for its CRC and no minimum for its data.
	"B519 00 CRC without a position; overview CRC at 3": {3: "prefix, CRC position unknown"},
	"B519 01 CRC without a position; overview CRC at 3": {3: "prefix, CRC position unknown"},
	"B519 02 CRC without a position; overview CRC at 3": {3: "prefix, CRC position unknown"},
	"B519 04 CRC without a position; overview CRC at 3": {3: "prefix, CRC position unknown"},
	"B519 07 CRC without a position; overview CRC at 3": {3: "prefix, CRC position unknown"},
	"B519 08 CRC without a position; overview CRC at 3": {3: "prefix, CRC position unknown"},
	"B519 03 data":         {3: "empty data"},
	"B517 - tunnel prefix": {2: "empty tunnel data"},
	// The sensor replies of operations 03 and 07 have three raw bytes after the
	// sensors, one fewer than the row.
	"B523 03 sensor values": {18: "sensors and three raw bytes"},
	"B523 07 sensor values": {18: "sensors and three raw bytes"},
	// The width of B509 register data depends on the register.
	"B509 0d register data, three competing forms":                       {4: "register data", 5: "register data", 6: "register data"},
	"B509 0d emulated room temperature register, temperature and status": {4: "register data", 5: "register data"},
	"B509 29 address and data":                                           {6: "address and one data byte"},
	"B509 28 product number, NN 4 to 12":                                 {7: "NN 4", 9: "NN 6", 10: "NN 7"},
	"B50E 01 optional index echo":                                        {3: "no echo"},
	"B510 00 feedback and capability":                                    {4: "feedback only"},
	"B511 07 current power and state": {9: "maximum extent 9", 10: "maximum extent 9 and one byte",
		11: "maximum extent 9 and two bytes", 12: "maximum extent 9 and three bytes"},
	"B513 04 up to two ignored bytes after the address": {13: "no ignored byte", 14: "one ignored byte"},
	"B515 - read reply with day and channel":            {3: "write reply, the weekday", 9: "template form", 10: "template form with one ignored byte"},
	"B515 - template form":                              {3: "write reply, the weekday"},
	"B516 14 status and two words":                      {11: "NN 8, no second word"},
	"B516 18 summary yield, competing ignored byte":     {7: "summary yield without an ignored byte"},
	"B51A 01 mirror handshake":                          {11: "catalogue view through the family code"},
	"B51A 02 mirror get":                                {6: "one data byte"},
	"B51A 05 register read, hours, energy width":        {8: "word register"},
	"B51A 05 register read, energy, energy width":       {8: "word register"},
	"B51A 05 register read, flow":                       {8: "word register"},
	"B51C - positive prefix F5":                         {1: "prefix only"},
	"B51D - positive prefix F5":                         {1: "prefix only"},
	"B520 00 ADC and temperatures":                      {18: "the stated extent of 18"},
	"B520 03 block data or error":                       {5: "no block data", 6: "one block data byte"},
	"B520 06 block data or errors":                      {6: "no block data"},
	"B520 07 reserved identifier, offset, data":         {9: "no data", 10: "one data byte"},
	// The description spans of B524 have equal widths of one, two or four bytes.
	"B524 01 description of a parameter": {9: "one-byte spans"},
	// A B524 register value and device description have no fixed length.
	"B524 02 flags, group, register, value":     {7: "header only"},
	"B524 02 reply with an opcode echo":         {7: "header only", 8: "one value byte"},
	"B524 06 flags, group, register, value":     {7: "header only", 8: "one value byte"},
	"B524 07 description of a device parameter": {6: "header only", 7: "one data byte"},
}

// replyValueNames are the members that state a reading of reply bytes.
var replyValueNames = []string{"number", "value", "label", "value_kwh", "percent", "feedback", "status", "function",
	"fan_running", "raw_flag", "raw_overlay", "room_setpoint_celsius", "raw_pressure", "pressure_percent"}

// replyReading is a stated value and the raw bytes of its field. The bytes are
// empty where the member carries the whole record instead.
type replyReading struct{ value, raw string }

func (r replyReading) matches(other replyReading) bool {
	return r.value == other.value && (r.raw == other.raw || r.raw == "" || other.raw == "")
}

// readings lists each stated reading of a decode, by path. A catalogue cell
// marked absent states none.
func readings(t *testing.T, decode json.RawMessage, record []byte) map[string]replyReading {
	t.Helper()
	found := map[string]replyReading{}
	if decode == nil {
		return found
	}
	var root any
	if err := json.Unmarshal(decode, &root); err != nil {
		t.Fatal(err)
	}
	var walk func(any, string)
	walk = func(value any, path string) {
		switch node := value.(type) {
		case map[string]any:
			for name, member := range node {
				switch member.(type) {
				case map[string]any, []any:
					if name != "candidates" && name != "arguments" && name != "context" && name != "defaults" {
						walk(member, path+"."+name)
					}
				case nil:
				default:
					if slices.Contains(replyValueNames, name) && node["raw_present"] != false {
						value, err := json.Marshal(member)
						if err != nil {
							t.Fatal(err)
						}
						raw, err := json.Marshal(node["raw"])
						if err != nil {
							t.Fatal(err)
						}
						if node["raw"] == base64.StdEncoding.EncodeToString(record) {
							raw = nil
						}
						found[path+"."+name] = replyReading{string(value), string(raw)}
					}
				}
			}
		case []any:
			for i, member := range node {
				walk(member, path+"."+strconv.Itoa(i))
			}
		}
	}
	walk(root, "")
	return found
}

// Every documented reply form is cut at every length. A cut is a shorter form
// that a page documents, or it answers reply_too_short and states no reading
// that the whole reply does not state from the same bytes. A form for which no
// page states a position keeps its reason and states no reading.
func TestEveryCutOfADocumentedReplyIsShortOrDocumented(t *testing.T) {
	method := catalogueMethod(t)
	used := map[string]bool{}
	for _, row := range replyForms {
		name := row.service + " " + row.operation + " " + row.form
		shorter := documentedShorterReplies[name]
		used[name] = true
		t.Run(name, func(t *testing.T) {
			input := replyFormInput(t, row)
			logical := input.Logical
			whole := readings(t, method(input).Decode, logical)
			for length := range shorter {
				if length >= len(logical) {
					t.Errorf("length %d is not below the row", length)
				}
			}
			for length := range logical {
				input.Logical = logical[:length]
				reply := method(input)
				if !bytes.Equal(reply.Raw, logical[:length]) {
					t.Fatalf("length %d: raw = %x", length, reply.Raw)
				}
				if form, documented := shorter[length]; documented {
					// Only the write reply of B515 is read as short.
					if (reply.Reason == replyReasonShort) != (form == "write reply, the weekday") {
						t.Errorf("length %d (%s): reason = %q", length, form, reply.Reason)
					}
					continue
				}
				stated := readings(t, reply.Decode, logical[:length])
				unplaced := row.reason == replyReasonPosition || row.reason == replyReasonLocal
				if unplaced && reply.Reason == row.reason {
					if len(stated) != 0 {
						t.Errorf("length %d: readings without a position: %v", length, stated)
					}
					continue
				}
				if reply.Reason != replyReasonShort {
					t.Errorf("length %d: reason = %q, decode %s", length, reply.Reason, reply.Decode)
				}
				for path, reading := range stated {
					if !reading.matches(whole[path]) {
						t.Errorf("length %d: %s = %v, whole reply %v", length, path, reading, whole[path])
					}
				}
			}
		})
	}
	for name := range documentedShorterReplies {
		if !used[name] {
			t.Errorf("no form is named %q", name)
		}
	}
}

// A value with fewer bytes than its width keeps them and states no reading.
func TestCutValuesKeepTheirBytesOnly(t *testing.T) {
	method := catalogueMethod(t)
	for _, tc := range []struct {
		name, service, logical, path, raw string
	}{
		{"pressure without its second byte", "B51A", "b51a05ff082c80", "views.3.result.fields.value", `"gA=="`},
		{"hours of three bytes", "B51A", "b51a05ff0827010203", "views.3.result.fields.value", `"AQID"`},
		{"uint32 rule value of one byte", "B50E", "b50e020000000000000000000daa", "views.0.result.fields.value", `[170]`},
		{"float32 data point of two bytes", "B509", "b509540201de087623", "fields.value", `"diM="`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logical, err := hex.DecodeString(tc.logical)
			if err != nil {
				t.Fatal(err)
			}
			reply := method(remainingInput(tc.service, logical))
			if reply.Reason != replyReasonShort {
				t.Errorf("reason = %q", reply.Reason)
			}
			if got := decodedPath(t, reply.Decode, tc.path+".raw"); got != tc.raw {
				t.Errorf("raw = %s, want %s", got, tc.raw)
			}
			for _, member := range []string{".number", ".value", ".label"} {
				if got := decodedPath(t, reply.Decode, tc.path+member); got != "absent" {
					t.Errorf("%s = %s", member, got)
				}
			}
		})
	}
}

// A class that no page types keeps the bytes and states no number.
func TestUntypedRegisterClassStatesNoNumber(t *testing.T) {
	reply := catalogueMethod(t)(remainingInput("B51A", []byte{0xb5, 0x1a, 0x05, 0xff, 0x08, 0x99, 0x01, 0x02}))
	if got := decodedPath(t, reply.Decode, "views.3.result.fields.value.raw"); got != `"AQI="` || reply.Reason != "" {
		t.Errorf("raw = %s, reason = %q", got, reply.Reason)
	}
	for _, member := range []string{"number", "value"} {
		if got := decodedPath(t, reply.Decode, "views.3.result.fields.value."+member); got != "absent" {
			t.Errorf("%s = %s", member, got)
		}
	}
}
