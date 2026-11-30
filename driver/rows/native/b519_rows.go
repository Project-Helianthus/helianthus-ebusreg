package native

import (
	"bytes"
	"context"
	"encoding/json"

	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	catalogvaillant "github.com/Project-Helianthus/helianthus-ebusreg/catalog/vaillant"
)

type catalogueReplyInput struct {
	Primary   byte   `json:"primary"`
	Secondary byte   `json:"secondary"`
	Operation byte   `json:"operation"`
	Logical   []byte `json:"logical"`
}

// DeclareVaillantCatalogueDecode registers the detached logical reply
// decoder under a device node. The callback has no transport.
func DeclareVaillantCatalogueDecode(registry semdriver.NativeRegistry, node semdriver.NodeRef, scope semdriver.ScopeID) error {
	return registry.Method(node, semdriver.MethodSpec{
		Local: "decode_vaillant_catalogue", Schema: "ebusreg.decode_vaillant_catalogue", Scope: scope,
	}, func(_ context.Context, input []byte) ([]byte, error) {
		var reply catalogueReplyInput
		if err := json.Unmarshal(input, &reply); err != nil {
			return nil, err
		}
		result, err := DecodeVaillantCatalogue(reply.Primary, reply.Secondary, reply.Operation, reply.Logical)
		if err != nil {
			return nil, err
		}
		return json.Marshal(result)
	})
}

// VaillantCatalogueReply carries the catalogue interpretation beside the
// retained logical reply. Found reports whether the service has a decoder.
type VaillantCatalogueReply struct {
	Found  bool            `json:"found"`
	Raw    []byte          `json:"raw"`
	Decode json.RawMessage `json:"decode,omitempty"`
}

// DecodeVaillantCatalogue decodes a retained B519 positive logical body. The
// operation comes from the corresponding request. Other services keep raw evidence.
func DecodeVaillantCatalogue(primary, secondary, operation byte, logical []byte) (VaillantCatalogueReply, error) {
	result := VaillantCatalogueReply{Raw: bytes.Clone(logical)}
	if primary != 0xb5 || secondary != 0x19 {
		return result, nil
	}
	result.Found = true
	input := struct {
		Context map[string]any   `json:"context"`
		Fields  map[string][]int `json:"fields"`
	}{
		Context: map[string]any{
			"primary": primary, "secondary": secondary, "operation": operation,
			"direction": "positive", "view": "logical-body",
		},
		Fields: map[string][]int{"logical_object": make([]int, len(logical))},
	}
	for i, value := range logical {
		input.Fields["logical_object"][i] = int(value)
	}
	encoded, err := json.Marshal(input)
	if err != nil {
		return result, err
	}
	result.Decode, err = catalogvaillant.B519OpaqueViewInterpret(encoded)
	return result, err
}
