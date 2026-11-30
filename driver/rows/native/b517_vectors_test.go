package native

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestVaillantCatalogueDecodeTunnel(t *testing.T) {
	for _, tc := range []struct {
		logical     []byte
		grade, data string
	}{
		{[]byte{0xb5, 0x18, 0x80}, "Hypothesis", `"gA=="`},
		{[]byte{0xb5, 0x18}, "Hypothesis", `""`},
		{[]byte{0xb5, 0x17}, "Unknown", ""},
		{[]byte{0xb5}, "Unknown", ""},
	} {
		reply, err := DecodeVaillantCatalogue(0xb5, 0x17, 0, tc.logical)
		if err != nil || !reply.Found || !bytes.Equal(reply.Raw, tc.logical) {
			t.Fatalf("decode %x = %+v, %v", tc.logical, reply, err)
		}
		var view struct {
			Grade string
			Data  json.RawMessage
		}
		if err := json.Unmarshal(reply.Decode, &view); err != nil || view.Grade != tc.grade || string(view.Data) != tc.data {
			t.Fatalf("decode %x = %s, %v", tc.logical, reply.Decode, err)
		}
	}
}
