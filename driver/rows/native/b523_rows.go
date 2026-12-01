package native

import (
	"encoding/json"

	catalogvaillant "github.com/Project-Helianthus/helianthus-ebusreg/catalog/vaillant"
)

// FunctionModuleReads returns the documented B523 sensor requests for an identified module.
func FunctionModuleReads(deviceID string) []RegisterRead {
	switch deviceID {
	case "VR_70":
		return []RegisterRead{moduleSensorRead(3, "module_sensor_data")}
	case "VR_71":
		return []RegisterRead{moduleSensorRead(6, "module_sensor_data_1"), moduleSensorRead(7, "module_sensor_data_2")}
	default:
		return nil
	}
}

func moduleSensorRead(operation byte, name string) RegisterRead {
	return RegisterRead{
		Selector: RegisterSelector{Primary: 0xb5, Secondary: 0x23, Opcode: operation},
		Name:     name, Level: "Hypothesis", serviceData: []byte{operation},
		serviceDecode: func(body []byte) (json.RawMessage, error) { return decodeModuleSensors(operation, body) },
	}
}

func decodeModuleSensors(operation byte, logical []byte) (json.RawMessage, error) {
	views := make(map[string]json.RawMessage, 2)
	for _, view := range []string{"status-zero-valid", "status-zero-valid-or-low"} {
		decoded, err := evaluateLogicalReply(0x23, operation, view, logical, catalogvaillant.B523SensorViewInterpret)
		if err != nil {
			return nil, err
		}
		views[view] = decoded
	}
	return json.Marshal(views)
}

func moduleFeedbackWidth(operation byte) int {
	if operation == 2 {
		return 2
	}
	return 1
}

func decodeModuleConfigurationFeedback(operation byte, body []byte) (json.RawMessage, error) {
	result := struct {
		Grade    string `json:"grade"`
		Feedback *byte  `json:"feedback,omitempty"`
		Label    string `json:"label,omitempty"`
	}{Grade: "Hypothesis"}
	if len(body) != 0 {
		result.Feedback = &body[0]
		switch {
		case body[0] == 1:
			result.Label = "accepted"
		case operation == 4:
			result.Label = "rejected-or-unsupported"
		default:
			result.Label = "rejected"
		}
	}
	return json.Marshal(result)
}

func decodeModuleWriteReply(operation byte, logical []byte) (json.RawMessage, error) {
	view := "relay-six"
	switch operation {
	case 2:
		view = "mixer"
	case 5:
		view = "relay-twelve"
	}
	fields := make(map[string][]int)
	switch {
	case len(logical) == 2:
		fields["feedback"] = []int{int(logical[0])}
		fields["movement"] = []int{int(logical[1])}
	case len(logical) == 1:
		fields["feedback"] = []int{int(logical[0])}
	}
	input, err := json.Marshal(map[string]any{
		"context": map[string]any{
			"primary": 0xb5, "secondary": 0x23, "operation": operation,
			"direction": "positive-feedback", "view": view,
		},
		"fields": fields,
	})
	if err != nil {
		return nil, err
	}
	return catalogvaillant.B523ActuatorFieldEvaluate(input)
}
