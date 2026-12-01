package native

import (
	"encoding/binary"
	"encoding/json"

	catalogvaillant "github.com/Project-Helianthus/helianthus-ebusreg/catalog/vaillant"
)

func decodeHistoryControlFeedback(operation byte, body []byte) (json.RawMessage, error) {
	result := struct {
		Grade    string `json:"grade"`
		Feedback *byte  `json:"feedback,omitempty"`
		Label    string `json:"label,omitempty"`
	}{Grade: "Hypothesis"}
	if len(body) != 0 {
		result.Feedback = &body[0]
		if operation == 7 {
			result.Label = "rejected"
			if body[0] == 1 {
				result.Label = "accepted"
			}
		} else {
			labels := [...]string{"reset-pending", "unsupported", "limit-reached", "ignored"}
			if int(body[0]) < len(labels) {
				result.Label = labels[body[0]]
			}
		}
	}
	return json.Marshal(result)
}

// protocols/vaillant/ebus-vaillant-b503.md
func decodeHistoryReply(operation byte, logical []byte) (json.RawMessage, error) {
	fields := catalogvaillant.B503HistoryBranchFields{
		B503HistoryBranchContext: catalogvaillant.B503HistoryBranchContext{
			B503HistoryBranchFamily: "B503", B503HistoryBranchVariant: "category", B503HistoryBranchOperation: operation,
			B503HistoryBranchDirection: "positive",
		},
	}
	if len(logical) > 3 && logical[0] == 0xb5 && logical[1] == 3 && logical[2] == operation {
		body := logical[3:]
		fields.B503HistoryBranchMarkerPresent = true
		fields.B503HistoryBranchMarker = body[0]
		if len(body) == 8 {
			fields.B503HistoryBranchRemainderPresent = true
			copy(fields.B503HistoryBranchRemainder[:], body[1:])
			fields.B503HistoryBranchErrorPresent = true
			fields.B503HistoryBranchError = uint64(binary.LittleEndian.Uint16(body[6:]))
			for i, raw := range body[1:6] {
				fields.B503HistoryBranchCalendar[i] = catalogvaillant.B503HistoryBranchCell{
					B503HistoryBranchRawPresent: true, B503HistoryBranchRaw: raw,
					B503HistoryBranchNormalizedPresent: raw>>4 < 10 && raw&0xf < 10,
					B503HistoryBranchValue:             uint64(raw>>4)*10 + uint64(raw&0xf),
				}
			}
		}
	}
	return json.Marshal(catalogvaillant.B503HistoryBranchHistory(fields))
}

// decodeCurrentCategories keeps the request category separate from the code slots.
func decodeCurrentCategories(category byte, logical []byte) (json.RawMessage, error) {
	result := struct {
		Category byte     `json:"category"`
		Grade    string   `json:"grade"`
		Label    *string  `json:"label,omitempty"`
		Codes    []uint16 `json:"codes,omitempty"`
	}{Category: category, Grade: "Unknown"}
	entries, err := catalogvaillant.B503TextCategoryEntries()
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		key := entry.B503TextCategoryKey
		if key.B503TextCategoryVariant == "common" && key.B503TextCategoryField == "categories" {
			if label, ok := entry.B503TextCategoryLabels[category]; ok {
				result.Grade, result.Label = entry.B503TextCategoryGrade, label
			}
			break
		}
	}
	if (category == 1 || category == 2) && len(logical) == 13 &&
		logical[0] == 0xb5 && logical[1] == 3 && logical[2] == 0 {
		for i := 3; i < len(logical); i += 2 {
			if code := binary.LittleEndian.Uint16(logical[i:]); code != 0xffff {
				result.Codes = append(result.Codes, code)
			}
		}
	}
	return json.Marshal(result)
}
