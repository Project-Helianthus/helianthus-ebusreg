package native

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"math"
	"slices"
)

// This file holds the replies with more than one open reading, the replies that
// get no field, and the values that depend on another byte of the reply.

// replyAlternative is one of several readings of a reply. Every reading that the
// bytes leave open is returned and none is selected.
type replyAlternative struct {
	name    string
	layouts []replyLayout
	// when limits a reading to the replies that can carry it.
	when func(logical []byte) bool
}

func replyLength(length int) func([]byte) bool {
	return func(logical []byte) bool { return len(logical) == length }
}

// replyByte accepts a reply with the given byte at a position.
func replyByte(position int, value byte) func([]byte) bool {
	return func(logical []byte) bool { return len(logical) > position && logical[position] == value }
}

// replyValuerange is the B513 operation 04 reading with the given number of
// ignored bytes after the address.
func replyValuerange(name string, ignored int) replyAlternative {
	return replyAlternative{name: name, layouts: []replyLayout{wordAt("value", 5+ignored), wordAt("minimum", 7+ignored),
		wordAt("maximum", 9+ignored), wordAt("default", 11+ignored)}}
}

// replySimulatorBranches returns the positive and the negative B520 reading of one reply.
// The bytes do not say which of the two a reply is.
func replySimulatorBranches(positive, negative []replyLayout) []replyAlternative {
	return []replyAlternative{{name: "positive", layouts: positive}, {name: "negative", layouts: negative}}
}

// replyStatusWindow is the older overview reading of the B509 serial windows 25
// to 27: a status byte and eight characters.
var replyStatusWindow = []replyAlternative{{name: "status-window", when: replyLength(12),
	layouts: []replyLayout{byteAt("status", 3), opaqueAt("serial_characters", 4, 8)}}}

var replyWeekdays = map[uint64]string{0: "monday", 1: "tuesday", 2: "wednesday", 3: "thursday", 4: "friday", 5: "saturday", 6: "sunday"}

// replyRegisterClasses are the class bytes of an observed B51A register read.
var replyRegisterClasses = map[uint64]string{0x27: "hours", 0x28: "counts", 0x19: "cop", 0x26: "kwh",
	0x35: "kw", 0x3e: "temperature", 0x2c: "pressure", 0x38: "utilization", 0x0e: "flow"}

// replyClass is what the B51A page types for the registers of a value class:
// their widths, their signedness and the confirmed divisor.
type replyClass struct {
	widths  []int
	signed  bool
	opaque  bool // the codec of the class is not one number type
	divisor float64
}

// replyClasses holds the B51A value classes. The word registers have two bytes,
// the energy registers four, D1B is a signed byte and D2C a signed word.
var replyClasses = map[byte]replyClass{
	0x27: {widths: []int{2, 4}},
	0x28: {widths: []int{2}},
	0x19: {widths: []int{2}, divisor: 10},
	0x26: {widths: []int{2, 4}},
	0x35: {widths: []int{1}, signed: true},
	0x3e: {widths: []int{2}, signed: true},
	0x2c: {widths: []int{2}, signed: true, divisor: 64},
	0x38: {widths: []int{2}, signed: true, divisor: 16},
	0x0e: {widths: []int{2, 4}, opaque: true},
}

