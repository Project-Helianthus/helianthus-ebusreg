package native

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"

	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// The replies are synthetic. Each has the reply form that the native page of
// its service states, with positions that count the service prefix.
var remainingReplyCases = []struct {
	service string
	logical []byte
	want    map[string]string
}{
	{"B504", []byte{0xb5, 0x04, 0x16, 0x50, 0x00}, map[string]string{
		"views.0.alternative": `"outside-temperature-div16"`, "views.0.result.results.temperature.number": `5`,
		"views.0.result.results.temperature.grade": `"Hypothesis"`, "views.0.result.results.temperature.raw": `[80,0]`,
		"views.1.alternative": `"outside-temperature-div256"`, "views.1.result.results.temperature.number": `0.3125`,
		"candidates.0.declaration.grade": `"Hypothesis"`,
	}},
	{"B505", []byte{0xb5, 0x05, 0x30, 0x01}, map[string]string{
		"fields.feedback.label": `"accepted"`, "fields.feedback.grade": `"Hypothesis"`, "fields.feedback.raw": `"AQ=="`,
	}},
	{"B506", []byte{0xb5, 0x06, 0x1b, 0x01, 0x2a}, map[string]string{
		"fields.detection.label": `"received"`, "fields.detection.grade": `"Hypothesis"`,
		"fields.rssi.number": `42`, "fields.rssi.raw": `"Kg=="`, "fields.rssi.grade": `"Hypothesis"`,
	}},
	{"B50E", []byte{0xb5, 0x0e, 0x02, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0x04, 0x34, 0x12}, map[string]string{
		"fields.data_type.number": `4`, "fields.value_row.raw": `"NBI="`, "fields.value_row.grade": `"Hypothesis"`,
		"views.0.result.fields.value.raw": `[52,18]`, "views.0.result.fields.value.grade": `"Hypothesis"`,
	}},
	{"B50F", []byte{0xb5, 0x0f, 0x00, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0x12, 0x34}, map[string]string{
		"views.0.result.fields.integrity_one.raw": `[18]`, "views.0.result.fields.integrity_one.grade": `"Hypothesis"`,
		"views.0.result.fields.integrity_two.raw": `[52]`,
	}},
	{"B510", []byte{0xb5, 0x10, 0x00, 0x01, 0x40, 0x00}, map[string]string{
		"fields.feedback.label": `"accepted"`, "fields.feedback.grade": `"Hypothesis"`,
		"fields.capabilities.number": `64`, "fields.capabilities.raw": `"QAA="`,
		"fields.heat_pump_supported.number": `1`, "fields.heat_pump_supported.grade": `"Hypothesis"`,
	}},
	{"B511", []byte{0xb5, 0x11, 0x00, 0, 0, 0, 0, 0, 0x80, 0, 0, 0}, map[string]string{
		"views.0.alternative": `"op00-reserved"`, "views.0.result.fan_running": `null`,
		"views.1.alternative": `"op00-fan"`, "views.1.result.fan_running": `true`, "views.1.result.raw_flag": `128`,
		"views.1.result.candidate_grade": `"Hypothesis"`,
	}},
	{"B513", []byte{0xb5, 0x13, 0x07, 0, 1, 2, 3, 4, 1, 7, 8, 9}, map[string]string{
		"views.0.result.fields.fuel.flags.oil": `true`, "views.0.result.fields.fuel.raw": `[2]`,
		"views.0.result.fields.fuel.grade": `"Hypothesis"`, "views.0.result.fields.opaque.raw": `[7,8,9]`,
		"views.0.result.fields.opaque.grade": `"Unknown"`,
	}},
	{"B514", []byte{0xf5, 0x14, 0x08, 0x00, 0x01, 0x00, 0x00, 0x01, 0x34, 0x12, 0x00, 0x64, 0x00}, map[string]string{
		"views.0.result.fields.pressure.number": `1`, "views.0.result.fields.maximum.number": `4660`,
		"views.0.result.fields.flow.number": `1`, "views.0.result.fields.flow.raw": `[100,0]`,
		"views.0.result.fields.flow.grade": `"Hypothesis"`,
	}},
	{"B515", []byte{0xb5, 0x15, 0x00, 0x01, 36, 132, 0, 0, 0, 0, 0}, map[string]string{
		"fields.weekday.label": `"monday"`, "fields.weekday.grade": `"Hypothesis"`,
		"views.0.result.results.period0.label": `"06:00"`, "views.0.result.results.period0.raw": `[36]`,
		"views.0.result.results.period0.grade": `"Hypothesis"`, "views.1.result.results.period0.label": `"22:00"`,
	}},
	{"B51A", []byte{0xb5, 0x1a, 0x00, 0x07, 0x01}, map[string]string{
		"views.0.result.results.sequence.number": `7`, "views.0.result.results.sequence.grade": `"Hypothesis"`,
		"views.0.result.results.ack.flags.denied": `true`, "views.0.result.results.ack.raw": `[1]`,
	}},
	{"B51C", []byte{0xf5}, map[string]string{
		"candidates.0.declaration.key.variant": `"B51C"`, "candidates.0.declaration.grade": `"Hypothesis"`,
		"candidates.0.raw": `"9Q=="`,
	}},
	{"B51D", []byte{0xf5}, map[string]string{
		"candidates.0.declaration.key.variant": `"B51D"`, "candidates.0.declaration.grade": `"Hypothesis"`,
		"candidates.0.raw": `"9Q=="`,
	}},
	{"B520", []byte{0xb5, 0x20, 0x00, 0x00, 0x02, 0x10, 0x00, 0x20, 0x00, 0x30, 0x00, 0x40, 0x00, 0, 0xe8, 0x03, 0x5e, 0x01}, map[string]string{
		"views.0.result.fields.ADC.number": `512`, "views.0.result.fields.ADC.raw": `[0,2]`,
		"views.0.result.fields.ADC.grade": `"Hypothesis"`, "views.0.result.fields.temperature4.number": `4`,
	}},
	{"B521", []byte{0xb5, 0x21, 0x00, 0x01, 0x00}, map[string]string{
		"views.0.result.results.status0.flags.ready": `true`, "views.0.result.results.status0.raw": `[1]`,
		"views.0.result.results.status0.grade": `"Hypothesis"`,
	}},
	{"B522", []byte{0xb5, 0x22, 0x00, 0x05}, map[string]string{
		"views.0.result.fields.positive_flags.flags": `[true,false,true]`,
		"views.0.result.fields.positive_flags.raw":   `[5]`, "views.0.result.fields.positive_flags.grade": `"Hypothesis"`,
	}},
	{"B525", []byte{0xb5, 0x25, 0x03, 0xc4, 0x80}, map[string]string{
		"views.0.result.fields.rssi.number": `-60`, "views.0.result.fields.rssi.raw": `[196]`,
		"views.0.result.fields.rssi.grade": `"Hypothesis"`, "views.0.result.fields.quality.flags.crc_okay": `true`,
	}},
	{"B531", []byte{0xb5, 0x31, 0x02, 0x64, 0x00, 0xc8, 0x00}, map[string]string{
		"fields.minimum_raw.number": `100`, "fields.minimum_raw.raw": `"ZAA="`, "fields.minimum_raw.grade": `"Hypothesis"`,
		"views.0.result.attempt.maximum.value": `2000`, "views.0.result.interpretation_grade": `"Hypothesis"`,
	}},
}

