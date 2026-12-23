package native

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	catalogvaillant "github.com/Project-Helianthus/helianthus-ebusreg/catalog/vaillant"
)

// This file decodes the replies of the services that the switch in
// decodeVaillantCatalogue has no case for. It reads the retained bytes only.
// Positions are logical positions: position 0 is the primary byte of the
// service prefix. A field whose position no contract states gets no value.

const (
	replyReasonShort    = "reply_too_short"
	replyReasonPrefix   = "reply_prefix_mismatch"
	replyReasonExtent   = "reply_extent_unexpected"
	replyReasonPosition = "field_position_unknown"
	replyGrade          = "Hypothesis"
)

// replyContext is the catalogue context a client may give beside service,
// operation and subselector. It narrows the candidates and never adds one.
type replyContext struct {
	Family    string  `json:"family,omitempty"`
	Variant   string  `json:"variant,omitempty"`
	Direction string  `json:"direction,omitempty"`
	Register  *uint32 `json:"register,omitempty"`
}

type remainingReply struct {
	Fields     map[string]replyField `json:"fields,omitempty"`
	Views      []replyView           `json:"views,omitempty"`
	Candidates []replyCandidate      `json:"candidates,omitempty"`
}

type replyField struct {
	LogicalPosition int      `json:"logical_position"`
	Raw             []byte   `json:"raw"`
	Number          *uint64  `json:"number,omitempty"`
	Value           *float64 `json:"value,omitempty"`
	Unit            string   `json:"unit,omitempty"`
	Label           string   `json:"label,omitempty"`
	Grade           string   `json:"grade"`
}

type replyView struct {
	View        string          `json:"view"`
	Alternative string          `json:"alternative,omitempty"`
	Arguments   map[string]any  `json:"arguments,omitempty"`
	Result      json.RawMessage `json:"result"`
}

type replyCandidate struct {
	Table       string          `json:"table"`
	Declaration json.RawMessage `json:"declaration"`
	Raw         []byte          `json:"raw,omitempty"`
}

// replyDecoder collects what the catalogues say about one retained reply.
type replyDecoder struct {
	secondary, operation byte
	subselector          *byte
	context              replyContext
	logical              []byte
	prefixed             bool
	short, positioned    bool
	unnamed              bool // the reply form gives no byte a name
	reason               string
	matched              bool
	out                  remainingReply
}

func decodeRemainingCatalogue(result *VaillantCatalogueReply, secondary, operation byte,
	subselector *byte, context replyContext, logical []byte) error {
	d := &replyDecoder{secondary: secondary, operation: operation, subselector: subselector,
		context: context, logical: logical}
	prefix := replyPrefixLength(secondary)
	d.prefixed = replyHasPrefix(secondary, operation, logical)
	d.timerForm()
	d.documentedFields()
	if err := d.views(); err != nil {
		return err
	}
	if err := d.typedViews(); err != nil {
		return err
	}
	if err := d.candidates(); err != nil {
		return err
	}
	if !d.matched {
		return nil
	}
	switch {
	case !d.prefixed && len(logical) < prefix:
		result.Reason = replyReasonShort
	case !d.prefixed:
		result.Reason = replyReasonPrefix
	case d.short:
		result.Reason = replyReasonShort
	case d.reason != "":
		result.Reason = d.reason
	case !d.positioned:
		result.Reason = replyReasonPosition
	}
	if len(d.out.Fields) == 0 && len(d.out.Views) == 0 && len(d.out.Candidates) == 0 {
		return nil
	}
	encoded, err := json.Marshal(d.out)
	if err != nil {
		return err
	}
	result.Found, result.Decode = true, encoded
	return nil
}

func replyPrefixLength(secondary byte) int {
	switch secondary {
	case 0x15:
		return 2
	case 0x1c, 0x1d:
		return 1
	}
	return 3
}

// replyHasPrefix checks the logical prefix of a positive reply. B515 has no
// operation byte. The B51C, B51D and B514 menu declarations start a positive
// reply with F5.
func replyHasPrefix(secondary, operation byte, logical []byte) bool {
	switch secondary {
	case 0x15:
		return bytes.HasPrefix(logical, []byte{0xb5, 0x15})
	case 0x1c, 0x1d:
		return bytes.HasPrefix(logical, []byte{0xf5})
	case 0x04:
		// The heat-demand positive begins with the operation 00 prefix.
		if operation == 0x0d && bytes.HasPrefix(logical, []byte{0xb5, 0x04, 0x00}) {
			return true
		}
	case 0x14:
		if operation >= 6 && operation <= 8 && bytes.HasPrefix(logical, []byte{0xf5, 0x14, operation}) {
			return true
		}
	}
	return hasLogicalPrefix(secondary, operation, logical)
}

