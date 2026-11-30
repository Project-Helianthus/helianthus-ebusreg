package native

import (
	"context"
	"encoding/json"

	catalogvaillant "github.com/Project-Helianthus/helianthus-ebusreg/catalog/vaillant"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// DeclareB517LocalGuardDecode exposes the catalogue's detached guard evaluation.
// The input supplies both the retained bytes and the local guard arguments.
func DeclareB517LocalGuardDecode(registry semdriver.NativeRegistry, node semdriver.NodeRef, scope semdriver.ScopeID) error {
	return registry.Method(node, semdriver.MethodSpec{
		Local: "decode_b517_local_guard", Schema: "ebusreg.decode_b517_local_guard", Scope: scope,
	}, func(_ context.Context, input []byte) ([]byte, error) {
		return catalogvaillant.B517LocalGuardEvaluate(input)
	})
}

// protocols/vaillant/ebus-vaillant-b517.md
func decodeTunnelReply(logical []byte) (json.RawMessage, error) {
	result := struct {
		Grade string  `json:"grade"`
		Data  *[]byte `json:"data,omitempty"`
	}{Grade: "Unknown"}
	if len(logical) >= 2 && logical[0] == 0xb5 && logical[1] == 0x18 {
		data := logical[2:]
		result.Grade, result.Data = "Hypothesis", &data
	}
	return json.Marshal(result)
}