// catalogueMethod returns the method as the namespace registers it. The method
// receives the registry, a node and a scope and no bus, so it cannot send.
func catalogueMethod(t *testing.T) func(catalogueReplyInput) VaillantCatalogueReply {
	t.Helper()
	registry := &recordingRegistry{}
	if err := DeclareVaillantCatalogueDecode(registry, semdriver.NodeRef{}, "device"); err != nil {
		t.Fatal(err)
	}
	return func(input catalogueReplyInput) VaillantCatalogueReply {
		t.Helper()
		encoded, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := registry.method(context.Background(), encoded)
		if err != nil {
			t.Fatal(err)
		}
		var reply VaillantCatalogueReply
		if err := json.Unmarshal(raw, &reply); err != nil {
			t.Fatal(err)
		}
		return reply
	}
}

// remainingInput takes the service and the operation from the synthetic reply.
// B515, B51C and B51D replies do not carry them.
func remainingInput(service string, logical []byte) catalogueReplyInput {
	secondary, err := strconv.ParseUint(strings.TrimPrefix(service, "B5"), 16, 8)
	if err != nil {
		panic(err)
	}
	input := catalogueReplyInput{Primary: 0xb5, Secondary: byte(secondary), Logical: logical}
	if len(logical) > 2 && secondary != 0x15 {
		input.Operation = logical[2]
	}
	return input
}