// span returns the bytes of a field at a stated position. Width 0 means through
// the end of the reply. A field that is not wholly present has no bytes.
func (d *replyDecoder) span(position, width int) ([]byte, bool) {
	if !d.prefixed {
		return nil, false
	}
	end := position + width
	if width == 0 {
		end = len(d.logical)
	}
	if position >= len(d.logical) || end > len(d.logical) {
		return nil, false
	}
	return d.logical[position:end], true
}

type replyLayout struct {
	secondary  byte
	operations []byte
	name       string
	position   int
	width      int
	mask       byte
	optional   bool
	labels     map[uint64]string
	other      string
	codec      replyCodec
	bit, bits  int
	factor     float64
	unit       string
}

var replyFeedback = map[uint64]string{1: "accepted"}

// replyLayouts are the reply forms the native service pages state for fields
// that no catalogue evaluator reads. Every one is a candidate layout.
var replyLayouts = []replyLayout{
	{secondary: 0x05, operations: []byte{0x30, 0x31, 0x5d, 0x5e, 0x5f, 0x60}, name: "feedback", position: 3, width: 1, labels: replyFeedback, other: "not-accepted"},
	{secondary: 0x05, operations: []byte{0x61}, name: "cascade_error", position: 3, width: 1, mask: 0x01, labels: map[uint64]string{0: "off", 1: "on"}},
	{secondary: 0x06, operations: []byte{0x19}, name: "teach_in_status", position: 3, width: 1, labels: map[uint64]string{0: "running", 1: "not-running"}},
	{secondary: 0x06, operations: []byte{0x1a}, name: "connection", position: 3, width: 1, labels: map[uint64]string{181: "ok"}, other: "not-ok"},
	{secondary: 0x06, operations: []byte{0x1b}, name: "detection", position: 3, width: 1, labels: map[uint64]string{0: "nothing-received", 1: "received"}},
	{secondary: 0x06, operations: []byte{0x1b}, name: "rssi", position: 4, width: 1},
	{secondary: 0x0e, operations: []byte{0x00}, name: "rule_index", position: 3, width: 2},
	{secondary: 0x0e, operations: []byte{0x03}, name: "buffer_offset", position: 3, width: 4},
	{secondary: 0x0e, operations: []byte{0x03}, name: "length", position: 7, width: 2},
	{secondary: 0x0e, operations: []byte{0x03}, name: "data", position: 9, optional: true},
	{secondary: 0x0e, operations: []byte{0x04}, name: "feedback", position: 3, width: 1, labels: replyFeedback, other: "not-accepted"},
	{secondary: 0x0e, operations: []byte{0x05}, name: "build", position: 3, width: 1},
	{secondary: 0x0e, operations: []byte{0x05}, name: "release", position: 4, width: 1},
	{secondary: 0x0e, operations: []byte{0x05}, name: "rule_capacity", position: 5, width: 2},
	{secondary: 0x0e, operations: []byte{0x05}, name: "buffer_size", position: 7, width: 4},
	{secondary: 0x0e, operations: []byte{0x06}, name: "supported_rules", position: 3, width: 2},
	{secondary: 0x0e, operations: []byte{0x06}, name: "active_rules", position: 5, width: 2},
	{secondary: 0x0e, operations: []byte{0x07}, name: "mode", position: 3, width: 1, labels: map[uint64]string{0x0f: "read", 0xe1: "activate", 0xf0: "deactivate", 0xff: "do-not-care"}},
	{secondary: 0x0e, operations: []byte{0x07}, name: "status", position: 4, width: 1, labels: map[uint64]string{0: "power-on-delay", 1: "check-rule", 2: "write-memory", 3: "clear-memory", 4: "read-memory"}},
	{secondary: 0x10, operations: []byte{0x00, 0x01, 0x02, 0x05}, name: "feedback", position: 3, width: 1, labels: replyFeedback, other: "not-accepted"},
	{secondary: 0x10, operations: []byte{0x00}, name: "capabilities", position: 4, width: 2, optional: true},
	{secondary: 0x15, name: "weekday", position: 2, width: 1, labels: map[uint64]string{0: "monday", 1: "tuesday", 2: "wednesday", 3: "thursday", 4: "friday", 5: "saturday", 6: "sunday"}},
	{secondary: 0x15, name: "channel", position: 3, width: 1},
	{secondary: 0x15, name: "mode", position: 10, width: 1},
	{secondary: 0x31, operations: []byte{0x02}, name: "minimum_raw", position: 3, width: 2},
	{secondary: 0x31, operations: []byte{0x02}, name: "maximum_raw", position: 5, width: 2},
}

