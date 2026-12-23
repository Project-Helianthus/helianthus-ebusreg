package native

import (
	"bytes"
	"context"
	"encoding/json"

	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	catalogvaillant "github.com/Project-Helianthus/helianthus-ebusreg/catalog/vaillant"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/thermal"
)

type catalogueReplyInput struct {
	Primary     byte                 `json:"primary"`
	Secondary   byte                 `json:"secondary"`
	Operation   byte                 `json:"operation"`
	Logical     []byte               `json:"logical"`
	Subselector *byte                `json:"subselector,omitempty"`
	Local       *localCatalogueInput `json:"local,omitempty"`
	replyContext
}

// DeclareVaillantCatalogueDecode registers retained reply decoding and explicitly
// selected local catalogue projections under a device node.
func DeclareVaillantCatalogueDecode(registry semdriver.NativeRegistry, node semdriver.NodeRef, scope semdriver.ScopeID) error {
	return registry.Method(node, semdriver.MethodSpec{
		Local: "decode_vaillant_catalogue", Schema: "ebusreg.decode_vaillant_catalogue", Scope: scope,
	}, func(_ context.Context, input []byte) ([]byte, error) {
		var reply catalogueReplyInput
		if err := json.Unmarshal(input, &reply); err != nil {
			return nil, err
		}
		if reply.Local != nil {
			return decodeLocalCatalogue(*reply.Local, reply.replyContext, reply.Logical)
		}
		result, err := decodeVaillantCatalogue(reply.Primary, reply.Secondary, reply.Operation, reply.Subselector, reply.replyContext, reply.Logical)
		if err != nil {
			return nil, err
		}
		return json.Marshal(result)
	})
}

// VaillantCatalogueReply carries the catalogue interpretation beside the input
// bytes. Found reports whether a catalogue projection matched. Reason says why
// the reply gave no value for a field that the catalogue knows.
type VaillantCatalogueReply struct {
	Found  bool            `json:"found"`
	Raw    []byte          `json:"raw"`
	Decode json.RawMessage `json:"decode,omitempty"`
	Reason string          `json:"reason,omitempty"`
}

// DecodeVaillantCatalogue interprets a retained logical reply. The operation
// comes from the corresponding request, and the raw input is retained independently.
func DecodeVaillantCatalogue(primary, secondary, operation byte, logical []byte) (VaillantCatalogueReply, error) {
	return decodeVaillantCatalogue(primary, secondary, operation, nil, replyContext{}, logical)
}

func decodeVaillantCatalogue(primary, secondary, operation byte, subselector *byte,
	context replyContext, logical []byte) (VaillantCatalogueReply, error) {
	result := VaillantCatalogueReply{Raw: bytes.Clone(logical)}
	if primary != 0xb5 {
		return result, nil
	}
	var err error
	switch secondary {
	case 0x01, 0x02:
		result.Found = true
		result.Decode, err = decodeLegacyReply(secondary)
	case 0x03:
		if operation == 1 && subselector != nil && *subselector >= 1 && *subselector <= 5 {
			result.Found = true
			result.Decode, err = decodeHistoryReply(operation, logical)
		} else if operation == 0 && subselector != nil {
			result.Found = true
			result.Decode, err = decodeCurrentCategories(*subselector, logical)
		} else if (operation == 6 || operation == 7) && hasLogicalPrefix(secondary, operation, logical) {
			result.Found = true
			result.Decode, err = decodeHistoryControlFeedback(operation, logical[3:])
		}
	case 0x07:
		if operation == 9 && subselector != nil && *subselector == 0x31 {
			result.Found = true
			result.Decode, err = decodeHeatPumpLoad(logical)
		}
	case 0x12:
		if operation == 0x06 {
			result.Found = true
			result.Decode, err = decodeHeatPumpDHW(logical)
		} else if operation >= 7 && operation <= 9 && hasLogicalPrefix(secondary, operation, logical) {
			result.Found = true
			result.Decode, err = decodeHeatPumpPowerAndStepper(operation, logical[3:])
		}
	case 0x16:
		if operation == 0x10 {
			result.Found = true
			result.Decode, err = decodeStatisticsReply(logical)
		}
	case 0x17:
		result.Found = true
		result.Decode, err = decodeTunnelReply(logical)
	case 0x19:
		result.Found = true
		result.Decode, err = evaluateLogicalReply(secondary, operation, "logical-body", logical, catalogvaillant.B519OpaqueViewInterpret)
		if err == nil {
			result.Decode, err = overviewChecksum(operation, logical, result.Decode)
		}
	case 0x23:
		switch operation {
		case 0, 4:
			if hasLogicalPrefix(secondary, operation, logical) {
				result.Found = true
				result.Decode, err = decodeModuleConfigurationFeedback(operation, logical[3:])
			}
		case 1, 2, 5:
			if len(logical) <= moduleFeedbackWidth(operation) {
				result.Found = true
				result.Decode, err = decodeModuleWriteReply(operation, logical)
			}
		case 3, 6, 7:
			result.Found = true
			result.Decode, err = decodeModuleSensors(operation, logical)
		}
	case 0x55:
		reply := thermal.EvaluateB555(thermal.B555Selector{Operation: operation, Direction: "reply"}, logical)
		if reply.Row.Name != "" {
			result.Found = true
			result.Decode, err = json.Marshal(struct {
				Name     string                `json:"name"`
				Grade    string                `json:"grade"`
				Fields   map[string]uint16     `json:"fields,omitempty"`
				Channels []thermal.B555Channel `json:"channels,omitempty"`
				Reason   string                `json:"reason,omitempty"`
			}{reply.Row.Name, reply.Row.Level, reply.Fields, reply.Channels, string(reply.Reason)})
		}
	}
	if !result.Found && err == nil {
		err = decodeRemainingCatalogue(&result, secondary, operation, subselector, context, logical)
	}
	if err == nil && result.Reason == "" {
		var short bool
		if short, err = switchReplyShort(secondary, operation, subselector, logical, result.Decode); short {
			result.Reason = replyReasonShort
		}
	}
	return result, err
}

