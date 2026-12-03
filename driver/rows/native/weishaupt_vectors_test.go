package native

import (
	"testing"

	weishauptcat "github.com/Project-Helianthus/helianthus-ebusreg/catalog/weishaupt"
)

func TestEbusVendorWeishaupt(t *testing.T) {
	p := requireVendor(t, "0x10", "weishaupt")
	command := VendorCommand{0x09, 0x00}
	params := map[string]any{"source": 0x31, "address": 0xf484}
	requireVendorRequest(t, p, command, false, params, []byte{0x84, 0xf4, 2})
	reply, err := p.RetainReply(command, vendorFrame(command, []byte{0xf4, 1}), params)
	if err != nil {
		t.Fatal(err)
	}
	field, ok := reply.Value.(weishauptcat.Field)
	if !ok || field.Value != 50.0 || field.Unit != "C" {
		t.Fatalf("RAM reply = %+v", reply)
	}
	datetime := VendorCommand{0x07, 0x00}
	observation, found, err := p.Observe(vendorFrame(datetime, []byte{0, 10, 0x59, 0, 0x23, 1, 1, 1, 0x25}))
	if err != nil || !found || observation.Value == nil {
		t.Fatalf("date/time = %+v, found %v, err %v", observation, found, err)
	}
	if _, _, err := p.Observe(vendorFrame(datetime, []byte{1})); err == nil {
		t.Fatal("short date/time frame decoded")
	}
	if _, err := p.Request(command, true, params); err == nil {
		t.Fatal("RAM read was accepted as a write")
	}
	checkVendorNamespace(t, p, []VendorObservation{reply, observation})
}
