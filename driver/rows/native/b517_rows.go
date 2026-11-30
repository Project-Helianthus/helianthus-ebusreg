package native

import "encoding/json"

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
