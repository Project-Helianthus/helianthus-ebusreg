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