// replyAlternatives holds the competing readings by secondary and operation.
var replyAlternatives = map[byte]map[byte][]replyAlternative{
	// The overview keeps an older B50F reading with a feedback at position 3.
	0x0f: {
		0x00: {{name: "overview-feedback", layouts: replyFeedbackOnly}},
		0x01: {{name: "overview-feedback", layouts: replyFeedbackOnly}},
		0x02: {{name: "overview-containers", layouts: []replyLayout{byteAt("status_container_1", 3), byteAt("status_container_2", 4),
			byteAt("status_container_3", 5), byteAt("status_container_4", 6), byteAt("status_container_5", 7),
			byteAt("status_container_6", 8), byteAt("burner_status", 9), byteAt("gas_pump_status", 10)}},
			{name: "overview-feedback", layouts: replyFeedbackOnly}},
		0x03: {{name: "overview-feedback", layouts: replyFeedbackOnly}},
	},
	0x09: {0x25: replyStatusWindow, 0x26: replyStatusWindow, 0x27: replyStatusWindow, 0x0d: {
		{name: "data-only", layouts: []replyLayout{restAt("data", 3)}},
		{name: "address-only", layouts: []replyLayout{opaqueAt("address", 3, 2), restAt("data", 5)}},
		{name: "echoed-opcode", layouts: []replyLayout{byteAt("opcode", 3), opaqueAt("address", 4, 2), restAt("data", 6)},
			when: replyByte(3, 0x0d)},
	}},
	// The nine-byte class 00 reading stands beside the twelve-position ones.
	0x11: {0x00: {{name: "class00-nine-byte", layouts: []replyLayout{sixteenthAt("flow_temperature", 3),
		byteAt("pressure", 5).times(0.1).in("bar"), byteAt("modulation1", 6).times(0.5), opaqueAt("burner_status", 7, 1),
		byteAt("status1", 8), byteAt("status2", 9), byteAt("status3", 10), byteAt("modulation2", 11).times(0.5).in("%")}}}},
	0x13: {0x04: {
		replyValuerange("adjacent", 0),
		{name: "ignored-byte", layouts: replyValuerange("", 1).layouts, when: replyLength(14)},
		{name: "two-ignored-bytes", layouts: replyValuerange("", 2).layouts, when: replyLength(15)},
	}},
	// The overview keeps an older B525 header with a status character at position 6.
	0x25: {0x00: {{name: "overview-status", layouts: []replyLayout{opaqueAt("status", 6, 1)}}}},
	// The B515 write reply is the weekday alone. As a read reply it is cut.
	0x15: {0x00: {{name: "write-reply", when: replyLength(3), layouts: []replyLayout{byteAt("weekday", 2).named(replyWeekdays, "")}}}},
	0x16: {0x18: {
		{name: "summary-yield", layouts: []replyLayout{longAt("yield", 3).in("kWh")}},
		{name: "ignored-byte", layouts: []replyLayout{byteAt("ignored", 3), longAt("yield", 4).in("kWh")}},
	}},
	0x1a: {0x05: {
		{name: "register-read", when: replyByte(4, 0x08), layouts: []replyLayout{byteAt("index", 3), byteAt("marker", 4),
			byteAt("class", 5).named(replyRegisterClasses, "unlabelled"), restAt("value", 6)}},
		{name: "register-read", when: func(logical []byte) bool { return len(logical) == 5 && logical[4] == 0x01 },
			layouts: []replyLayout{byteAt("index", 3), byteAt("status", 4).named(map[uint64]string{1: "not-available"}, "")}},
	}},
	0x20: {
		0x02: replySimulatorBranches([]replyLayout{byteAt("status", 3)}, []replyLayout{byteAt("status", 3), byteAt("error", 4)}),
		0x03: replySimulatorBranches([]replyLayout{byteAt("status", 3), byteAt("block", 4), restAt("data", 5).orAbsent()},
			[]replyLayout{byteAt("status", 3), byteAt("error", 4)}),
		0x04: replySimulatorBranches([]replyLayout{byteAt("status", 3)}, []replyLayout{byteAt("status", 3), byteAt("error", 4)}),
		0x06: replySimulatorBranches([]replyLayout{byteAt("status", 3), byteAt("write_block", 4), byteAt("read_block", 5), restAt("data", 6).orAbsent()},
			[]replyLayout{byteAt("status", 3), byteAt("write_error", 4), byteAt("read_error", 5)}),
	},
	0x24: {
		0x02: {{name: "register-reply", layouts: replyRegisterHeader},
			{name: "opcode-echo", when: replyByte(3, 0x02), layouts: []replyLayout{byteAt("flags", 4), byteAt("group", 5), wordAt("register", 6), restAt("value", 8).orAbsent()}}},
		0x06: {{name: "register-reply", layouts: replyRegisterHeader},
			{name: "opcode-echo", when: replyByte(3, 0x06), layouts: []replyLayout{byteAt("flags", 4), byteAt("group", 5), wordAt("register", 6), restAt("value", 8).orAbsent()}}},
	},
}

// replyUnplaced are the documented replies for which no page states a position.
// Such a reply is answered with its raw bytes and field_position_unknown.
var replyUnplaced = map[byte][]byte{
	0x03: {0x04, 0x05},
	0x09: {0x06, 0x07, 0x13, 0x32, 0x33, 0x34, 0x35, 0x39, 0x41, 0x44, 0x59},
	0x0a: {0x00},
	0x0c: {0x00, 0x01, 0x02},
	0x11: {0x03, 0x04, 0x05, 0x06, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x18},
	0x12: {0x0a, 0x13},
	0x13: {0x00},
	0x14: {0x00, 0x01, 0x02, 0x03, 0x04, 0x06, 0x07},
	0x16: {0x02, 0x05, 0x06, 0x07, 0x08, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e},
	0x24: {0x05, 0x0a, 0x0c},
	0x25: {0x04},
	0x55: {0x04, 0x06},
}

