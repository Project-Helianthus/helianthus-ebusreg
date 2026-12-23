package native

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestVaillantCatalogueDecodeLocalBudget(t *testing.T) {
	payload := make([]byte, 1025)
	for i := range payload {
		payload[i] = byte(i*17 + 3)
	}
	for _, tc := range []struct {
		name string
		view string
		caps []int
	}{
		{"grouped", "grouped_1024", []int{206, 206, 206, 206, 200}},
		{"single", "single_205", []int{205}},
		{"unknown", "other", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply := callLocalCatalogue(t, payload, `"local":{"view":"b51b_budget","procedure":"`+tc.view+`"}`)
			var plan struct {
				Procedure   string   `json:"procedure"`
				Outcome     string   `json:"outcome"`
				Reason      string   `json:"reason"`
				Grade       string   `json:"grade"`
				NativeGrade string   `json:"native_grade"`
				Chunks      [][]byte `json:"chunks"`
				Consumed    int      `json:"consumed"`
				Unplanned   int      `json:"unplanned"`
			}
			if err := json.Unmarshal(reply.Decode, &plan); err != nil {
				t.Fatal(err)
			}
			if !reply.Found || plan.Procedure != tc.view || plan.Grade != "Proven" || plan.NativeGrade != "Unknown" ||
				len(plan.Chunks) != len(tc.caps) {
				t.Fatalf("budget = %s", reply.Decode)
			}
			var consumed int
			for i, size := range tc.caps {
				if !bytes.Equal(plan.Chunks[i], payload[consumed:consumed+size]) {
					t.Fatalf("budget chunk %d = %x", i, plan.Chunks[i])
				}
				consumed += size
			}
			if plan.Consumed != consumed || plan.Unplanned != len(payload)-consumed {
				t.Fatalf("budget = %s", reply.Decode)
			}
			if tc.caps == nil {
				if plan.Outcome != "rejected" || plan.Reason != "unknown_procedure" {
					t.Fatalf("budget = %s", reply.Decode)
				}
			} else if plan.Outcome != "planned" {
				t.Fatalf("budget = %s", reply.Decode)
			}
		})
	}
	for _, tc := range []struct {
		name, selection, outcome, field, value, grade string
	}{
		{"default checksum", `"view":"b51b_checksum","start":0,"length":9`, "checksum", "value", "10673", "Hypothesis"},
		{"explicit zero", `"view":"b51b_checksum","start":0,"length":9,"initial":0`, "checksum", "value", "12739", "Hypothesis"},
		{"checksum span", `"view":"b51b_checksum","start":1,"length":8`, "checksum", "value", "8156", "Hypothesis"},
		{"invalid span", `"view":"b51b_checksum","start":1,"length":9`, "rejected", "value", "", "Hypothesis"},
		{"accepted chunk", `"view":"b51b_progress","prior":10,"accepted":true,"actual":17`, "advanced", "next", "27", "Hypothesis"},
		{"rejected chunk", `"view":"b51b_progress","prior":18446744073709551615,"accepted":false,"actual":1`, "unchanged", "next", "18446744073709551615", "Hypothesis"},
		{"progress overflow", `"view":"b51b_progress","prior":18446744073709551615,"accepted":true,"actual":1`, "rejected", "last_known_good", "18446744073709551615", "Hypothesis"},
		{"negative actual", `"view":"b51b_progress","prior":10,"accepted":false,"actual":-1`, "rejected", "last_known_good", "10", "Hypothesis"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply := callLocalCatalogue(t, []byte("123456789"), `"local":{`+tc.selection+`}`)
			assertLocalCatalogueFields(t, reply, map[string]string{
				"outcome": `"` + tc.outcome + `"`, "grade": `"` + tc.grade + `"`,
				"native_grade": `"Unknown"`, tc.field: tc.value,
			})
		})
	}
}

