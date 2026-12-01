package native

import (
	"bytes"
	"encoding/json"
	"testing"

	catalogvaillant "github.com/Project-Helianthus/helianthus-ebusreg/catalog/vaillant"
)

func TestVaillantCatalogueDecodeHeatPumpDHW(t *testing.T) {
	raw := []byte{0xb5, 0x12, 6, 4, 100, 80, 0xff}
	got, err := DecodeVaillantCatalogue(0xb5, 0x12, 6, raw)
	if err != nil || !got.Found || !bytes.Equal(got.Raw, raw) {
		t.Fatalf("DHW reply = %+v, err %v", got, err)
	}
	var view catalogvaillant.B512DHWViewResult
	if err := json.Unmarshal(got.Decode, &view); err != nil {
		t.Fatal(err)
	}
	p := view.B512DHWViewPositive
	if !view.B512DHWViewComplete || view.B512DHWViewFieldGrade != "Hypothesis" ||
		p == nil || p.B512DHWViewSetpoint.B512DHWViewValue != 50 ||
		p.B512DHWViewAdjustment.B512DHWViewValue != -1 || !*p.B512DHWViewReady {
		t.Fatalf("DHW view = %s", got.Decode)
	}

	short, err := DecodeVaillantCatalogue(0xb5, 0x12, 6, raw[:4])
	if err != nil || !short.Found || !bytes.Contains(short.Decode, []byte(`"complete":false`)) ||
		!bytes.Contains(short.Decode, []byte(`"setpoint":null`)) {
		t.Fatalf("short DHW view = %s, err %v", short.Decode, err)
	}
}

func TestVaillantCatalogueDecodeHeatPumpPowerAndStepper(t *testing.T) {
	for _, vector := range []struct {
		operation byte
		body      []byte
		state     string
		field     string
		expected  string
	}{
		{7, []byte{255, 250}, "complete", "minimum_power", `"number":125`},
		{7, []byte{3, 251}, "complete", "minimum_power", `"candidate_domain":false`},
		{7, []byte{3}, "partial", "minimum_power", `"state":"incomplete"`},
		{8, []byte{0xf0, 0xff, 0}, "complete", "setpoint", `"number":-1`},
		{8, []byte{0xf0}, "partial", "setpoint", `"raw":[240]`},
		{9, []byte{0xff}, "complete", "release", `"raw":[255]`},
		{0x0a, nil, "", "", ""},
	} {
		logical := append([]byte{0xb5, 0x12, vector.operation}, vector.body...)
		reply, err := DecodeVaillantCatalogue(0xb5, 0x12, vector.operation, logical)
		if err != nil || reply.Found != (vector.state != "") || !bytes.Equal(reply.Raw, logical) {
			t.Errorf("reply for %x = %+v, %v", logical, reply, err)
			continue
		}
		if !reply.Found {
			continue
		}
		var result struct {
			State    string                     `json:"state"`
			Grade    string                     `json:"grade"`
			Physical string                     `json:"physical"`
			Results  map[string]json.RawMessage `json:"results"`
		}
		if err := json.Unmarshal(reply.Decode, &result); err != nil || result.State != vector.state ||
			result.Grade != "Hypothesis" || result.Physical != "Unknown" ||
			!bytes.Contains(result.Results[vector.field], []byte(vector.expected)) {
			t.Errorf("decode for %x = %s, %v", logical, reply.Decode, err)
		}
	}
}