func decodedPath(t *testing.T, decode json.RawMessage, path string) string {
	t.Helper()
	var value any
	if err := json.Unmarshal(decode, &value); err != nil {
		t.Fatalf("decode %s: %v", decode, err)
	}
	for _, step := range strings.Split(path, ".") {
		switch node := value.(type) {
		case map[string]any:
			member, present := node[step]
			if !present {
				return "absent"
			}
			value = member
		case []any:
			index, err := strconv.Atoi(step)
			if err != nil || index >= len(node) {
				return "absent"
			}
			value = node[index]
		default:
			return "absent"
		}
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func TestRemainingCatalogueRepliesHaveFieldsGradesAndRawBytes(t *testing.T) {
	method := catalogueMethod(t)
	for _, tc := range remainingReplyCases {
		t.Run(tc.service, func(t *testing.T) {
			reply := method(remainingInput(tc.service, tc.logical))
			if !reply.Found || !bytes.Equal(reply.Raw, tc.logical) || reply.Reason != "" {
				t.Fatalf("reply found=%t raw=%x reason=%q", reply.Found, reply.Raw, reply.Reason)
			}
			for path, want := range tc.want {
				if got := decodedPath(t, reply.Decode, path); got != want {
					t.Errorf("%s = %s, want %s", path, got, want)
				}
			}
		})
	}
}

// valuedMembers lists the members that would state a value for absent bytes.
func valuedMembers(value any, path string) []string {
	var found []string
	switch node := value.(type) {
	case map[string]any:
		for name, member := range node {
			switch name {
			case "number", "value", "label", "fan_running", "raw_flag", "raw_overlay", "room_setpoint_celsius", "raw_pressure", "pressure_percent":
				if member != nil {
					found = append(found, path+"."+name)
				}
			case "declaration", "arguments", "context":
			default:
				found = append(found, valuedMembers(member, path+"."+name)...)
			}
		}
	case []any:
		for i, member := range node {
			found = append(found, valuedMembers(member, path+"."+strconv.Itoa(i))...)
		}
	}
	return found
}

func TestShortRemainingRepliesGiveRawBytesAndReasonWithoutValues(t *testing.T) {
	method := catalogueMethod(t)
	for _, tc := range remainingReplyCases {
		extent := 3
		switch tc.service {
		case "B515":
			extent = 2
		case "B51C", "B51D":
			extent = 0
		}
		for _, length := range []int{0, extent} {
			t.Run(tc.service+"/"+strconv.Itoa(length), func(t *testing.T) {
				input := remainingInput(tc.service, tc.logical)
				input.Logical = tc.logical[:length]
				reply := method(input)
				if !bytes.Equal(reply.Raw, tc.logical[:length]) || reply.Reason != replyReasonShort {
					t.Fatalf("reply raw=%x reason=%q", reply.Raw, reply.Reason)
				}
				if reply.Decode == nil {
					return
				}
				var decoded map[string]any
				if err := json.Unmarshal(reply.Decode, &decoded); err != nil {
					t.Fatal(err)
				}
				if decoded["fields"] != nil {
					t.Errorf("short reply has documented fields: %s", reply.Decode)
				}
				if values := valuedMembers(decoded["views"], "views"); len(values) != 0 {
					t.Errorf("short reply has values at %v", values)
				}
				candidates, _ := decoded["candidates"].([]any)
				for _, candidate := range candidates {
					encoded, stated := candidate.(map[string]any)["raw"].(string)
					raw, err := base64.StdEncoding.DecodeString(encoded)
					if err != nil || (stated && !bytes.Contains(input.Logical, raw)) {
						t.Fatalf("candidate bytes are not the reply's: %v", candidate)
					}
				}
			})
		}
	}
}

func TestRemainingRepliesSayWhyNoValueFollows(t *testing.T) {
	method := catalogueMethod(t)
	for _, tc := range []struct {
		name, service, reason string
		logical               []byte
	}{
		{"other service in the reply", "B505", replyReasonPrefix, []byte{0xb5, 0x06, 0x30, 0x01}},
		{"limit words with a tail", "B531", replyReasonExtent, []byte{0xb5, 0x31, 0x02, 1, 0, 2, 0, 3}},
		{"one limit word", "B531", replyReasonShort, []byte{0xb5, 0x31, 0x02, 1, 0}},
		{"a cut dictionary row", "B513", replyReasonShort, []byte{0xb5, 0x13, 0x04, 0x00, 0x00, 0x01}},
		{"buffer data below its stated length", "B50E", replyReasonShort, []byte{0xb5, 0x0e, 0x03, 0, 0, 0, 0, 8, 0, 0xaa}},
		{"buffer data above its stated length", "B50E", replyReasonExtent, []byte{0xb5, 0x0e, 0x03, 0, 0, 0, 0, 1, 0, 0xaa, 0xbb}},
		{"power byte with a tail", "B51A", replyReasonExtent, []byte{0xb5, 0x1a, 0x05, 0xff, 0x08, 0x35, 1, 2}},
		// B507 operation 06 has stated positions; no page states one for B511 operation 03.
		{"position not stated", "B511", replyReasonPosition, []byte{0xb5, 0x11, 0x03, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := remainingInput(tc.service, tc.logical)
			if tc.reason == replyReasonPrefix {
				input.Operation = 0x30
			}
			reply := method(input)
			if !bytes.Equal(reply.Raw, tc.logical) || reply.Reason != tc.reason {
				t.Fatalf("reply raw=%x reason=%q, want %q", reply.Raw, reply.Reason, tc.reason)
			}
		})
	}
}

// Each case changes one member of the request and the answer changes with it.
func TestRemainingCatalogueFollowsEveryRequestMember(t *testing.T) {
	method := catalogueMethod(t)
	outside := []byte{0xb5, 0x04, 0x16, 0x50, 0x00}
	count := func(reply VaillantCatalogueReply, member string) int {
		t.Helper()
		var decoded map[string]any
		if reply.Decode != nil {
			if err := json.Unmarshal(reply.Decode, &decoded); err != nil {
				t.Fatal(err)
			}
		}
		list, _ := decoded[member].([]any)
		return len(list)
	}
	base := method(remainingInput("B504", outside))
	if count(base, "views") != 2 || count(base, "candidates") == 0 {
		t.Fatalf("unnarrowed reply = %s", base.Decode)
	}

	for name, change := range map[string]func(*catalogueReplyInput){
		"primary":   func(in *catalogueReplyInput) { in.Primary = 0xb4 },
		"secondary": func(in *catalogueReplyInput) { in.Secondary = 0x99 },
		"operation": func(in *catalogueReplyInput) { in.Operation = 0x99 },
	} {
		input := remainingInput("B504", outside)
		change(&input)
		if reply := method(input); reply.Found || reply.Decode != nil || !bytes.Equal(reply.Raw, outside) {
			t.Errorf("changed %s still decoded: %s", name, reply.Decode)
		}
	}

	input := remainingInput("B504", outside)
	input.Variant = "outside-temperature-div256"
	if reply := method(input); count(reply, "views") != 1 || count(reply, "candidates") != 1 ||
		decodedPath(t, reply.Decode, "views.0.alternative") != `"outside-temperature-div256"` {
		t.Errorf("variant did not select: %s", reply.Decode)
	}
	for name, change := range map[string]func(*catalogueReplyInput){
		"family":    func(in *catalogueReplyInput) { in.Family = "other" },
		"direction": func(in *catalogueReplyInput) { in.Direction = "other" },
	} {
		input := remainingInput("B504", outside)
		change(&input)
		if reply := method(input); count(reply, "candidates") != 0 || count(reply, "views") != 2 {
			t.Errorf("%s did not narrow the candidates: %s", name, reply.Decode)
		}
	}

	address := remainingInput("B513", []byte{0xb5, 0x13, 0x04, 1})
	all := count(method(address), "candidates")
	register := uint32(0)
	address.Register = &register
	if one := method(address); all < 1000 || count(one, "candidates") != 1 ||
		decodedPath(t, one.Decode, "candidates.0.declaration.raw_address") != `0` {
		t.Errorf("register did not narrow %d candidates: %s", all, one.Decode)
	}

	test := remainingInput("B506", []byte{0xb5, 0x06, 0x11, 1, 2})
	without := method(test)
	selector := byte(3)
	test.Subselector = &selector
	if with := method(test); count(without, "views") != 0 || count(with, "views") != 1 ||
		decodedPath(t, with.Decode, "views.0.result.selector") != `3` {
		t.Errorf("subselector did not select the parameter: %s", with.Decode)
	}

	cascade := method(remainingInput("B505", []byte{0xb5, 0x05, 0x61, 0x03}))
	if got := decodedPath(t, cascade.Decode, "fields.cascade_error.number"); got != `1` {
		t.Errorf("cascade error = %s", got)
	}
	for _, key := range []byte{4, 5} {
		rule := []byte{0xb5, 0x0e, 0x02, 0, 0, 0, 0, 0, 0, 0, 0, 0, key, 0x34, 0x12}
		rows := method(remainingInput("B50E", rule))
		if got := decodedPath(t, rows.Decode, "candidates.0.declaration.key.selector"); got != strconv.Itoa(int(key)) {
			t.Errorf("rule value row selector = %s in %s", got, rows.Decode)
		}
	}
}

func TestLocalCataloguesAreSelectedByName(t *testing.T) {
	method := catalogueMethod(t)
	retained := []byte{1, 2, 3}
	for _, view := range []string{"appliance_information", "outdoor_module", "fan_demand", "pump_roles", "room_actions", "holiday", "legacy_timer", "tunnel"} {
		t.Run(view, func(t *testing.T) {
			input := catalogueReplyInput{Logical: retained, Local: &localCatalogueInput{View: view}}
			reply := method(input)
			if !reply.Found || !bytes.Equal(reply.Raw, retained) {
				t.Fatalf("reply = %+v", reply)
			}
			var decoded struct {
				Rows []struct {
					Grade string `json:"grade"`
				} `json:"rows"`
			}
			if err := json.Unmarshal(reply.Decode, &decoded); err != nil || len(decoded.Rows) == 0 {
				t.Fatalf("rows of %s: %v", reply.Decode, err)
			}
			for i, row := range decoded.Rows {
				if row.Grade == "" {
					t.Errorf("row %d has no grade", i)
				}
			}
			if view == "tunnel" {
				return
			}
			input.Family = "other"
			if narrowed := method(input); narrowed.Found || narrowed.Decode != nil {
				t.Errorf("family did not narrow: %s", narrowed.Decode)
			}
		})
	}
	unknown := method(catalogueReplyInput{Logical: retained, Local: &localCatalogueInput{View: "other"}})
	if unknown.Found || !reflect.DeepEqual(unknown.Raw, retained) {
		t.Fatalf("unknown view = %+v", unknown)
	}
}

// Each reply has the positions that the B504 or B506 service page states.
func TestDocumentedHeatingAndTestRepliesHaveFields(t *testing.T) {
	method := catalogueMethod(t)
	for _, tc := range []struct {
		name, service string
		operation     byte
		logical       []byte
		want          map[string]string
	}{
		{"date and time", "B504", 0x00, []byte{0xb5, 0x04, 0x00, 0x03, 0x45, 0x30, 0x12, 0x23, 0xff, 0x03, 0x26, 0x80, 0xff}, map[string]string{
			"fields.clock_state.number": `3`, "fields.second.number": `45`, "fields.month.label": `"not-set"`, "fields.month.number": `absent`,
			"fields.year.number": `26`, "fields.year.raw": `"Jg=="`, "fields.outside_temperature.value": `-0.5`, "fields.outside_temperature.grade": `"Hypothesis"`,
		}},
		{"reserved outside temperature", "B504", 0x00, []byte{0xb5, 0x04, 0x00, 0, 0, 0, 0, 0, 0, 0, 0, 0x00, 0x80}, map[string]string{
			"fields.outside_temperature.label": `"reserved"`, "fields.outside_temperature.value": `absent`, "fields.outside_temperature.raw": `"AIA="`,
		}},
		{"program period", "B504", 0x02, []byte{0xb5, 0x04, 0x02, 36, 132, 144, 145, 0, 0, 1}, map[string]string{
			"fields.start1.label": `"06:00"`, "fields.stop2.label": `absent`, "fields.start2.label": `"24:00"`, "fields.mode.number": `1`,
		}},
		{"heat demand", "B504", 0x0d, []byte{0xb5, 0x04, 0x00, 45, 1, 0x00, 0x15, 20}, map[string]string{
			"fields.desired_flow_temperature.number": `45`, "fields.temperature.value": `21`, "fields.desired_temperature.number": `20`,
		}},
		{"circuit temperatures", "B504", 0x20, []byte{0xb5, 0x04, 0x20, 90, 89, 42, 41, 0xf0, 0xff, 0x08, 0x00}, map[string]string{
			"fields.flow_setpoint.value": `45`, "fields.flow_temperature_offset.value": `-1`, "fields.room_temperature_offset.value": `0.5`,
		}},
		{"solar graphic", "B504", 0x21, []byte{0xb5, 0x04, 0x21, 90, 110, 1, 50, 60}, map[string]string{
			"fields.protection_temperature.number": `110`, "fields.current_solar_yield.number": `60`,
		}},
		{"circuit information", "B504", 0x26, []byte{0xb5, 0x04, 0x26, 2, 0x05, 0, 40, 1, 0x50, 0x01}, map[string]string{
			"fields.quick_veto_active.number": `1`, "fields.auto_on_active.number": `0`, "fields.auto_off_active.number": `1`,
			"fields.current_setpoint.value": `20`, "fields.corrected_room_temperature.value": `21`,
		}},
		{"controller inputs", "B506", 0x04, []byte{0xb5, 0x06, 0x04, 0xf0, 0xff, 0x10, 0, 0x20, 0, 0x30, 0, 0x40, 0}, map[string]string{
			"fields.vf1.value": `-1`, "fields.vf1.raw": `"8P8="`, "fields.vf1.grade": `"Hypothesis"`, "fields.sp2.value": `4`,
		}},
		{"rom check", "B506", 0x08, []byte{0xb5, 0x06, 0x08, 4, 0x34, 0x12}, map[string]string{
			"fields.check_type.number": `4`, "fields.check.raw": `"NBI="`, "fields.check.number": `absent`,
		}},
		{"heat-pump inputs", "B506", 0x0a, []byte{0xb5, 0x06, 0x0a, 0x10, 0, 0x20, 0, 0x30, 0, 0x40, 0, 0x50, 0}, map[string]string{
			"fields.compressor_ptc.value": `1`, "fields.return_temperature.value": `5`, "fields.return_temperature.unit": `"°C"`,
		}},
		{"register value", "B506", 0x17, []byte{0xb5, 0x06, 0x17, 7}, map[string]string{"fields.register_value.number": `7`}},
		{"outdoor sensors", "B506", 0x1c, []byte{0xb5, 0x06, 0x1c, 0x10, 0, 0x20, 0, 0x30, 0, 0x40, 0, 0x50, 0}, map[string]string{
			"fields.discharge_temperature.value": `1`, "fields.pipe_temperature.value": `5`,
		}},
	} {
		t.Run(tc.service+" "+tc.name, func(t *testing.T) {
			input := remainingInput(tc.service, tc.logical)
			input.Operation = tc.operation
			reply := method(input)
			if !reply.Found || reply.Reason != "" || !bytes.Equal(reply.Raw, tc.logical) {
				t.Fatalf("reply found=%t raw=%x reason=%q", reply.Found, reply.Raw, reply.Reason)
			}
			for path, want := range tc.want {
				got := decodedPath(t, reply.Decode, path)
				if got != want {
					t.Errorf("%s = %s, want %s", path, got, want)
				}
			}
		})
	}
}

// The replies have the forms that the B511 service page shows for classes 01
// and 02.
func TestHeatPumpStatusRepliesHaveCandidateFields(t *testing.T) {
	method := catalogueMethod(t)
	for _, tc := range []struct {
		name    string
		logical []byte
		want    map[string]string
	}{
		{"class 01", []byte{0xb5, 0x11, 0x01, 0x46, 0x42, 0x00, 0x80, 0xff, 0xff, 0x01, 0x20, 0xff}, map[string]string{
			"fields.flow_temperature.value": `35`, "fields.flow_temperature.raw": `"Rg=="`, "fields.flow_temperature.grade": `"Hypothesis"`,
			"fields.return_temperature.value":  `33`,
			"fields.outdoor_temperature.value": `absent`, "fields.outdoor_temperature.label": `"reserved"`, "fields.outdoor_temperature.raw": `"AIA="`,
			"fields.dhw_temperature.value": `absent`, "fields.dhw_temperature.label": `"no-value"`, "fields.dhw_temperature.raw": `"/w=="`,
			"fields.tank_temperature.value": `absent`, "fields.tank_temperature.label": `"no-value"`, "fields.tank_temperature.raw": `"/w=="`,
			"fields.flame_heating.number": `1`, "fields.flame_dhw_tapping.number": `0`, "fields.cooling_test_mode.number": `0`,
			"fields.boiler_error.number": `0`, "fields.remote_reset_screen_enabled.number": `1`,
			"fields.external_sensor_temperature.label": `"sensor-error"`, "fields.external_sensor_temperature.value": `absent`,
			"fields.external_sensor_temperature.raw": `"/w=="`,
		}},
		// The two observed class 01 replies of the service page.
		{"class 01 observed without outdoor value", []byte{0xb5, 0x11, 0x01, 0x46, 0x42, 0x00, 0x80, 0xff, 0xff, 0x01, 0x00, 0xff}, map[string]string{
			"fields.flow_temperature.value": `35`, "fields.return_temperature.value": `33`,
			"fields.outdoor_temperature.value": `absent`, "fields.outdoor_temperature.number": `absent`, "fields.outdoor_temperature.raw": `"AIA="`,
			"fields.dhw_temperature.value": `absent`, "fields.dhw_temperature.number": `absent`,
			"fields.tank_temperature.value": `absent`, "fields.tank_temperature.number": `absent`,
		}},
		{"class 01 observed without return value", []byte{0xb5, 0x11, 0x01, 0x47, 0xff, 0x00, 0x80, 0xff, 0x5f, 0x00, 0x00, 0xff}, map[string]string{
			"fields.flow_temperature.value": `35.5`, "fields.tank_temperature.value": `47.5`,
			"fields.return_temperature.value": `absent`, "fields.return_temperature.number": `absent`,
			"fields.return_temperature.label": `"no-value"`, "fields.return_temperature.raw": `"/w=="`,
			"fields.outdoor_temperature.value": `absent`, "fields.dhw_temperature.value": `absent`,
		}},
		{"class 01 external sensor", []byte{0xb5, 0x11, 0x01, 0, 0, 0, 0, 0, 0, 0, 0, 0x51}, map[string]string{
			"fields.external_sensor_temperature.value": `40.5`, "fields.external_sensor_temperature.unit": `"°C"`,
		}},
		{"class 02", []byte{0xb5, 0x11, 0x02, 0x03, 0x3c, 0x96, 0x46, 0x82, 0x78}, map[string]string{
			"fields.status_info.number": `3`, "fields.status_info.grade": `"Hypothesis"`, "fields.status_info.raw": `"Aw=="`,
			"fields.ch_setpoint_lower_limit.value": `30`, "fields.ch_setpoint_upper_limit.value": `75`,
			"fields.dhw_setpoint_lower_limit.value": `35`, "fields.dhw_setpoint_upper_limit.value": `65`, "fields.dhw_setpoint.value": `60`,
			"views.0.alternative": `"community-status02"`, "views.0.result.positions": `"unknown"`,
			"views.0.result.raw": `[3,60,150,70,130,120]`, "views.0.result.grade": `"Hypothesis"`,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply := method(remainingInput("B511", tc.logical))
			if !reply.Found || reply.Reason != "" || !bytes.Equal(reply.Raw, tc.logical) {
				t.Fatalf("reply found=%t raw=%x reason=%q", reply.Found, reply.Raw, reply.Reason)
			}
			for path, want := range tc.want {
				if got := decodedPath(t, reply.Decode, path); got != want {
					t.Errorf("%s = %s, want %s", path, got, want)
				}
			}
		})
	}
}

// Every operation with a documented layout answers a long reply with fields and
// a truncated one with the reason.
func TestEveryDocumentedLayoutOperationIsDecoded(t *testing.T) {
	method := catalogueMethod(t)
	operations := map[byte][]byte{
		0x04: {0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f,
			0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x17, 0x18, 0x19, 0x20, 0x21, 0x22, 0x23, 0x24, 0x25, 0x26, 0x27,
			0x28, 0x29, 0x2a, 0x2b, 0x2c, 0x2d, 0x2e, 0x2f, 0x30, 0x31, 0x32, 0x33, 0x34, 0x35, 0x36, 0x37},
		0x06: {0x04, 0x05, 0x06, 0x07, 0x08, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x11, 0x17, 0x1c, 0x1d, 0x1e, 0x1f, 0x20},
		0x11: {0x01, 0x02},
	}
	for secondary, list := range operations {
		for _, operation := range list {
			long := append([]byte{0xb5, secondary, operation}, make([]byte, 12)...)
			input := catalogueReplyInput{Primary: 0xb5, Secondary: secondary, Operation: operation, Logical: long}
			if reply := method(input); !reply.Found || reply.Reason != "" || decodedPath(t, reply.Decode, "fields") == "absent" {
				t.Errorf("%02x %02x: found=%t reason=%q decode=%s", secondary, operation, reply.Found, reply.Reason, reply.Decode)
			}
			input.Logical = long[:3]
			if reply := method(input); reply.Reason != replyReasonShort {
				t.Errorf("%02x %02x short: reason=%q", secondary, operation, reply.Reason)
			}
		}
	}
}

// A shorter documented form never carries values under the names of the longer
// layout.
func TestShorterHeatingReplyFormsKeepTheirOwnNames(t *testing.T) {
	method := catalogueMethod(t)
	for _, tc := range []struct {
		name      string
		operation byte
		logical   []byte
		reason    string
		want      map[string]string
	}{
		{"8-byte date and time", 0x00, []byte{0xb5, 0x04, 0x00, 0x01, 0x12, 0x34, 0x23, 0x11, 0x26, 0x80, 0x07}, "", map[string]string{
			"fields.clock_state.number": `1`, "fields.hour.number": `12`, "fields.minute.number": `34`, "fields.day.number": `23`,
			"fields.month.number": `11`, "fields.year.number": `26`, "fields.outside_temperature.value": `7.5`,
			"fields.second": `absent`, "fields.weekday": `absent`,
		}},
		{"cut date and time", 0x00, []byte{0xb5, 0x04, 0x00, 1, 0x12, 0x34, 0x23, 0x11}, replyReasonShort, map[string]string{"fields": `absent`}},
		{"9-byte date and time", 0x00, []byte{0xb5, 0x04, 0x00, 1, 2, 3, 4, 5, 6, 7, 8, 9}, replyReasonShort, map[string]string{"fields": `absent`}},
		{"5-byte parameters", 0x09, []byte{0xb5, 0x04, 0x09, 1, 2, 3, 4, 5}, replyReasonPosition, map[string]string{"fields": `absent`}},
		{"cut parameters", 0x09, []byte{0xb5, 0x04, 0x09, 1, 2, 3}, replyReasonShort, map[string]string{"fields": `absent`}},
		{"1-byte status", 0x0d, []byte{0xb5, 0x04, 0x0d, 1}, replyReasonPosition, map[string]string{"fields": `absent`}},
		{"cut heat demand", 0x0d, []byte{0xb5, 0x04, 0x00, 45, 1}, replyReasonShort, map[string]string{"fields": `absent`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := remainingInput("B504", tc.logical)
			input.Operation = tc.operation
			reply := method(input)
			if !bytes.Equal(reply.Raw, tc.logical) || reply.Reason != tc.reason {
				t.Fatalf("reply raw=%x reason=%q, want %q", reply.Raw, reply.Reason, tc.reason)
			}
			if reply.Decode == nil {
				reply.Decode = json.RawMessage(`{}`)
			}
			for path, want := range tc.want {
				if got := decodedPath(t, reply.Decode, path); got != want {
					t.Errorf("%s = %s, want %s", path, got, want)
				}
			}
		})
	}
}

// Only the 11-byte reply that echoes day and channel names its timer bytes.
func TestOtherTimerReplyExtentsCarryNoEchoFormValues(t *testing.T) {
	method := catalogueMethod(t)
	for _, tc := range []struct {
		name, reason string
		logical      []byte
	}{
		{"cut reply", replyReasonShort, []byte{0xb5, 0x15, 0x00, 0x01, 36, 132}},
		{"template form", replyReasonPosition, []byte{0xb5, 0x15, 36, 132, 0, 0, 0, 0, 1}},
		{"template form with ignored byte", replyReasonPosition, []byte{0xb5, 0x15, 0xff, 36, 132, 0, 0, 0, 0, 1}},
		{"longer reply", replyReasonExtent, []byte{0xb5, 0x15, 0x00, 0x01, 36, 132, 0, 0, 0, 0, 1, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply := method(remainingInput("B515", tc.logical))
			if !reply.Found || !bytes.Equal(reply.Raw, tc.logical) || reply.Reason != tc.reason {
				t.Fatalf("reply found=%t raw=%x reason=%q, want %q", reply.Found, reply.Raw, reply.Reason, tc.reason)
			}
			for _, member := range []string{"fields", "views"} {
				if got := decodedPath(t, reply.Decode, member); got != "absent" {
					t.Errorf("%s = %s", member, got)
				}
			}
		})
	}
}