// B531 operation 02 replies with two words and nothing else. A longer reply does
// not say which of its bytes the two words are.
const replyLimitExtent = 7

// addField records a documented field. A field of a stated width also has the
// little-endian number of its bytes.
func (d *replyDecoder) addField(name string, position, width int, raw []byte) replyField {
	if d.out.Fields == nil {
		d.out.Fields = map[string]replyField{}
	}
	field := replyField{LogicalPosition: position, Raw: bytes.Clone(raw), Grade: replyGrade}
	if width > 0 && width <= 8 {
		var word [8]byte
		copy(word[:], raw)
		number := binary.LittleEndian.Uint64(word[:])
		field.Number = &number
	}
	d.out.Fields[name], d.positioned = field, true
	return field
}

func (d *replyDecoder) documentedFields() {
	for _, layout := range replyLayouts {
		if layout.secondary != d.secondary || (layout.operations != nil && !slices.Contains(layout.operations, d.operation)) {
			continue
		}
		d.matched = true
		if d.unnamed {
			continue
		}
		if d.secondary == 0x31 && d.prefixed && len(d.logical) > replyLimitExtent {
			d.reason = replyReasonExtent
			continue
		}
		d.layoutField(layout)
	}
	for _, layout := range d.replyForm(replyOperationLayouts[d.secondary][d.operation]) {
		d.matched = true
		d.layoutField(layout)
	}
	// The B510 capability bit is read only when the feedback is 1 and the reply
	// carries more than two data bytes.
	if d.secondary == 0x10 && d.operation == 0 {
		if raw, ok := d.span(3, 3); ok && raw[0] == 1 {
			field := d.addField("heat_pump_supported", 4, 2, raw[1:])
			*field.Number = *field.Number >> 6 & 1
		}
	}
}

// The B515 read reply that echoes day and channel has this logical extent. The
// template form, with up to one ignored byte before the timer value, has 9 or 10.
const (
	replyTimerExtent   = 11
	replyTemplateShort = 9
)

// timerForm withholds the echo-form names from a B515 reply of another extent.
func (d *replyDecoder) timerForm() {
	if d.secondary != 0x15 || !d.prefixed || len(d.logical) == replyTimerExtent {
		return
	}
	d.matched, d.unnamed = true, true
	switch {
	case len(d.logical) > replyTimerExtent:
		d.reason = replyReasonExtent
	case len(d.logical) >= replyTemplateShort:
		d.reason = replyReasonPosition
	default:
		d.short = true
	}
}

// replyForm returns the layout that names the bytes of a B504 reply. Operations
// 00, 09 and 0D also have shorter documented forms, so their length is checked
// before any byte gets a name.
func (d *replyDecoder) replyForm(layouts []replyLayout) []replyLayout {
	if d.secondary != 0x04 || !d.prefixed {
		return layouts
	}
	data := len(d.logical) - replyPrefixLength(d.secondary)
	// shorter is the length of the observed form whose relation to the layout
	// is unresolved.
	var full, shorter int
	switch d.operation {
	case 0x00:
		switch {
		case data >= 10:
			return layouts
		case data == 8:
			return replyLegacyDateTime
		}
		full = 10
	case 0x09:
		full, shorter = 11, 5
	case 0x0d:
		full, shorter = 5, 1
	default:
		return layouts
	}
	switch {
	case data >= full:
		return layouts
	case d.operation == 0x00 && data > 8:
		d.reason = replyReasonExtent
	case shorter != 0 && data == shorter:
		d.reason = replyReasonPosition
	default:
		d.short = true
	}
	d.matched = true
	return nil
}

