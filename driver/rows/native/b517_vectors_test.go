package native

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"testing"

	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestVaillantCatalogueDecodeTunnel(t *testing.T) {
	for _, tc := range []struct {
		logical     []byte
		grade, data string
	}{
		{[]byte{0xb5, 0x18, 0x80}, "Hypothesis", `"gA=="`},
		{[]byte{0xb5, 0x18}, "Hypothesis", `""`},
		{[]byte{0xb5, 0x17}, "Unknown", ""},
		{[]byte{0xb5}, "Unknown", ""},
	} {
		reply, err := DecodeVaillantCatalogue(0xb5, 0x17, 0, tc.logical)
		if err != nil || !reply.Found || !bytes.Equal(reply.Raw, tc.logical) {
			t.Fatalf("decode %x = %+v, %v", tc.logical, reply, err)
		}
		var view struct {
			Grade string
			Data  json.RawMessage
		}
		if err := json.Unmarshal(reply.Decode, &view); err != nil || view.Grade != tc.grade || string(view.Data) != tc.data {
			t.Fatalf("decode %x = %s, %v", tc.logical, reply.Decode, err)
		}
	}
}

func TestVaillantCatalogueDecodeB517LocalGuard(t *testing.T) {
	registry := &recordingRegistry{}
	if err := DeclareB517LocalGuardDecode(registry, semdriver.NodeRef{}, "device"); err != nil {
		t.Fatal(err)
	}
	input := []byte(`{
        "context":{"primary":181,"secondary":23,"direction":"local","view":"adaptation-guard",
            "family":"synthetic-family","variant":"synthetic-variant"},
        "fields":{"request":[181,23],"input":[181,24,0,0,4,0,0,0,0,0]},
        "arguments":{"ready_state":3,"final_option":2,"received_length":10}
    }`)
	decoded, err := registry.method(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		State, Physical string
		Qualified       bool
		Raw             struct{ Fields map[string][]int }
		Results         map[string]struct {
			Grade string
			Flags struct{ Value bool }
		}
	}
	if err := json.Unmarshal(decoded, &result); err != nil {
		t.Fatal(err)
	}
	eligible := result.Results["eligible"]
	if result.State != "complete" || result.Physical != "Unknown" || result.Qualified ||
		!eligible.Flags.Value || eligible.Grade != "Hypothesis" ||
		!slices.Equal(result.Raw.Fields["input"], []int{181, 24, 0, 0, 4, 0, 0, 0, 0, 0}) {
		t.Fatalf("guard = %s", decoded)
	}
}
