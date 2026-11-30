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
