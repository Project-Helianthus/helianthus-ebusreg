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
		s1, s2 := view.Fields["S1"], view.Fields["S2"]
		if view.State != "Hypothesis" || s1.Label != "replacement" || s1.Number != nil ||
			s2.Number == nil || *s2.Number != 1 || view.Fields["statusS1"].Label != want {
			t.Fatalf("view %s = %+v", selector, view)
		}
	}
	neighbour, err := DecodeVaillantCatalogue(0xb5, 0x23, 2, raw)
	if err != nil || neighbour.Found || neighbour.Decode != nil {
		t.Fatalf("neighbour operation = %+v, err %v", neighbour, err)
	}
}