// layoutField records the field of one layout when its bytes are present.
func (d *replyDecoder) layoutField(layout replyLayout) {
	raw, ok := d.span(layout.position, layout.width)
	if !ok {
		d.short = d.short || !layout.optional
		return
	}
	field := d.addField(layout.name, layout.position, layout.width, raw)
	if field.Number == nil {
		return
	}
	number := *field.Number
	if layout.mask != 0 {
		number &= uint64(layout.mask)
	}
	if layout.bits != 0 {
		number = number >> layout.bit & (1<<layout.bits - 1)
	}
	*field.Number = number
	field.Unit = layout.unit
	if layout.labels != nil {
		if label, known := layout.labels[number]; known {
			field.Label = label
		} else {
			field.Label = layout.other
		}
	}
	switch layout.codec {
	case replyOpaque:
		field.Number = nil
	case replyBCD:
		switch high, low := number>>4, number&0x0f; {
		case number == 0xff:
			field.Number, field.Label = nil, "not-set"
		case high > 9 || low > 9:
			field.Number = nil
		default:
			*field.Number = 10*high + low
		}
	case replyTime10, replyTime30:
		step := uint64(10)
		if layout.codec == replyTime30 {
			step = 30
		}
		if minutes := number * step; minutes <= 24*60 {
			field.Label = fmt.Sprintf("%02d:%02d", minutes/60, minutes%60)
		}
	case replyOutside, replySigned:
		if layout.codec == replyOutside && number == 0x8000 {
			field.Number, field.Label, field.Unit = nil, "reserved", ""
			break
		}
		shift := 64 - 8*layout.width
		value := float64(int64(number<<shift)>>shift) * layout.factor
		field.Number, field.Value = nil, &value
	case replyExternal, replyOptionalHalf:
		if number == 0xff {
			field.Number, field.Label, field.Unit = nil, "no-value", ""
			if layout.codec == replyExternal {
				field.Label = "sensor-error"
			}
			break
		}
		value := float64(number) * layout.factor
		field.Number, field.Value = nil, &value
	default:
		if layout.factor != 0 {
			value := float64(number) * layout.factor
			field.Number, field.Value = nil, &value
		}
	}
	d.out.Fields[layout.name] = field
}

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
		{secondary: 0x07, operations: []byte{6}, view: "capacity", evaluate: catalogvaillant.B507QuantityViewInterpret},
		{secondary: 0x07, operations: []byte{8}, view: "preference", evaluate: catalogvaillant.B507QuantityViewInterpret},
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
		{secondary: 0x12, operations: []byte{2, 3, 4}, view: "actuator-fields", evaluate: catalogvaillant.B512ValvePumpFieldEvaluate},
		{secondary: 0x12, operations: []byte{11}, view: "fan", evaluate: catalogvaillant.B512FanFieldEvaluate},
		{secondary: 0x12, operations: []byte{12}, view: "fan-control", evaluate: catalogvaillant.B512FanFieldEvaluate},
		{secondary: 0x12, operations: []byte{13}, view: "digital-air", evaluate: catalogvaillant.B512FanFieldEvaluate},
		{secondary: 0x12, operations: []byte{14}, view: "air-quality", evaluate: catalogvaillant.B512FanFieldEvaluate},
		{secondary: 0x12, operations: []byte{17}, view: "flow-io", evaluate: catalogvaillant.B512EmergencyFlowEvaluate},
		{secondary: 0x12, operations: []byte{18}, view: "emergency-io", evaluate: catalogvaillant.B512EmergencyFlowEvaluate},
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
		{secondary: 0x25, operations: []byte{24, 25, 26, 27}, view: "configuration", evaluate: catalogvaillant.B525QualityConfigEvaluate},
	}
	for _, width := range []int{1, 2} {
		specs = append(specs, replyViewSpec{secondary: 0x1a, operations: []byte{6}, view: "save", evaluate: catalogvaillant.B51ADiagnosticFieldEvaluate,
			alternative: map[int]string{1: "value-width-1", 2: "value-width-2"}[width], arguments: map[string]any{"value_width": width},
			fields: []replyViewField{{"status", 4, 1}, {"mirror", 5, 2}, {"symbol", 7, 2}, {"value", 9, width}}})
	}
	return specs
}

// views runs the JSON evaluators. Alternatives are all returned and none is
// selected, unless the client names one of them as the variant.
func (d *replyDecoder) views() error {
	var selected []replyViewSpec
	named := false
	for _, spec := range replyViewSpecs() {
		if d.unnamed || spec.secondary != d.secondary || (spec.operations != nil && !slices.Contains(spec.operations, d.operation)) {
			continue
		}
		selected = append(selected, spec)
		named = named || (spec.alternative != "" && spec.alternative == d.context.Variant)
	}
	for _, spec := range selected {
		if named && spec.alternative != d.context.Variant {
			continue
		}
		view, err := d.view(spec)
		if err != nil {
			return err
		}
		d.matched = true
		d.out.Views = append(d.out.Views, view)
	}
	// The B50E rule reply carries its data-type key at 12 and the value row from 13.
	if d.secondary == 0x0e && d.operation == 2 {
		d.matched = true
		fields := map[string][]int{}
		if key, ok := d.span(12, 1); ok {
			fields["key"] = replyInts(key)
			d.addField("data_type", 12, 1, key)
		}
		if value, ok := d.span(13, 0); ok {
			fields["value"] = replyInts(value)
			d.addField("value_row", 13, 0, value)
		} else {
			d.short = true
		}
		result, err := d.evaluate(catalogvaillant.B50ERowSpanInterpret, map[string]any{
			"primary": 0xb5, "secondary": d.secondary, "operation": d.operation, "direction": "positive", "view": "row-spans",
		}, fields, nil)
		if err != nil {
			return err
		}
		d.out.Views = append(d.out.Views, replyView{View: "row-spans", Result: result})
	}
	return nil
}

