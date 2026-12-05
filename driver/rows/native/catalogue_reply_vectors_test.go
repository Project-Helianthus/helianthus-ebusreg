package native

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestVaillantCatalogueDecodeHistoryAndEnergy(t *testing.T) {
	registry := &recordingRegistry{}
	if err := DeclareVaillantCatalogueDecode(registry, semdriver.NodeRef{}, "device"); err != nil {
		t.Fatal(err)
	}
	category, unknown, load, other := byte(2), byte(0xff), byte(0x31), byte(0)
	for _, tc := range []struct {
		name        string
		logical     []byte
		subselector *byte
		found       bool
		field       string
		value       string
		absent      string
	}{
		{"history empty", []byte{0xb5, 3, 1, 0, 255, 255, 255, 255, 255, 255, 255}, &category, true, "state", `"no-item"`, ""},
		{"history short", []byte{0xb5, 3, 1, 0}, &category, true, "state", `"unknown-branch"`, ""},
		{"known category", []byte{0xb5, 3, 0, 1, 0, 255, 255, 2, 0, 255, 255, 255, 255}, &category, true, "codes", "[1,2]", ""},
		{"unknown category", []byte{0xb5, 3, 0, 1, 0}, &unknown, true, "grade", `"Unknown"`, "codes"},
		{"reset candidate feedback", []byte{0xb5, 3, 6, 2}, nil, true, "label", `"limit-reached"`, "value"},
		{"unknown reset feedback", []byte{0xb5, 3, 6, 0xff}, nil, true, "grade", `"Hypothesis"`, "label"},
		{"error buffer feedback", []byte{0xb5, 3, 7, 1}, nil, true, "label", `"accepted"`, "flags"},
		{"short error buffer feedback", []byte{0xb5, 3, 7}, nil, true, "grade", `"Hypothesis"`, "feedback"},
		{"unsupported feedback operation", []byte{0xb5, 3, 5, 1}, nil, false, "", "", ""},
		{"signed load", []byte{0xb5, 7, 9, 0x80}, &load, true, "percent", "-64", ""},
		{"short load", []byte{0xb5, 7, 9}, &load, true, "grade", `"Hypothesis"`, "percent"},
		{"opaque load neighbor", []byte{0xb5, 7, 9, 0x80}, &other, false, "", "", ""},
		{"statistics", []byte{0xb5, 0x16, 0x10, 2, 0, 0, 3, 4, 0, 0, 0, 0x50, 0xc3, 0x47, 0xaa}, nil, true, "value_kwh", "100", ""},
		{"refused statistics", []byte{0xb5, 0x16, 0x10, 0x12, 0, 0, 3, 4, 0, 0, 0, 0x50, 0xc3, 0x47}, nil, true, "grade", `"Hypothesis"`, "period"},
		{"statistics unqualified period", []byte{0xb5, 0x16, 0x10, 0x0a, 0, 0, 3, 4, 0, 0, 0, 0x50, 0xc3, 0x47}, nil, true, "grade", `"Hypothesis"`, "period"},
		{"statistics padding", []byte{0xb5, 0x16, 0x10, 2, 0, 0, 3, 4, 0, 0, 0, 0x50, 0xc3, 0x47, 0xaa}, nil, true, "residual", `"qg=="`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input, err := json.Marshal(catalogueReplyInput{
				Primary: tc.logical[0], Secondary: tc.logical[1], Operation: tc.logical[2],
				Subselector: tc.subselector, Logical: tc.logical,
			})
			if err != nil {
				t.Fatal(err)
			}
			raw, err := registry.method(context.Background(), input)
			if err != nil {
				t.Fatal(err)
			}
			var reply VaillantCatalogueReply
			if err := json.Unmarshal(raw, &reply); err != nil || reply.Found != tc.found || !bytes.Equal(reply.Raw, tc.logical) {
				t.Fatalf("reply = %s, %v", raw, err)
			}
			if !tc.found {
				if reply.Decode != nil {
					t.Fatalf("unexpected decode %s", reply.Decode)
				}
				return
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(reply.Decode, &fields); err != nil ||
				string(fields[tc.field]) != tc.value || fields[tc.absent] != nil {
				t.Fatalf("decode = %s, %v", reply.Decode, err)
			}
		})
	}
}
