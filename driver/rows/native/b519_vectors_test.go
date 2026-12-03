package native

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"testing"

	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestVaillantCatalogueDecodeB519(t *testing.T) {
	registry := &recordingRegistry{}
	if err := DeclareVaillantCatalogueDecode(registry, semdriver.NodeRef{}, "device"); err != nil {
		t.Fatal(err)
	}
	if err := registry.spec.Validate(); err != nil || registry.spec.Local != "decode_vaillant_catalogue" {
		t.Fatalf("method spec = %+v, err = %v", registry.spec, err)
	}
	for _, tc := range []struct {
		name      string
		secondary byte
		operation byte
		logical   []byte
		found     bool
		grade     string
		field     string
		want      []int
	}{
		{"opaque reply", 0x19, 3, []byte{0, 1, 2, 3, 4}, true, "Hypothesis", "opaque", []int{3, 4}},
		{"prefix only", 0x19, 6, []byte{0, 1, 2}, true, "Hypothesis", "form", []int{0, 1, 2}},
		{"short reply", 0x19, 0xaa, []byte{0, 1}, true, "partial", "logical_prefix", []int{0, 1}},
		{"neighbour operation", 0x19, 4, []byte{0, 1, 2, 3}, true, "Unknown", "", nil},
		{"unhandled service", 0xff, 3, []byte{0, 1, 2}, false, "", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := bytes.Clone(tc.logical)
			got, err := DecodeVaillantCatalogue(0xb5, tc.secondary, tc.operation, input)
			input[0] = 0xff
			if err != nil {
				t.Fatal(err)
			}
			encoded, err := json.Marshal(catalogueReplyInput{Primary: 0xb5, Secondary: tc.secondary, Operation: tc.operation, Logical: tc.logical})
			if err != nil {
				t.Fatal(err)
			}
			reply, err := registry.method(context.Background(), encoded)
			if err != nil {
				t.Fatal(err)
			}
			var published VaillantCatalogueReply
			if err := json.Unmarshal(reply, &published); err != nil || published.Found != got.Found ||
				!bytes.Equal(published.Raw, got.Raw) || !bytes.Equal(published.Decode, got.Decode) {
				t.Fatalf("namespace reply = %s, err = %v", reply, err)
			}
			if got.Found != tc.found || !bytes.Equal(got.Raw, tc.logical) {
				t.Fatalf("reply = %+v", got)
			}
			if !tc.found {
				if got.Decode != nil {
					t.Fatalf("unhandled service decoded as %s", got.Decode)
				}
				return
			}
			var decoded struct {
				State  string `json:"state"`
				Fields map[string]struct {
					Raw []int `json:"raw"`
				} `json:"fields"`
			}
			if err := json.Unmarshal(got.Decode, &decoded); err != nil {
				t.Fatal(err)
			}
			if decoded.State != tc.grade || !slices.Equal(decoded.Fields[tc.field].Raw, tc.want) {
				t.Fatalf("decode = %s", got.Decode)
			}
		})
	}
}
