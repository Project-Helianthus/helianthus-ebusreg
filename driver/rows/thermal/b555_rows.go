package thermal

import (
	"encoding/binary"

	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

// B555Selector identifies a timer form by operation and message direction.
type B555Selector struct {
	Operation byte
	Direction string
}

// B555Row describes a timer form, its payload requirements and evidence level.
type B555Row struct {
	Selector B555Selector
	Name     string
	Bytes    int
	Positive bool
	Level    string
}

// B555Rows returns the native rows for the additional timer forms.
func B555Rows() []B555Row {
	return []B555Row{
		{B555Selector{0xa0, "request"}, "availability", 0, false, "Hypothesis"},
		{B555Selector{0xa0, "reply"}, "availability", 8, false, "Hypothesis"},
		{B555Selector{0xa7, "request"}, "visibility", 0, false, "Hypothesis"},
		{B555Selector{0xa7, "reply"}, "visibility", 8, false, "Hypothesis"},
		{B555Selector{0xa1, "request"}, "reserved", 0, false, "Hypothesis"},
		{B555Selector{0xa1, "reply"}, "reserved", 6, false, "Hypothesis"},
		{B555Selector{0xa2, "request"}, "reserved", 0, false, "Hypothesis"},
		{B555Selector{0xa2, "reply"}, "reserved", 6, false, "Hypothesis"},
		{B555Selector{0xa8, "request"}, "reserved", 0, false, "Hypothesis"},
		{B555Selector{0xa8, "reply"}, "reserved", 6, false, "Hypothesis"},
		{B555Selector{0xa9, "request"}, "reserved", 0, false, "Hypothesis"},
		{B555Selector{0xa9, "reply"}, "reserved", 6, false, "Hypothesis"},
		{B555Selector{0xa4, "reply"}, "weekday_counts", 9, true, "Hypothesis"},
		{B555Selector{0xa5, "reply"}, "daily_interval", 7, true, "Hypothesis"},
	}
}

// B555Channel holds the program flags for one channel in an availability or visibility reply.
type B555Channel struct {
	ZoneHeating, ZoneCooling, ExternalDHW, ExternalFixedFlow bool
}

// B555Observation holds the matched form, raw payload, decoded fields and evaluation reason.
type B555Observation struct {
	Channels []B555Channel
	Row      B555Row
	Raw      []byte
	Fields   map[string]uint16
	Reason   roweval.Reason
}

// EvaluateB555 matches a timer form and evaluates its logical payload.
func EvaluateB555(selector B555Selector, logical []byte) B555Observation {
	for _, row := range B555Rows() {
		if selector == row.Selector {
			return row.evaluate(logical)
		}
	}
	return B555Observation{Reason: roweval.ReasonNoMatch}
}

func (r B555Row) evaluate(logical []byte) B555Observation {
	out := B555Observation{Row: r, Raw: append([]byte(nil), logical...)}
	switch {
	case len(logical) < r.Bytes:
		out.Reason = roweval.ReasonShortPayload
	case r.Positive && logical[0] != 0:
		out.Reason = roweval.ReasonNoMatch
	case r.Bytes > 0:
		out.Fields, out.Reason = timerFields(r.Selector.Operation, logical)
		if r.Selector.Operation == 0xa0 || r.Selector.Operation == 0xa7 {
			out.Channels = timerChannels(logical)
		}
	}
	return out
}

func timerFields(operation byte, logical []byte) (map[string]uint16, roweval.Reason) {
	switch operation {
	case 0xa0, 0xa7:
		names := [...]string{"dhw", "circulation", "noise_reduction", "ventilation", "high_tariff"}
		fields := make(map[string]uint16, len(names))
		for i, name := range names {
			fields[name] = uint16(logical[0]>>i) & 1
		}
		return fields, ""
	case 0xa4:
		// The ninth logical byte counts 24-hour slots independently of the weekday slots.
		return map[string]uint16{
			"monday": uint16(logical[1]), "tuesday": uint16(logical[2]), "wednesday": uint16(logical[3]),
			"thursday": uint16(logical[4]), "friday": uint16(logical[5]), "saturday": uint16(logical[6]),
			"sunday": uint16(logical[7]), "count_24_hour": uint16(logical[8]),
		}, ""
	case 0xa5:
		if logical[1] > 24 || logical[3] > 24 || logical[2] > 59 || logical[4] > 59 {
			return nil, roweval.ReasonOutsideDomain
		}
		return map[string]uint16{
			"start_hour": uint16(logical[1]), "start_minute": uint16(logical[2]),
			"end_hour": uint16(logical[3]), "end_minute": uint16(logical[4]),
			"setpoint_raw": binary.LittleEndian.Uint16(logical[5:7]),
		}, ""
	default:
		return nil, ""
	}
}

func timerChannels(logical []byte) []B555Channel {
	channels := make([]B555Channel, 0, 12)
	for _, value := range logical[2:8] {
		for _, shift := range []uint{0, 4} {
			nibble := value >> shift
			channels = append(channels, B555Channel{
				ZoneHeating: nibble&1 != 0, ZoneCooling: nibble&2 != 0,
				ExternalDHW: nibble&4 != 0, ExternalFixedFlow: nibble&8 != 0,
			})
		}
	}
	return channels
}
