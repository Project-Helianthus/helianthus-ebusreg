package native

import (
	"bytes"
	"testing"

	weishauptcat "github.com/Project-Helianthus/helianthus-ebusreg/catalog/weishaupt"
)

func TestEbusVendorKromschroeder(t *testing.T) {
	p := requireVendor(t, "0x50", "kromschroeder")
	read, write := VendorCommand{0x50, 0x00}, VendorCommand{0x50, 0x01}
	params := map[string]any{"source": 0x31, "id": []byte{0x58, 1, 4}, "value": []byte{7}}
	requireVendorRequest(t, p, read, false, params, []byte{0x58, 1, 4})
	requireVendorRequest(t, p, write, true, params, []byte{0x58, 1, 4, 7})
	reply, err := p.RetainReply(read, vendorFrame(write, []byte{8}), params)
	if err != nil {
		t.Fatal(err)
	}
	value, ok := reply.Value.(weishauptcat.Field)
	if !ok || !bytes.Equal(value.Value.([]byte), []byte{8}) {
		t.Fatalf("memory reply = %+v", reply)
	}
	if _, err := p.RetainReply(read, vendorFrame(read, []byte{8}), params); err == nil {
		t.Fatal("request pair accepted as a reply")
	}
	snapshot := []VendorObservation{reply}
	for _, secondary := range []byte{0x02, 0x03} {
		command := VendorCommand{0x09, secondary}
		observation, found, err := p.Observe(vendorFrame(command, []byte{0xaa}))
		if err != nil || !found || observation.Level != "declared_passive" || observation.Value != nil || !bytes.Equal(observation.Raw, []byte{0xaa}) {
			t.Fatalf("passive observation = %+v, found %v, err %v", observation, found, err)
		}
		for _, write := range []bool{false, true} {
			if _, err := p.Request(command, write, params); err == nil {
				t.Fatalf("passive 09/%02x built a request", secondary)
			}
		}
		snapshot = append(snapshot, observation)
	}
	checkVendorNamespace(t, p, snapshot)
}
