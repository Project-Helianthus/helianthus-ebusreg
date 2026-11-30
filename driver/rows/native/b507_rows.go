package native

import "encoding/json"

// protocols/vaillant/ebus-vaillant-b507.md
func decodeHeatPumpLoad(logical []byte) (json.RawMessage, error) {
	result := struct {
		Grade   string   `json:"grade"`
		Percent *float64 `json:"percent,omitempty"`
	}{Grade: "Hypothesis"}
	if len(logical) == 4 && logical[0] == 0xb5 && logical[1] == 7 && logical[2] == 9 {
		percent := float64(int8(logical[3])) / 2
		result.Percent = &percent
	}
	return json.Marshal(result)
}