func TestVaillantCatalogueDecodeSimulatorADC(t *testing.T) {
	logical := []byte{0xb5, 0x20, 0x00, 0x34, 0x12, 0x00, 0x0c, 0xff, 0xff,
		0, 0, 0x10, 0, 0xaa, 0x34, 0x01, 4, 0}
	selection := `"local":{"view":"simulator_adc_positive"}`
	t.Run("positive logical fields", func(t *testing.T) {
		reply := callLocalCatalogue(t, logical, selection)
		assertLocalCatalogueFields(t, reply, map[string]string{
			"grade": `"Hypothesis"`, "representation_grade": `"Proven"`, "physical_qualification": `"Unknown"`,
		})
		var decoded struct {
			Fields map[string]struct {
				Raw      []byte   `json:"raw"`
				RawValue int      `json:"raw_value"`
				Value    *float64 `json:"value"`
				Unit     string   `json:"unit"`
				Grade    string   `json:"grade"`
			} `json:"fields"`
		}
		if err := json.Unmarshal(reply.Decode, &decoded); err != nil {
			t.Fatal(err)
		}
		for _, want := range []struct {
			name        string
			lo, hi, raw int
			value       float64
			unit        string
		}{
			{"ADC", 3, 5, 0x1234, 0x1234, ""},
			{"temperature1", 5, 7, 3072, 192, "degrees_C"},
			{"temperature2", 7, 9, -1, -0.0625, "degrees_C"},
			{"temperature3", 9, 11, 0, 0, "degrees_C"},
			{"temperature4", 11, 13, 16, 1, "degrees_C"},
			{"unknown13", 13, 14, 0xaa, 0, ""},
			{"impeller", 14, 16, 308, 308, "Hz"},
			{"vortex", 16, 18, 4, 4, "Hz"},
		} {
			got := decoded.Fields[want.name]
			if !bytes.Equal(got.Raw, logical[want.lo:want.hi]) || got.RawValue != want.raw ||
				got.Unit != want.unit || got.Grade != "Hypothesis" {
				t.Fatalf("%s = %+v in %s", want.name, got, reply.Decode)
			}
			if want.name == "unknown13" {
				if got.Value != nil {
					t.Fatalf("unknown13 has an interpreted value: %s", reply.Decode)
				}
			} else if got.Value == nil || *got.Value != want.value {
				t.Fatalf("%s value = %s", want.name, reply.Decode)
			}
		}
		if len(decoded.Fields) != 8 {
			t.Fatalf("fields = %s", reply.Decode)
		}
	})
	for _, tc := range []struct {
		name string
		sel  string
		raw  []byte
	}{
		{"other operation", selection, append([]byte{0xb5, 0x20, 1}, logical[3:]...)},
		{"short logical object", selection, logical[:17]},
		{"negative alternative", `"local":{"view":"simulator_adc_negative"}`, logical},
		{"B51B CRC reply has no budget selection", `"primary":181,"secondary":27,"operation":11`, []byte{0xb5, 0x1b, 0x0b, 0x34, 0x12}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply := callLocalCatalogue(t, tc.raw, tc.sel)
			if reply.Found || reply.Decode != nil {
				t.Fatalf("unexpected decode = %s", reply.Decode)
			}
		})
	}
	// Without a local selection the B520 reply has its catalogue view and not
	// the simulator projection.
	t.Run("no local selection", func(t *testing.T) {
		reply := callLocalCatalogue(t, logical, `"primary":181,"secondary":32,"operation":0`)
		if !reply.Found || bytes.Contains(reply.Decode, []byte(`"representation_grade"`)) ||
			bytes.Contains(reply.Decode, []byte(`"unknown13"`)) {
			t.Fatalf("unexpected decode = %s", reply.Decode)
		}
	})
}

func callLocalCatalogue(t *testing.T, logical []byte, selection string) VaillantCatalogueReply {
	t.Helper()
	registry := &recordingRegistry{}
	if err := DeclareVaillantCatalogueDecode(registry, semdriver.NodeRef{}, "device"); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(logical)
	if err != nil {
		t.Fatal(err)
	}
	input := []byte(`{"logical":` + string(raw) + "," + selection + "}")
	output, err := registry.method(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	var reply VaillantCatalogueReply
	if err := json.Unmarshal(output, &reply); err != nil || !bytes.Equal(reply.Raw, logical) {
		t.Fatalf("reply = %s, err = %v", output, err)
	}
	return reply
}

func assertLocalCatalogueFields(t *testing.T, reply VaillantCatalogueReply, want map[string]string) {
	t.Helper()
	var fields map[string]json.RawMessage
	if !reply.Found {
		t.Fatalf("catalogue projection not found for %x", reply.Raw)
	}
	if err := json.Unmarshal(reply.Decode, &fields); err != nil {
		t.Fatal(err)
	}
	for key, value := range want {
		if string(fields[key]) != value {
			t.Fatalf("%s = %s, want %s in %s", key, fields[key], value, reply.Decode)
		}
	}
}
