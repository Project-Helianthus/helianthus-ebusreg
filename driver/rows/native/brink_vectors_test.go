package native

import (
	"testing"

	brinkcat "github.com/Project-Helianthus/helianthus-ebusreg/catalog/brink"
)

func TestEbusVendorBrink(t *testing.T) {
	p := requireVendor(t, "Brink", "brink")
	sensor := VendorCommand{0x40, 0x22}
	params := map[string]any{"source": 0x31, "id": 1}
	requireVendorRequest(t, p, sensor, false, params, []byte{1})
	reply, err := p.RetainReply(sensor, vendorFrame(sensor, []byte{2, 0}), params)
	if err != nil {
		t.Fatal(err)
	}
	value, ok := reply.Value.(brinkcat.Reading)
	if !ok || !value.Known || value.Name != "fan_mode" || value.Value != 2 {
		t.Fatalf("sensor reply = %+v", reply)
	}
	if _, err := p.RetainReply(sensor, vendorFrame(sensor, nil), params); err == nil {
		t.Fatal("short sensor reply decoded")
	}
	history := VendorCommand{0x40, 0x90}
	requireVendorRequest(t, p, history, false, params, []byte{0})
	diagnostic, err := p.RetainReply(history, vendorFrame(history, []byte{3, 4, 5}), params)
	if err != nil || diagnostic.Level != "unresolved_reply" {
		t.Fatalf("diagnostic = %+v, err %v", diagnostic, err)
	}
	requireVendorRequest(t, p, VendorCommand{0x40, 0xa1}, true, map[string]any{"source": 0x31, "mode": 2}, []byte{0, 2})
	if _, err := p.Request(sensor, true, params); err == nil {
		t.Fatal("sensor read was accepted as a write")
	}
	checkVendorNamespace(t, p, []VendorObservation{reply, diagnostic})
}
