package native

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"math"
)

// protocols/vaillant/ebus-vaillant-b516-energy.md
func decodeStatisticsReply(logical []byte) (json.RawMessage, error) {
	result := struct {
		Grade    string   `json:"grade"`
		Period   *byte    `json:"period,omitempty"`
		Source   *byte    `json:"source,omitempty"`
		Usage    *byte    `json:"usage,omitempty"`
		Value    *float64 `json:"value_kwh,omitempty"`
		Residual []byte   `json:"residual,omitempty"`
	}{Grade: "Hypothesis"}
	if len(logical) >= 14 && bytes.Equal(logical[:3], []byte{0xb5, 0x16, 0x10}) {
		body := logical[3:]
		period := body[0] & 3
		result.Period = &period
		result.Source, result.Usage = &body[3], &body[4]
		result.Residual = body[11:]
		if body[0]&0xf4 == 0 {
			value := float64(math.Float32frombits(binary.LittleEndian.Uint32(body[7:11]))) / 1000
			if !math.IsNaN(value) && !math.IsInf(value, 0) {
				result.Value = &value
			}
		}
	}
	return json.Marshal(result)
}
