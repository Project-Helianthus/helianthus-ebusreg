package native

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestVaillantCatalogueDecodeModuleSensorAlternatives(t *testing.T) {
	raw := []byte{0xc9, 0x21, 7, 0, 0x80, 0x10, 0, 0xf0, 0xff, 0, 0, 0, 0, 0, 0, 0xff, 0, 0}
	got, err := DecodeVaillantCatalogue(0xb5, 0x23, 3, raw)
	if err != nil || !got.Found || !bytes.Equal(got.Raw, raw) {
		t.Fatalf("module reply = %+v, err %v", got, err)
	}
	var views map[string]struct {
		State  string `json:"state"`
		Fields map[string]struct {
			Label  string   `json:"label"`
			Number *float64 `json:"number"`
		} `json:"fields"`
	}
	if err := json.Unmarshal(got.Decode, &views); err != nil {
		t.Fatal(err)
	}
	for selector, want := range map[string]string{
		"status-zero-valid": "valid-value", "status-zero-valid-or-low": "valid-value-or-low-level",
	} {
		view := views[selector]
		replacementSensor, numericSensor := view.Fields["S1"], view.Fields["S2"]
		if view.State != "Hypothesis" || replacementSensor.Label != "replacement" || replacementSensor.Number != nil ||
			numericSensor.Number == nil || *numericSensor.Number != 1 || view.Fields["statusS1"].Label != want {
			t.Fatalf("view %s = %+v", selector, view)
		}
	}
	neighbour, err := DecodeVaillantCatalogue(0xb5, 0x23, 2, raw)
	if err != nil || neighbour.Found || neighbour.Decode != nil {
		t.Fatalf("neighbour operation = %+v, err %v", neighbour, err)
	}
}

func TestVaillantCatalogueDecodeModuleWriteReplies(t *testing.T) {
	long := []byte{1, 0}
	reply, err := DecodeVaillantCatalogue(0xb5, 0x23, 1, long)
	if err != nil || reply.Found || !bytes.Equal(reply.Raw, long) || reply.Decode != nil {
		t.Fatalf("unsupported relay feedback width: %+v, %v", reply, err)
	}
	for _, tc := range []struct {
		operation           byte
		raw                 []byte
		field, label, state string
	}{
		{1, []byte{1}, "feedback", "accepted", "complete"},
		{5, []byte{0}, "feedback", "rejected-or-unsupported", "complete"},
		{2, []byte{1, 0xec}, "movement", "closing", "complete"},
		{2, []byte{1}, "movement", "", "partial"},
	} {
		reply, err := DecodeVaillantCatalogue(0xb5, 0x23, tc.operation, tc.raw)
		if err != nil || !reply.Found || !bytes.Equal(reply.Raw, tc.raw) {
			t.Errorf("operation %d: %+v, %v", tc.operation, reply, err)
			continue
		}
		var result struct {
			State  string
			Fields map[string]struct{ Grade, Label string }
		}
		if err := json.Unmarshal(reply.Decode, &result); err != nil || result.State != tc.state ||
			result.Fields[tc.field].Grade != "Hypothesis" || result.Fields[tc.field].Label != tc.label {
			t.Errorf("operation %d decoded %s, %v", tc.operation, reply.Decode, err)
		}
	}
}
