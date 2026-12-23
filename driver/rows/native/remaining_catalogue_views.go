package native

import (
	"encoding/json"

	catalogvaillant "github.com/Project-Helianthus/helianthus-ebusreg/catalog/vaillant"
)

// This file lists the replies that a catalogue evaluator reads, with the reply
// positions of the fields it takes.

type replyViewField struct {
	name     string
	position int
	width    int
}

type replyViewSpec struct {
	secondary   byte
	operations  []byte
	view        string
	alternative string
	evaluate    func(json.RawMessage) (json.RawMessage, error)
	fields      []replyViewField
	object      int // the stated extent of a view that takes the whole reply
	arguments   map[string]any
	noOperation bool
	primary     byte
	direction   string
}

func replyViewSpecs() []replyViewSpec {
	sequence := replyViewField{"sequence", 3, 1}
	thermal := []replyViewField{{"integrity_one", 12, 1}, {"integrity_two", 13, 1}}
	outside := []replyViewField{{"temperature", 3, 2}}
	specs := []replyViewSpec{
		{secondary: 0x03, operations: []byte{3}, view: "reset-acceptance", evaluate: catalogvaillant.B503ControlFieldEvaluate},
		{secondary: 0x04, operations: []byte{0x16}, view: "corrected-outside", alternative: "outside-temperature-div16", evaluate: catalogvaillant.B504CandidateFieldEvaluate, fields: outside, arguments: map[string]any{"divisor": 16}},
		{secondary: 0x04, operations: []byte{0x16}, view: "corrected-outside", alternative: "outside-temperature-div256", evaluate: catalogvaillant.B504CandidateFieldEvaluate, fields: outside, arguments: map[string]any{"divisor": 256}},
		{secondary: 0x04, operations: []byte{0x20}, view: "demand", evaluate: catalogvaillant.B504CandidateFieldEvaluate},
		{secondary: 0x04, operations: []byte{0x21}, view: "protection", evaluate: catalogvaillant.B504CandidateFieldEvaluate},
		{secondary: 0x04, operations: []byte{0x26}, view: "adjustment", evaluate: catalogvaillant.B504CandidateFieldEvaluate},
		{secondary: 0x07, operations: []byte{6}, view: "capacity", evaluate: catalogvaillant.B507QuantityViewInterpret, fields: []replyViewField{{"capacity", 8, 1}}},
		{secondary: 0x07, operations: []byte{8}, view: "preference", evaluate: catalogvaillant.B507QuantityViewInterpret, fields: []replyViewField{{"preference", 3, 2}}},
		{secondary: 0x09, operations: []byte{52}, view: "diagnostic-get", evaluate: catalogvaillant.B509DiagnosticFieldEvaluate, direction: "response"},
		{secondary: 0x09, operations: []byte{53}, view: "diagnostic-put", evaluate: catalogvaillant.B509DiagnosticFieldEvaluate, direction: "response"},
		{secondary: 0x0f, operations: []byte{0, 1}, view: "thermal-fields", evaluate: catalogvaillant.B50FFieldViewInterpret, fields: thermal},
		{secondary: 0x0f, operations: []byte{2}, view: "integrity-only", evaluate: catalogvaillant.B50FFieldViewInterpret,
			fields: []replyViewField{{"integrity_one", 11, 1}, {"integrity_two", 12, 1}}},
		{secondary: 0x0f, operations: []byte{3}, view: "demand", evaluate: catalogvaillant.B50FFieldViewInterpret,
			fields: []replyViewField{{"integrity_one", 4, 1}, {"integrity_two", 5, 1}}},
		{secondary: 0x12, operations: []byte{1}, view: "", evaluate: catalogvaillant.B512FeedbackViewInterpret, fields: []replyViewField{
			{"secondary_heating_pump", 3, 1}, {"circulation_pump", 4, 1}, {"solar_pump", 5, 1},
			{"error_relay", 6, 1}, {"loading_pump", 7, 1}, {"fume_flap", 8, 1},
		}},
		{secondary: 0x12, operations: []byte{2}, view: "actuator-fields", evaluate: catalogvaillant.B512ValvePumpFieldEvaluate,
			fields: []replyViewField{{"valve", 3, 1}, {"contact", 4, 1}, {"tank", 5, 2}, {"virtual_error", 7, 2}}},
		{secondary: 0x12, operations: []byte{3}, view: "actuator-fields", evaluate: catalogvaillant.B512ValvePumpFieldEvaluate,
			fields: []replyViewField{{"status", 3, 1}, {"temperature_raw", 4, 2}}},
		// The position of the operation 04 acceptance byte is not established.
		{secondary: 0x12, operations: []byte{4}, view: "actuator-fields", evaluate: catalogvaillant.B512ValvePumpFieldEvaluate},
		{secondary: 0x12, operations: []byte{11}, view: "fan", evaluate: catalogvaillant.B512FanFieldEvaluate,
			fields: []replyViewField{{"fan1", 3, 2}, {"fan2", 5, 2}, {"status", 7, 1}, {"temperature1", 8, 2}, {"temperature2", 10, 2}, {"temperature3", 12, 2}}},
		{secondary: 0x12, operations: []byte{12}, view: "fan-control", evaluate: catalogvaillant.B512FanFieldEvaluate, fields: []replyViewField{{"feedback", 3, 1}}},
		{secondary: 0x12, operations: []byte{13}, view: "digital-air", evaluate: catalogvaillant.B512FanFieldEvaluate,
			fields: []replyViewField{{"digital", 3, 1}, {"temperature1", 4, 2}, {"temperature2", 6, 2}}},
		{secondary: 0x12, operations: []byte{14}, view: "air-quality", evaluate: catalogvaillant.B512FanFieldEvaluate,
			fields: []replyViewField{{"temperature", 3, 2}, {"humidity", 5, 2}, {"air_quality", 7, 2}}},
		{secondary: 0x12, operations: []byte{15}, view: "valve-io", evaluate: catalogvaillant.B512HeatpumpIOEvaluate,
			fields: []replyViewField{{"temperature1", 3, 2}, {"input", 5, 1}, {"temperature2", 6, 2}, {"pressure", 8, 1}, {"backup", 9, 1}}},
		{secondary: 0x12, operations: []byte{16}, view: "board-io", evaluate: catalogvaillant.B512HeatpumpIOEvaluate,
			fields: []replyViewField{{"status", 3, 1}, {"phase1", 4, 1}, {"phase2", 5, 1}, {"adc0", 6, 2}, {"adc1", 8, 2}, {"adc2", 10, 2},
				{"adc3", 12, 2}, {"adc4", 14, 2}, {"adc5", 16, 2}, {"board", 18, 1}}},
		{secondary: 0x12, operations: []byte{17}, view: "flow-io", evaluate: catalogvaillant.B512EmergencyFlowEvaluate, fields: []replyViewField{{"flags", 3, 1}, {"setpoint", 4, 1}}},
		{secondary: 0x12, operations: []byte{18}, view: "emergency-io", evaluate: catalogvaillant.B512EmergencyFlowEvaluate, fields: []replyViewField{{"flags", 3, 1}}},
		{secondary: 0x13, operations: []byte{5}, view: "feedback", evaluate: catalogvaillant.B513InformationViewInterpret},
		{secondary: 0x13, operations: []byte{6}, view: "feedback", evaluate: catalogvaillant.B513InformationViewInterpret, fields: []replyViewField{{"feedback", 3, 1}}},
		{secondary: 0x13, operations: []byte{7}, view: "information", evaluate: catalogvaillant.B513InformationViewInterpret, object: 12},
		{secondary: 0x14, operations: []byte{6}, view: "generic-result", alternative: "generic", evaluate: catalogvaillant.B514MenuViewInterpret, primary: 0xf5},
		{secondary: 0x14, operations: []byte{6}, view: "specific-a-result", alternative: "specific-a", evaluate: catalogvaillant.B514MenuViewInterpret, primary: 0xf5},
		{secondary: 0x14, operations: []byte{6}, view: "specific-b-result", alternative: "specific-b", evaluate: catalogvaillant.B514MenuViewInterpret, primary: 0xf5},
		{secondary: 0x14, operations: []byte{7}, view: "progress", evaluate: catalogvaillant.B514MenuViewInterpret, primary: 0xf5},
		{secondary: 0x14, operations: []byte{8}, view: "pressure", evaluate: catalogvaillant.B514MenuViewInterpret, primary: 0xf5, object: 13},
		{secondary: 0x15, view: "periods", alternative: "period-starts", evaluate: catalogvaillant.B515PeriodFieldEvaluate, noOperation: true, fields: []replyViewField{{"period0", 4, 1}, {"period1", 6, 1}, {"period2", 8, 1}}},
		{secondary: 0x15, view: "periods", alternative: "period-ends", evaluate: catalogvaillant.B515PeriodFieldEvaluate, noOperation: true, fields: []replyViewField{{"period0", 5, 1}, {"period1", 7, 1}, {"period2", 9, 1}}},
		{secondary: 0x1a, operations: []byte{0}, view: "reset", evaluate: catalogvaillant.B51AHandshakeFieldEvaluate, noOperation: true, fields: []replyViewField{sequence, {"ack", 4, 1}}},
		{secondary: 0x1a, operations: []byte{1}, view: "handshake", evaluate: catalogvaillant.B51AHandshakeFieldEvaluate, fields: []replyViewField{sequence, {"flags", 4, 1}, {"dsn", 5, 2}, {"start", 7, 2}, {"offset", 9, 1}, {"family_code", 10, 1}}},
		{secondary: 0x1a, operations: []byte{2}, view: "mirror-get", evaluate: catalogvaillant.B51AMirrorFieldEvaluate, fields: []replyViewField{sequence, {"status", 4, 1}, {"data", 5, 0}}},
		{secondary: 0x1a, operations: []byte{3}, view: "mirror-put", evaluate: catalogvaillant.B51AMirrorFieldEvaluate, fields: []replyViewField{sequence, {"flags", 4, 1}}},
		{secondary: 0x1a, operations: []byte{4}, view: "enable-bits", evaluate: catalogvaillant.B51ADiagnosticFieldEvaluate, fields: []replyViewField{{"enable", 4, 13}}},
		{secondary: 0x1a, operations: []byte{5}, view: "range", alternative: "range", evaluate: catalogvaillant.B51ADiagnosticFieldEvaluate, fields: []replyViewField{{"flags", 4, 1}}},
		{secondary: 0x1a, operations: []byte{5}, view: "enum", alternative: "enum", evaluate: catalogvaillant.B51ADiagnosticFieldEvaluate, fields: []replyViewField{{"flags", 4, 1}}},
		{secondary: 0x1a, operations: []byte{5}, view: "four-byte", alternative: "four-byte", evaluate: catalogvaillant.B51ADiagnosticFieldEvaluate, fields: []replyViewField{{"flags", 4, 1}}},
		{secondary: 0x20, operations: []byte{0}, view: "logical-object", evaluate: catalogvaillant.B520ActuatorViewInterpret, object: 18},
		{secondary: 0x21, view: "module-fields", evaluate: catalogvaillant.B521FieldViewEvaluate, noOperation: true, fields: []replyViewField{{"status0", 3, 1}, {"status1", 4, 1}}},
		{secondary: 0x22, view: "isolated-fields", evaluate: catalogvaillant.B522DemandViewInterpret, fields: []replyViewField{{"positive_flags", 3, 1}}},
		{secondary: 0x25, operations: []byte{3}, view: "quality", evaluate: catalogvaillant.B525QualityConfigEvaluate, fields: []replyViewField{{"rssi", 3, 1}, {"quality", 4, 1}}},
		{secondary: 0x25, operations: []byte{24, 25, 26, 27}, view: "configuration", evaluate: catalogvaillant.B525QualityConfigEvaluate, fields: []replyViewField{{"configuration", 3, 1}}},
	}
	for _, width := range []int{1, 2} {
		specs = append(specs, replyViewSpec{secondary: 0x1a, operations: []byte{6}, view: "save", evaluate: catalogvaillant.B51ADiagnosticFieldEvaluate,
			alternative: map[int]string{1: "value-width-1", 2: "value-width-2"}[width], arguments: map[string]any{"value_width": width},
			fields: []replyViewField{{"status", 4, 1}, {"mirror", 5, 2}, {"symbol", 7, 2}, {"value", 9, width}}})
	}
	return specs
}