func (d *replyDecoder) view(spec replyViewSpec) (replyView, error) {
	context := map[string]any{"primary": 0xb5, "secondary": d.secondary, "direction": "positive"}
	if spec.primary != 0 {
		context["primary"] = spec.primary
	}
	if spec.direction != "" {
		context["direction"] = spec.direction
	}
	if spec.view != "" {
		context["view"] = spec.view
	}
	if !spec.noOperation {
		context["operation"] = d.operation
	}
	fields := map[string][]int{}
	for _, field := range spec.fields {
		if raw, ok := d.span(field.position, field.width); ok {
			fields[field.name] = replyInts(raw)
			d.positioned = true
		} else {
			d.short = true
		}
	}
	if spec.object != 0 {
		if d.prefixed {
			fields["logical_object"] = replyInts(d.logical)
			d.positioned = true
		}
		d.short = d.short || len(d.logical) < spec.object
	}
	result, err := d.evaluate(spec.evaluate, context, fields, spec.arguments)
	return replyView{View: spec.view, Alternative: spec.alternative, Arguments: spec.arguments, Result: result}, err
}

func replyInts(raw []byte) []int {
	values := make([]int, len(raw))
	for i, value := range raw {
		values[i] = int(value)
	}
	return values
}

func (d *replyDecoder) evaluate(evaluate func(json.RawMessage) (json.RawMessage, error),
	context map[string]any, fields map[string][]int, arguments map[string]any) (json.RawMessage, error) {
	input := map[string]any{"context": context, "fields": fields}
	if arguments != nil {
		input["arguments"] = arguments
	}
	encoded, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	result, err := evaluate(encoded)
	if err != nil {
		return nil, err
	}
	return gradeReplyFields(result)
}

// gradeReplyFields gives a grade to every evaluated field that states only a
// state. The evaluators' candidate declarations are all Hypothesis.
func gradeReplyFields(result json.RawMessage) (json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(result))
	decoder.UseNumber()
	var object map[string]any
	if err := decoder.Decode(&object); err != nil {
		return nil, err
	}
	for _, name := range []string{"fields", "results"} {
		fields, _ := object[name].(map[string]any)
		for _, value := range fields {
			field, _ := value.(map[string]any)
			state, stated := field["state"].(string)
			if _, graded := field["grade"]; !stated || graded {
				continue
			}
			field["grade"] = replyGrade
			if state == "Unknown" {
				field["grade"] = "Unknown"
			}
		}
	}
	return json.Marshal(object)
}

func (d *replyDecoder) typedView(view, alternative string, value any) error {
	encoded, err := json.Marshal(value)
	if err != nil {
		return err
	}
	d.matched = true
	d.out.Views = append(d.out.Views, replyView{View: view, Alternative: alternative, Result: encoded})
	return nil
}

