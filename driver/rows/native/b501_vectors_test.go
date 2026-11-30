package native

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestVaillantCatalogueDecodeLegacySequence(t *testing.T) {
	for _, v := range []struct {
		secondary byte
		role      string
	}{
		{0x01, "positive-status"},
		{0x02, "return-data"},
	} {
		raw := []byte{0xff, 0}
		got, err := DecodeVaillantCatalogue(0xb5, v.secondary, 0, raw)
		if err != nil || !got.Found || !bytes.Equal(got.Raw, raw) {
			t.Fatalf("legacy reply = %+v, err %v", got, err)
		}
		var row struct {
			Role  string `json:"service_role"`
			Grade string `json:"candidate_grade"`
		}
		if err := json.Unmarshal(got.Decode, &row); err != nil || row.Role != v.role || row.Grade != "Hypothesis" {
			t.Fatalf("legacy row = %+v, err %v", row, err)
		}
	}
}