// replyToolboxUnits are the B514 registers whose row states the divisor 10, with
// their unit. The divisor of every other register is not established.
var replyToolboxUnits = map[byte]string{0x28: "°C", 0x29: "°C", 0x2a: "bar", 0x30: "°C", 0x37: "°C", 0x38: "°C",
	0x39: "°C", 0x3b: "°C", 0x3f: "bar", 0x40: "bar", 0x46: "", 0x55: "°C", 0x56: "°C", 0x5d: "rev/s", 0x82: "°C"}

// toolboxValue reads the value of a B514 operation 05 reply. 22 FC is -99.0 and
// means that there is no value.
func (d *replyDecoder) toolboxValue() {
	field, ok := d.out.Fields["value"]
	register, stated := d.out.Fields["register"]
	if !ok || !stated {
		return
	}
	unit, scaled := replyToolboxUnits[register.Raw[0]]
	switch {
	case bytes.Equal(field.Raw, []byte{0x22, 0xfc}):
		field.Number, field.Label = nil, "no-value"
	case scaled:
		value := float64(int16(binary.LittleEndian.Uint16(field.Raw))) / 10
		field.Number, field.Value, field.Unit = nil, &value, unit
	default:
		field.Label = "scale-unknown"
	}
	d.out.Fields["value"] = field
}

// dataPointValue reads the float32 value of an observed B509 54 reply: address
// byte 02, success, and a data-point type that carries float32.
func (d *replyDecoder) dataPointValue() {
	if len(d.logical) < 7 || d.logical[3] != 0x02 || d.logical[4] != 0x01 ||
		!slices.Contains([]byte{0x08, 0x09, 0x0a, 0x0e}, d.logical[6]) {
		return
	}
	// Such a value is the four bytes from position 7.
	if len(d.logical) < 11 {
		d.short = true
		return
	}
	if field, ok := d.out.Fields["value"]; ok && len(field.Raw) == 4 {
		d.out.Fields["value"] = replyFloatField(field)
	}
}

// bufferLength compares the length that a B50E log-buffer reply states with the
// data that it carries.
func (d *replyDecoder) bufferLength() {
	const first = 9
	if len(d.logical) < first {
		return
	}
	switch stated := int(binary.LittleEndian.Uint16(d.logical[7:first])); {
	case len(d.logical)-first < stated:
		d.short = true
	case len(d.logical)-first > stated:
		d.reason = replyReasonExtent
	}
}

func replyFloatField(field replyField) replyField {
	value := float64(math.Float32frombits(binary.LittleEndian.Uint32(field.Raw)))
	field.Number = nil
	if !math.IsNaN(value) && !math.IsInf(value, 0) {
		field.Value = &value
	}
	return field
}

// descriptionSpans splits the minimum, maximum and step of a B524 description
// reply. The three spans have one width, and their codec is not established.
func (d *replyDecoder) descriptionSpans() {
	const first = 6
	data := len(d.logical) - first
	switch {
	case data == 3 || data == 6 || data == 12:
		width := data / 3
		for i, name := range []string{"minimum", "maximum", "step"} {
			position := first + i*width
			field := d.addField(name, position, width, d.logical[position:position+width])
			field.Number = nil
			d.out.Fields[name] = field
		}
	case data < 12:
		d.short = true
	default:
		d.reason = replyReasonExtent
	}
}

// derivedFields reads the values that depend on another byte of the reply.
func (d *replyDecoder) derivedFields() {
	if !d.prefixed {
		return
	}
	switch {
	case d.secondary == 0x14 && d.operation == 0x05:
		d.toolboxValue()
	case d.secondary == 0x09 && d.operation == 0x54:
		d.dataPointValue()
	case d.secondary == 0x0e && d.operation == 0x03:
		d.bufferLength()
	case d.secondary == 0x24 && d.operation == 0x01:
		d.descriptionSpans()
	}
}

// readings returns the competing readings that the bytes of a reply leave open.
func (d *replyDecoder) readings() []replyAlternative {
	operation := d.operation
	if d.secondary == 0x15 {
		operation = 0
	}
	var open []replyAlternative
	for _, alternative := range replyAlternatives[d.secondary][operation] {
		if d.prefixed && alternative.when != nil && !alternative.when(d.logical) {
			continue
		}
		open = append(open, alternative)
	}
	return open
}

