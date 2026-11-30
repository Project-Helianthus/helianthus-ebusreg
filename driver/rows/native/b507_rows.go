package native

import "encoding/json"

// HeatPumpLoadRead requests the one-byte B507 heat-pump load reply.
func HeatPumpLoadRead() RegisterRead {
	return RegisterRead{
		Selector: RegisterSelector{Primary: 0xb5, Secondary: 7, Opcode: 9, Register: 0x31},
		Name:     "heat_pump_load", Level: "Hypothesis", serviceData: []byte{9, 0x31},
		serviceDecode: func(raw []byte) (json.RawMessage, error) {
			return decodeHeatPumpLoad(append([]byte{0xb5, 7, 9}, raw...))
		},
	}
}

// HeatPumpStatusRead requests the documented B507 selector with an opaque reply.
func HeatPumpStatusRead() RegisterRead {
	return RegisterRead{
		Selector: RegisterSelector{Primary: 0xb5, Secondary: 7, Opcode: 9},
		Name:     "heat_pump_status", Level: "Hypothesis", serviceData: []byte{9, 0},
	}
}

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
