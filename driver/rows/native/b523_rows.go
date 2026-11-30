package native

import (
	"encoding/json"

	catalogvaillant "github.com/Project-Helianthus/helianthus-ebusreg/catalog/vaillant"
)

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
