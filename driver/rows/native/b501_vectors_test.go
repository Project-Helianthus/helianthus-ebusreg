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

func TestVaillantCatalogueDecodeLegacySynchronization(t *testing.T) {
	raw := []byte{0xb5, 2, 0}
	for _, secondary := range []byte{1, 2} {
		got, err := DecodeVaillantCatalogue(0xb5, secondary, 0, raw)
		if err != nil || !got.Found || !bytes.Equal(got.Raw, raw) {
			t.Fatalf("legacy reply for service %02x = %+v, err %v", secondary, got, err)
		}
		var view struct {
			Sequence *struct {
				Required        bool            `json:"synchronization_required"`
				Token           json.RawMessage `json:"synchronization_token"`
				Minimum         int             `json:"timeout_cooldown_min_ms"`
				Event           string          `json:"cooldown_event"`
				SuccessCooldown bool            `json:"success_cooldown_required"`
				StatusService   string          `json:"positive_status_service"`
				ReturnService   string          `json:"return_data_service"`
				StatusIsReturn  bool            `json:"status_is_return_data"`
			} `json:"sequence"`
		}
		if err := json.Unmarshal(got.Decode, &view); err != nil {
			t.Fatal(err)
		}
		if secondary == 2 {
			if view.Sequence != nil {
				t.Fatalf("independent return data inherited sequencing metadata: %s", got.Decode)
			}
			continue
		}
		seq := view.Sequence
		if seq == nil || !seq.Required || string(seq.Token) != "null" ||
			seq.Minimum != 3500 || seq.Event != "timeout" || seq.SuccessCooldown ||
			seq.StatusService != "B501" || seq.ReturnService != "B502" || seq.StatusIsReturn {
			t.Fatalf("legacy sequencing evidence = %s", got.Decode)
		}
	}
}