// typedViews runs the catalogue evaluators that take Go values.
func (d *replyDecoder) typedViews() error {
	var image []byte
	if d.prefixed {
		image = d.logical
	}
	switch d.secondary {
	case 0x06:
		if d.operation != 0x11 || d.subselector == nil {
			return nil
		}
		for _, entry := range catalogvaillant.B506Candidates().B506CandidateEntries {
			operation := entry.B506CandidateKey.B506CandidateOperation
			if operation == nil || *operation != 17 {
				continue
			}
			if parameter, ok := catalogvaillant.B506CandidateParameterLookup(entry, *d.subselector); ok {
				return d.typedView("production-test-parameter", "", parameter)
			}
		}
	case 0x11:
		// The community reading of class 02 states no position, so it has no
		// values. It stays unresolved beside the candidate fields.
		if d.operation == 2 {
			var data []byte
			if d.prefixed {
				data = d.logical[3:]
			}
			return d.typedView("competing-reading", "community-status02", map[string]any{
				"meanings":  []string{"DHW mode", "maximum/current temperature pairs"},
				"positions": "unknown",
				"raw":       replyInts(data),
				"grade":     replyGrade,
			})
		}
		variants := map[byte][]string{0: {"op00-reserved", "op00-fan"}, 7: {"op07-base", "op07-extended-room"}}[d.operation]
		named := slices.Contains(variants, d.context.Variant)
		for _, variant := range variants {
			if named && variant != d.context.Variant {
				continue
			}
			operation := d.operation
			view := catalogvaillant.B511OverlapViewInterpret(catalogvaillant.B511OverlapViewSelection{
				B511OverlapViewFamily: "b511-family", B511OverlapViewVariant: variant,
				B511OverlapViewOperation: &operation, B511OverlapViewDirection: "positive",
			}, image)
			d.positioned = d.positioned || image != nil
			d.short = d.short || len(d.logical) < view.B511OverlapViewRequiredExtent
			if err := d.typedView("overlap", variant, view); err != nil {
				return err
			}
		}
	case 0x25:
		if d.operation < 0x10 || d.operation > 0x17 {
			return nil
		}
		family, variant := d.context.Family, d.context.Variant
		if family == "" {
			family = "Unknown"
		}
		if variant == "" {
			variant = "Unknown"
		}
		var values []byte
		if d.prefixed {
			values = d.logical[3:]
		}
		return d.typedView("spectrum-block", "", catalogvaillant.B525SpectrumBlockView(catalogvaillant.B525SpectrumBlockInput{
			B525SpectrumBlockContext: catalogvaillant.B525SpectrumBlockContext{
				B525SpectrumBlockPrimary: 0xb5, B525SpectrumBlockSecondary: 0x25,
				B525SpectrumBlockFamily: family, B525SpectrumBlockVariant: variant,
				B525SpectrumBlockOperation: int(d.operation), B525SpectrumBlockDirection: "positive",
				B525SpectrumBlockSelector: int(d.operation),
			},
			B525SpectrumBlockValues: values,
		}))
	case 0x31:
		// Both words or nothing: the view states a number for an absent word.
		if d.operation != 2 || !d.prefixed || len(d.logical) != replyLimitExtent {
			return nil
		}
		view := catalogvaillant.B531LimitNumericViewInterpret(
			catalogvaillant.B531LimitNumericViewFamily, catalogvaillant.B531LimitNumericViewVariant, d.operation,
			catalogvaillant.B531LimitNumericViewDirection, d.logical[3:5], d.logical[5:7], true, true,
			catalogvaillant.B531LimitNumericViewPair{})
		return d.typedView("limits", "", map[string]any{
			"attempt":              view.B531LimitNumericViewAttempt,
			"contract_grade":       view.B531LimitNumericViewContractGrade,
			"interpretation_grade": view.B531LimitNumericViewInterpretationGrade,
			"native_unit":          view.B531LimitNumericViewNativeUnit,
		})
	}
	return nil
}

type replyTable struct {
	name      string
	secondary byte
	load      func() (any, error)
	// positions marks a table whose reply positions count the service prefix.
	positions bool
	// group is the B51C or B51D label group. Its rows state no operation.
	group string
	// selectorAt is the reply position of the key that selects a row.
	selectorAt int
}

func replyLoaded[T any](load func() (T, error)) func() (any, error) {
	return func() (any, error) { return load() }
}

func replyConstant[T any](load func() T) func() (any, error) {
	return func() (any, error) { return load(), nil }
}

