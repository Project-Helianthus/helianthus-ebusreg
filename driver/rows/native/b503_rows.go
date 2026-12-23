package native

import (
	"encoding/binary"
	"encoding/hex"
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
	return json.Marshal(catalogvaillant.B503HistoryBranchHistory(historyBranchFields(operation, logical)))
}

func historyBranchFields(operation byte, logical []byte) catalogvaillant.B503HistoryBranchFields {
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
	return fields
}

// decodeCurrentCategories keeps the request category separate from the code slots.
func decodeCurrentCategories(category byte, logical []byte) (json.RawMessage, error) {
	named, err := b503Category(category)
	if err != nil {
		return nil, err
	}
	result := struct {
		Category byte     `json:"category"`
		Grade    string   `json:"grade"`
		Label    *string  `json:"label,omitempty"`
		Codes    []uint16 `json:"codes,omitempty"`
		// The two readings below compete with the five slots. Neither is selected.
		ListCodes   []uint16       `json:"list_codes,omitempty"`
		LiveMonitor map[string]int `json:"live_monitor,omitempty"`
	}{Category: category, Grade: named.Grade, Label: named.Label}
	if category >= 1 && category <= 5 && hasLogicalPrefix(3, 0, logical) {
		body := logical[3:]
		var codes []uint16
		for i := 0; i+1 < len(body); i += 2 {
			if code := binary.LittleEndian.Uint16(body[i:]); code != 0xffff {
				codes = append(codes, code)
			}
		}
		switch {
		case len(body) == 10 && category <= 2:
			result.Codes = codes
		case len(body)%2 == 0:
			result.ListCodes = codes
		}
		// Byte value 03 also names the live monitor, whose reply begins with a
		// status byte and a function byte.
		if category == 3 && len(body) >= 2 {
			result.LiveMonitor = map[string]int{"status": int(body[0]), "function": int(body[1])}
		}
	}
	return json.Marshal(result)
}

// B503Category is the category byte of an error or service request. A category that the
// catalogue does not name has no label.
type B503Category struct {
	Raw   byte    `json:"raw"`
	Grade string  `json:"grade"`
	Label *string `json:"label,omitempty"`
}

func b503Category(category byte) (B503Category, error) {
	result := B503Category{Raw: category, Grade: "Unknown"}
	entries, err := catalogvaillant.B503TextCategoryEntries()
	if err != nil {
		return result, err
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
	return result, nil
}

// B503DatePart is one time cell of a history record. Value is present for a candidate cell only.
type B503DatePart struct {
	Raw   byte    `json:"raw"`
	State string  `json:"state"`
	Value *uint64 `json:"value,omitempty"`
}

// B503Date holds the time cells of a history record. Year is the stored component without a century.
type B503Date struct {
	Minute B503DatePart `json:"minute"`
	Hour   B503DatePart `json:"hour"`
	Day    B503DatePart `json:"day"`
	Month  B503DatePart `json:"month"`
	Year   B503DatePart `json:"year"`
}

// B503Entry says what kind of error or service entry a reply holds. State is one of the
// catalogue's marker names, and absent when the record selects none of them. Marker, Grade,
// Code, Date and RawHex exist for a history record with a marker only.
type B503Entry struct {
	State    string       `json:"state,omitempty"`
	Category B503Category `json:"category"`
	Marker   *byte        `json:"marker,omitempty"`
	Grade    string       `json:"grade,omitempty"`
	Code     *uint64      `json:"code,omitempty"`
	Date     *B503Date    `json:"date,omitempty"`
	RawHex   string       `json:"raw_hex,omitempty"`
}

// The marker values of the catalogue's history record.
const (
	b503MarkerNoItem = iota
	b503MarkerCodeOnly
	b503MarkerCalendar
)

// InterpretB503Slots says what a five-slot entry holds. The slot shape carries codes and no date,
// so the entry is empty or has codes only.
func InterpretB503Slots(category byte, occupied bool) B503Entry {
	// A catalogue that does not load leaves the category and the state without a name.
	named, _ := b503Category(category)
	marker := b503MarkerNoItem
	if occupied {
		marker = b503MarkerCodeOnly
	}
	return B503Entry{State: b503MarkerField().B503HistoryFlagEnumeration[marker], Category: named}
}

// InterpretB503HistoryRecord says what the eight-byte history record of the category form holds.
// protocols/vaillant/ebus-vaillant-b503.md
func InterpretB503HistoryRecord(category byte, record []byte) B503Entry {
	named, _ := b503Category(category)
	entry := B503Entry{Category: named, RawHex: hex.EncodeToString(record)}
	view := catalogvaillant.B503HistoryBranchHistory(historyBranchFields(1, append([]byte{0xb5, 3, 1}, record...)))
	fields := view.B503HistoryBranchFields
	if !fields.B503HistoryBranchMarkerPresent {
		return entry
	}
	field := b503MarkerField()
	marker := fields.B503HistoryBranchMarker
	entry.Marker, entry.Grade = &marker, field.B503HistoryFlagGrade
	switch view.B503HistoryBranchState {
	case "no-item":
		entry.State = field.B503HistoryFlagEnumeration[b503MarkerNoItem]
	case "error-without-complete-time":
		entry.State = field.B503HistoryFlagEnumeration[b503MarkerCodeOnly]
	case "candidate-components":
		entry.State = field.B503HistoryFlagEnumeration[b503MarkerCalendar]
	}
	if fields.B503HistoryBranchErrorPresent && (marker == b503MarkerCodeOnly || marker == b503MarkerCalendar) {
		code := fields.B503HistoryBranchError
		entry.Code = &code
	}
	// A record with one unreadable cell has no state but keeps every cell.
	if fields.B503HistoryBranchRemainderPresent && marker == b503MarkerCalendar {
		var parts [5]B503DatePart
		for i, component := range view.B503HistoryBranchComponents {
			cell := component.B503HistoryBranchCell
			parts[i] = B503DatePart{Raw: cell.B503HistoryBranchRaw, State: component.B503HistoryBranchState}
			if component.B503HistoryBranchState == "candidate" {
				value := cell.B503HistoryBranchValue
				parts[i].Value = &value
			}
		}
		entry.Date = &B503Date{parts[0], parts[1], parts[2], parts[3], parts[4]}
	}
	return entry
}

// b503MarkerField is the catalogue field that names the marker values of a history record.
func b503MarkerField() catalogvaillant.B503HistoryField {
	secondary, operation := uint8(3), uint8(1)
	field, _, _ := catalogvaillant.B503HistoryLookup(catalogvaillant.B503HistoryFlagKey{
		B503HistoryFlagFamily: "B503", B503HistoryFlagPrimary: 0xb5, B503HistoryFlagSecondary: &secondary,
		B503HistoryFlagOperation: &operation, B503HistoryFlagField: "marker",
	})
	return field
}