// namesReading reports that the client names one of the open readings.
func (d *replyDecoder) namesReading() bool {
	return d.prefixed && slices.ContainsFunc(d.readings(), func(alternative replyAlternative) bool {
		return alternative.name == d.context.Variant
	})
}

// A B524 register reply starts with flags, group and register. A shorter reply
// is a status at most, so none of its bytes has a name.
const replyRegisterHeaderExtent = 7

// alternatives returns every open reading of a reply as a view of its own. A
// client may name one of them as the variant.
func (d *replyDecoder) alternatives() error {
	open := d.readings()
	if len(open) == 0 {
		return nil
	}
	d.matched = true
	switch {
	case !d.prefixed:
		return nil
	case d.secondary == 0x24 && len(d.logical) < replyRegisterHeaderExtent:
		d.short = true
		return nil
	}
	named := d.namesReading()
	// The client may have named a view that is not one of these readings.
	if !named && d.context.Variant != "" && slices.ContainsFunc(d.out.Views, func(view replyView) bool {
		return view.Alternative == d.context.Variant
	}) {
		return nil
	}
	// A reply is short only when no open reading is complete.
	complete := false
	for _, alternative := range open {
		if named && alternative.name != d.context.Variant {
			continue
		}
		reading := replyDecoder{secondary: d.secondary, operation: d.operation, logical: d.logical, prefixed: d.prefixed}
		for _, layout := range alternative.layouts {
			reading.layoutField(layout)
		}
		if d.secondary == 0x1a {
			reading.classValue()
		}
		complete = complete || !reading.short
		if reading.reason != "" {
			d.reason = reading.reason
		}
		d.positioned = d.positioned || reading.positioned
		fields := reading.out.Fields
		if fields == nil {
			fields = map[string]replyField{}
		}
		if err := d.typedView(alternative.name, alternative.name, map[string]any{"fields": fields, "grade": replyGrade}); err != nil {
			return err
		}
	}
	// The B515 write reply does not complete a cut read reply.
	if len(open) > 0 && !complete && d.secondary != 0x15 {
		d.short = true
	}
	return nil
}

// classValue reads a B51A register value that has a width of its class, and
// scales it where the divisor of the class is confirmed. A value of a class that
// no page types keeps its bytes only.
func (d *replyDecoder) classValue() {
	field, ok := d.out.Fields["value"]
	if !ok {
		return
	}
	class, known := replyClasses[d.logical[5]]
	switch {
	case !known:
		return
	case slices.Contains(class.widths, len(field.Raw)):
	case len(field.Raw) < slices.Max(class.widths):
		d.short = true
		return
	default:
		d.reason = replyReasonExtent
		return
	}
	if class.opaque {
		return
	}
	var word [8]byte
	copy(word[:], field.Raw)
	number := int64(binary.LittleEndian.Uint64(word[:]))
	if class.signed {
		shift := 64 - 8*len(field.Raw)
		number = number << shift >> shift
	}
	field.Number = &number
	if class.divisor != 0 {
		value := float64(number) / class.divisor
		field.Number, field.Value = nil, &value
	}
	d.out.Fields["value"] = field
}

// overviewChecksum adds the older overview reading of a B519 reply to its opaque
// view: a CRC byte at position 3. The service page gives that byte no position,
// so the reading is not selected.
func overviewChecksum(operation byte, logical []byte, decode json.RawMessage) (json.RawMessage, error) {
	if !slices.Contains([]byte{0, 1, 2, 4, 7, 8}, operation) || len(logical) < 4 || !hasLogicalPrefix(0x19, operation, logical) {
		return decode, nil
	}
	var view map[string]json.RawMessage
	if err := json.Unmarshal(decode, &view); err != nil {
		return nil, err
	}
	number := int64(logical[3])
	field, err := json.Marshal(replyField{LogicalPosition: 3, Raw: logical[3:4], Number: &number, Grade: replyGrade})
	if err != nil {
		return nil, err
	}
	view["overview_crc"] = field
	return json.Marshal(view)
}

// unplaced answers the replies that get no field from this method. The B51B
// CRC reply belongs to the local B51B catalogue, which a client selects by name.
func (d *replyDecoder) unplaced() {
	switch {
	case d.secondary == 0x1b && d.operation == 0x0b:
		d.matched, d.reason = true, replyReasonLocal
	case slices.Contains(replyUnplaced[d.secondary], d.operation):
		d.matched, d.reason = true, replyReasonPosition
	}
}