func hasLogicalPrefix(secondary, operation byte, logical []byte) bool {
	return bytes.HasPrefix(logical, []byte{0xb5, secondary, operation})
}

func evaluateLogicalReply(secondary, operation byte, view string, logical []byte,
	evaluate func(json.RawMessage) (json.RawMessage, error)) (json.RawMessage, error) {
	input := struct {
		Context map[string]any   `json:"context"`
		Fields  map[string][]int `json:"fields"`
	}{
		Context: map[string]any{
			"primary": byte(0xb5), "secondary": secondary, "operation": operation,
			"direction": "positive", "view": view,
		},
		Fields: map[string][]int{"logical_object": make([]int, len(logical))},
	}
	for i, value := range logical {
		input.Fields["logical_object"][i] = int(value)
	}
	encoded, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	return evaluate(encoded)
}

// switchReplyExtent is the logical extent of a reply that the switch of
// decodeVaillantCatalogue reads and whose evaluator states no span state.
func switchReplyExtent(secondary, operation byte, subselector *byte) int {
	switch {
	case secondary == 0x01 || secondary == 0x02 || secondary == 0x19:
		return 3
	case secondary == 0x17:
		return 2
	case secondary == 0x03 && operation == 0 && subselector != nil:
		return 3
	case secondary == 0x03 && operation == 1 && subselector != nil:
		return 11
	case secondary == 0x03 && (operation == 6 || operation == 7),
		secondary == 0x07 && operation == 9 && subselector != nil && *subselector == 0x31,
		secondary == 0x23 && (operation == 0 || operation == 4):
		return 4
	case secondary == 0x12 && operation == 6:
		return 7
	case secondary == 0x16 && operation == 0x10:
		return 14
	}
	return 0
}

// switchReplyShort applies the short-reply rule to the replies that the switch
// reads.
func switchReplyShort(secondary, operation byte, subselector *byte, logical []byte, decode json.RawMessage) (bool, error) {
	if len(logical) < switchReplyExtent(secondary, operation, subselector) {
		return true, nil
	}
	// A B503 current-code list holds whole two-byte codes.
	if secondary == 0x03 && operation == 0 && subselector != nil && len(logical)%2 == 0 {
		return true, nil
	}
	return evaluatedShort(decode)
}

// evaluatedShort carries the state of an evaluator that found a span incomplete:
// a partial result or view, or the short payload of a timer form.
func evaluatedShort(decode json.RawMessage) (bool, error) {
	if len(decode) == 0 || decode[0] != '{' {
		return false, nil
	}
	var result map[string]any
	if err := json.Unmarshal(decode, &result); err != nil {
		return false, err
	}
	if result["state"] == "partial" || result["reason"] == "short_payload" {
		return true, nil
	}
	for _, member := range result {
		if view, ok := member.(map[string]any); ok && view["state"] == "partial" {
			return true, nil
		}
	}
	return false, nil
}
