package thermal

import (
	"reflect"
	"testing"

	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

func TestB555FormVectors(t *testing.T) {
	vectors := []struct {
		operation            byte
		direction, name, raw string
		width                int
		fields               map[string]uint16
	}{
		{0xa0, "request", "availability", "", 0, nil},
		{0xa0, "reply", "availability", "b523211484480182fe", 8, map[string]uint16{"dhw": 1, "circulation": 0, "noise_reduction": 1, "ventilation": 0, "high_tariff": 1}},
		{0xa7, "request", "visibility", "", 0, nil},
		{0xa7, "reply", "visibility", "b523211484480182fe", 8, map[string]uint16{"dhw": 1, "circulation": 0, "noise_reduction": 1, "ventilation": 0, "high_tariff": 1}},
		{0xa1, "request", "reserved", "", 0, nil},
		{0xa1, "reply", "reserved", "11223344556677", 6, nil},
		{0xa2, "request", "reserved", "", 0, nil},
		{0xa2, "reply", "reserved", "11223344556677", 6, nil},
		{0xa8, "request", "reserved", "", 0, nil},
		{0xa8, "reply", "reserved", "11223344556677", 6, nil},
		{0xa9, "request", "reserved", "", 0, nil},
		{0xa9, "reply", "reserved", "11223344556677", 6, nil},
		{0xa4, "reply", "weekday_counts", "00010203040506070809", 9, map[string]uint16{"monday": 1, "tuesday": 2, "wednesday": 3, "thursday": 4, "friday": 5, "saturday": 6, "sunday": 7, "count_24_hour": 8}},
		{0xa5, "reply", "daily_interval", "00061e1800ffffaa", 7, map[string]uint16{"start_hour": 6, "start_minute": 30, "end_hour": 24, "end_minute": 0, "setpoint_raw": 65535}},
	}
	if got := len(B555Rows()); got != len(vectors) {
		t.Fatalf("%d rows, want %d", got, len(vectors))
	}
	for _, v := range vectors {
		selector := B555Selector{v.operation, v.direction}
		raw := octets(t, v.raw)
		got := EvaluateB555(selector, raw)
		if got.Row.Name != v.name || got.Row.Selector != selector || got.Row.Level != "Hypothesis" || got.Row.Bytes != v.width ||
			got.Reason != "" || string(got.Raw) != string(raw) || !reflect.DeepEqual(got.Fields, v.fields) {
			t.Errorf("%x %s: %+v", v.operation, v.direction, got)
		}
		if v.width > 0 && EvaluateB555(selector, raw[:v.width-1]).Reason != roweval.ReasonShortPayload {
			t.Errorf("%x %s accepted a short reply", v.operation, v.direction)
		}
	}
}

func TestB555AvailabilityChannels(t *testing.T) {
	raw := octets(t, "b523211484480182")
	want := []B555Channel{
		{ZoneHeating: true}, {ZoneCooling: true}, {ExternalDHW: true}, {ZoneHeating: true},
		{ExternalDHW: true}, {ExternalFixedFlow: true}, {ExternalFixedFlow: true}, {ExternalDHW: true},
		{ZoneHeating: true}, {}, {ZoneCooling: true}, {ExternalFixedFlow: true},
	}
	for _, op := range []byte{0xa0, 0xa7} {
		if got := EvaluateB555(B555Selector{op, "reply"}, raw); !reflect.DeepEqual(got.Channels, want) {
			t.Errorf("%x channels %+v, want %+v", op, got.Channels, want)
		}
	}
	for _, selector := range []B555Selector{{0xa6, "reply"}, {0xa4, "request"}} {
		if got := EvaluateB555(selector, raw); got.Reason != roweval.ReasonNoMatch {
			t.Errorf("unexpected matching form %+v", got)
		}
	}
}

func TestB555PositiveIntervalDomain(t *testing.T) {
	selector := B555Selector{0xa5, "reply"}
	intervalReply := octets(t, "00061e18002b01")
	if got := EvaluateB555(selector, intervalReply); got.Fields["setpoint_raw"] != 299 {
		t.Fatalf("setpoint %+v", got)
	}
	intervalReply[0] = 1
	if got := EvaluateB555(selector, intervalReply); got.Reason != roweval.ReasonNoMatch || got.Fields != nil {
		t.Fatalf("nonpositive form %+v", got)
	}
	for i, rejected := range []byte{25, 60, 25, 60} {
		intervalReply := octets(t, "00061e18002b01")
		intervalReply[i+1] = rejected
		if got := EvaluateB555(selector, intervalReply); got.Reason != roweval.ReasonOutsideDomain || got.Fields != nil {
			t.Errorf("coordinate %d: %+v", i+1, got)
		}
	}
}