var replyTables = []replyTable{
	{name: "b504_candidates", secondary: 0x04, load: replyLoaded(catalogvaillant.B504Candidates)},
	{name: "b504_circuit_roles", secondary: 0x04, load: replyLoaded(catalogvaillant.B504CircuitRoleEntries)},
	{name: "b505_candidates", secondary: 0x05, load: replyConstant(catalogvaillant.B505Candidates)},
	{name: "b505_operating_roles", secondary: 0x05, load: replyLoaded(catalogvaillant.B505OperatingRoleEntries)},
	{name: "b506_candidates", secondary: 0x06, load: replyConstant(catalogvaillant.B506Candidates)},
	{name: "b506_rf_sequence", secondary: 0x06, load: replyLoaded(catalogvaillant.B506RFSequenceEntries)},
	{name: "b509_candidates", secondary: 0x09, load: replyLoaded(catalogvaillant.B509Candidates)},
	{name: "b509_diagnostic_shapes", secondary: 0x09, load: replyLoaded(catalogvaillant.B509DiagnosticShapes)},
	{name: "b509_identity_shapes", secondary: 0x09, load: replyLoaded(catalogvaillant.B509IdentityShapeEntries)},
	{name: "b509_op59_quantities", secondary: 0x09, load: replyLoaded(catalogvaillant.B509Op59QuantityEntries)},
	{name: "b509_heatpump_codecs", secondary: 0x09, load: replyLoaded(catalogvaillant.B509HeatpumpCodecDictionaryEntries)},
	{name: "b50e_candidates", secondary: 0x0e, load: replyLoaded(catalogvaillant.B50ECandidates)},
	{name: "b50e_rule_value_rows", secondary: 0x0e, load: replyLoaded(catalogvaillant.B50ERuleValueRowEntries), selectorAt: 12},
	{name: "b50f_candidates", secondary: 0x0f, load: replyConstant(catalogvaillant.B50FCandidates)},
	{name: "b511_candidates", secondary: 0x11, load: replyLoaded(catalogvaillant.B511CandidateCatalog), positions: true},
	{name: "b511_class_candidates", secondary: 0x11, load: replyLoaded(catalogvaillant.B511ClassCandidateEntries)},
	{name: "b512_candidates", secondary: 0x12, load: replyConstant(catalogvaillant.B512Candidates), positions: true},
	{name: "b512_air_fields", secondary: 0x12, load: replyConstant(catalogvaillant.B512AirFields), positions: true},
	{name: "b512_dhw_stepper", secondary: 0x12, load: replyLoaded(catalogvaillant.B512DHWStepperEntries), positions: true},
	{name: "b512_feedback_fallback", secondary: 0x12, load: replyLoaded(catalogvaillant.B512FeedbackFallbackEntries)},
	{name: "b513_symbolic_dictionary", secondary: 0x13, load: replyLoaded(catalogvaillant.B513SymbolicDictionaryEntries)},
	{name: "b514_menu_feedback", secondary: 0x14, load: replyLoaded(catalogvaillant.B514MenuFeedback), positions: true},
	{name: "b515_legacy_timer", secondary: 0x15, load: replyConstant(catalogvaillant.LegacyTimerCatalog)},
	{name: "b51a_diagnostic_variants", secondary: 0x1a, load: replyLoaded(catalogvaillant.B51ADiagnosticVariantEntries), positions: true},
	{name: "b51a_mirror_fields", secondary: 0x1a, load: replyLoaded(catalogvaillant.B51AMirrorFields), positions: true},
	{name: "b51cd_partial_labels", secondary: 0x1c, load: replyLoaded(catalogvaillant.B51CDPartialLabels), positions: true, group: "B51C"},
	{name: "b51cd_partial_labels", secondary: 0x1d, load: replyLoaded(catalogvaillant.B51CDPartialLabels), positions: true, group: "B51D"},
	{name: "b520_blocks", secondary: 0x20, load: replyLoaded(catalogvaillant.B520Blocks), positions: true},
	{name: "b525_candidates", secondary: 0x25, load: replyConstant(catalogvaillant.B525Candidates), positions: true},
	{name: "b531_candidates", secondary: 0x31, load: replyLoaded(catalogvaillant.B531Candidates)},
	{name: "b555_additional_forms", secondary: 0x55, load: replyLoaded(catalogvaillant.B555AdditionalFormEntries)},
}

// replyRows returns the rows of a table, which is a list or holds one.
func replyRows(value any) ([]json.RawMessage, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var rows []json.RawMessage
	if bytes.HasPrefix(bytes.TrimSpace(encoded), []byte("[")) {
		return rows, json.Unmarshal(encoded, &rows)
	}
	var table struct {
		Entries []json.RawMessage `json:"entries"`
		Fields  []json.RawMessage `json:"fields"`
		Rows    []json.RawMessage `json:"rows"`
	}
	if err := json.Unmarshal(encoded, &table); err != nil {
		return nil, err
	}
	return slices.Concat(table.Entries, table.Fields, table.Rows), nil
}

// replyAxis reads a key member that is a plain value or a {present, value} pair.
func replyAxis(member any) any {
	pair, ok := member.(map[string]any)
	if !ok {
		return member
	}
	if present, _ := pair["present"].(bool); !present {
		return nil
	}
	return pair["value"]
}

func replyNumber(value any) (int, bool) {
	number, ok := value.(float64)
	return int(number), ok
}

// replyRowKey returns the key of a row. Operating roles call it identity and the
// flat dictionaries have the key members on the row itself.
func replyRowKey(row map[string]any) map[string]any {
	for _, name := range []string{"key", "identity"} {
		if key, ok := row[name].(map[string]any); ok {
			return key
		}
	}
	return row
}

// sentByRequester reports a direction that a target's reply cannot carry.
func sentByRequester(direction string) bool {
	switch direction {
	case "request", "write", "UI-write", "write-request", "broadcast":
		return true
	}
	return strings.HasPrefix(direction, "initiator")
}

func (d *replyDecoder) contextAllows(key map[string]any, direction string) bool {
	for name, wanted := range map[string]string{"family": d.context.Family, "variant": d.context.Variant} {
		if value, ok := key[name].(string); ok && wanted != "" && value != wanted {
			return false
		}
	}
	if d.context.Direction != "" && direction != "" && direction != d.context.Direction {
		return false
	}
	if d.context.Register != nil {
		for _, name := range []string{"raw_address", "register"} {
			if value, ok := replyNumber(key[name]); ok && value != int(*d.context.Register) {
				return false
			}
		}
	}
	return true
}

// rowRaw returns the reply bytes of a row that states its position and width in
// a reply.
func (d *replyDecoder) rowRaw(row map[string]any, direction string) []byte {
	switch direction {
	case "positive", "response", "reply", "read":
	default:
		return nil
	}
	metadata, _ := row["metadata"].(map[string]any)
	position, ok := replyNumber(row["logical_position"])
	if !ok {
		position, ok = replyNumber(row["position"])
	}
	if !ok {
		position, ok = replyNumber(metadata["logical_byte"])
	}
	if !ok {
		return nil
	}
	width, ok := replyNumber(row["width_bytes"])
	if !ok {
		width, ok = replyNumber(row["width"])
	}
	if !ok {
		bits, stated := replyNumber(row["width_bits"])
		if !stated {
			bits, _ = replyNumber(metadata["width_bits"])
		}
		width = bits / 8
	}
	if width <= 0 {
		return nil
	}
	raw, ok := d.span(position, width)
	if !ok {
		d.short = true
		return nil
	}
	d.positioned = true
	return bytes.Clone(raw)
}

// candidates returns every table row that the service, the operation and the
// client context leave open, with its key and grade. A row whose operation the
// catalogue does not state accompanies the others but matches nothing alone.
func (d *replyDecoder) candidates() error {
	var unattributed []replyCandidate
	for _, table := range replyTables {
		if table.secondary != d.secondary {
			continue
		}
		value, err := table.load()
		if err != nil {
			return err
		}
		rows, err := replyRows(value)
		if err != nil {
			return err
		}
		for _, declaration := range rows {
			var row map[string]any
			if err := json.Unmarshal(declaration, &row); err != nil {
				return err
			}
			key := replyRowKey(row)
			secondary, stated := replyNumber(replyAxis(key["secondary"]))
			if stated && secondary != int(d.secondary) {
				continue
			}
			operation, attributed := replyNumber(replyAxis(key["operation"]))
			if attributed && operation != int(d.operation) {
				continue
			}
			direction, _ := replyAxis(key["direction"]).(string)
			if sentByRequester(direction) || key["field"] == "declaration" || !d.contextAllows(key, direction) {
				continue
			}
			if table.group != "" && key["variant"] != table.group {
				continue
			}
			if selector, ok := replyNumber(key["selector"]); ok && table.selectorAt != 0 {
				if raw, present := d.span(table.selectorAt, 1); present && int(raw[0]) != selector {
					continue
				}
			}
			candidate := replyCandidate{Table: table.name, Declaration: declaration}
			if table.positions {
				candidate.Raw = d.rowRaw(row, direction)
			}
			if !attributed && table.group == "" {
				unattributed = append(unattributed, candidate)
				continue
			}
			d.matched = true
			d.out.Candidates = append(d.out.Candidates, candidate)
		}
	}
	if d.matched {
		d.out.Candidates = append(d.out.Candidates, unattributed...)
	}
	return nil
}

// localCatalogueTables are the catalogues without a service of their own. A
// client selects one by name.
var localCatalogueTables = map[string]func() json.RawMessage{
	"appliance_information": catalogvaillant.ApplianceInfoCatalog,
	"outdoor_module":        catalogvaillant.OutdoorModuleCatalog,
	"fan_demand":            catalogvaillant.FanDemandCatalog,
	"pump_roles":            catalogvaillant.PumpRoles,
	"room_actions":          catalogvaillant.RoomActions,
	"holiday":               catalogvaillant.HolidayCatalog,
	"legacy_timer":          catalogvaillant.LegacyTimerCatalog,
	"tunnel":                catalogvaillant.TunnelCatalog,
}

type localCatalogueRows struct {
	Rows []json.RawMessage `json:"rows"`
}

// projectLocalTable returns the rows of a named catalogue that the client
// context leaves open. Each row carries its own grade.
func projectLocalTable(load func() json.RawMessage, context replyContext) (*localCatalogueRows, error) {
	rows, err := replyRows(load())
	if err != nil {
		return nil, err
	}
	d := replyDecoder{context: context}
	result := localCatalogueRows{}
	for _, declaration := range rows {
		var row map[string]any
		if err := json.Unmarshal(declaration, &row); err != nil {
			return nil, err
		}
		key := replyRowKey(row)
		direction, _ := key["direction"].(string)
		if d.contextAllows(key, direction) {
			result.Rows = append(result.Rows, declaration)
		}
	}
	if len(result.Rows) == 0 {
		return nil, nil
	}
	return &result, nil
}
