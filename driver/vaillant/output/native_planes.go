package output

// HistorySlot is one stock history slot. Empty marks the stock empty sentinel.
type HistorySlot struct {
	Value uint16 `json:"value"`
	Empty bool   `json:"empty,omitempty"`
}

// HistoryRead is one stock error-history or service-history reply.
type HistoryRead struct {
	Kind           string        `json:"kind,omitempty"`
	RequestedIndex *uint8        `json:"requested_index,omitempty"`
	Raw            []byte        `json:"raw,omitempty"`
	ReturnedIndex  *uint8        `json:"returned_index,omitempty"`
	Slots          []HistorySlot `json:"slots,omitempty"`
	DecodeError    string        `json:"decode_error,omitempty"`
	// CategoryRecord marks a record of the category form in Raw, which has no index echo and no slots.
	CategoryRecord bool `json:"category_record,omitempty"`
}

// HistoryStop is the first failing index of a history list.
type HistoryStop struct {
	Index         uint8         `json:"index"`
	Code          string        `json:"code,omitempty"`
	Detail        string        `json:"detail,omitempty"`
	Raw           []byte        `json:"raw,omitempty"`
	ReturnedIndex *uint8        `json:"returned_index,omitempty"`
	Slots         []HistorySlot `json:"slots,omitempty"`
	DecodedSlot   *uint16       `json:"decoded_slot,omitempty"`
}

// HistoryList is a bounded error-history list that stops at the first failing index.
type HistoryList struct {
	Kind  string        `json:"kind,omitempty"`
	Limit int           `json:"limit,omitempty"`
	Items []HistoryRead `json:"items,omitempty"`
	Stop  *HistoryStop  `json:"stop,omitempty"`
}

// LegacyField is one decoded plane field kept beside its raw bytes.
type LegacyField struct {
	Name   string   `json:"name,omitempty"`
	Raw    []byte   `json:"raw,omitempty"`
	RawHex string   `json:"raw_hex,omitempty"`
	Value  *float64 `json:"value,omitempty"`
	Valid  bool     `json:"valid,omitempty"`
	Grade  string   `json:"grade,omitempty"`
	Unit   string   `json:"unit,omitempty"`
	// CircuitRoles lists, per circuit, the role the documentation gives the field. It is empty where
	// the documentation names none.
	CircuitRoles []string `json:"circuit_roles,omitempty"`
}

// LegacyRead is one plane method result.
type LegacyRead struct {
	Method     string        `json:"method,omitempty"`
	Raw        []byte        `json:"raw,omitempty"`
	RawHex     string        `json:"raw_hex,omitempty"`
	Fields     []LegacyField `json:"fields,omitempty"`
	Unresolved string        `json:"unresolved,omitempty"`
	Sent       bool          `json:"sent,omitempty"`
}

// LegacyPlane is the status, parameters and statistics of one legacy plane.
type LegacyPlane struct {
	Name  string       `json:"name,omitempty"`
	Reads []LegacyRead `json:"reads,omitempty"`
}

// LegacyOperation is a hand-called legacy-plane operation in the ebusreg namespace.
type LegacyOperation struct {
	Namespace  string `json:"namespace,omitempty"`
	Plane      string `json:"plane,omitempty"`
	Name       string `json:"name,omitempty"`
	Unresolved string `json:"unresolved,omitempty"`
}

// LegacyPlaneRecord is the native view of heating and hot water of a controller without extended registers.
type LegacyPlaneRecord struct {
	Planes     []LegacyPlane     `json:"planes,omitempty"`
	Operations []LegacyOperation `json:"operations,omitempty"`
	Catalogues []string          `json:"catalogues,omitempty"`
	Ambiguity  string            `json:"ambiguity,omitempty"`
}

// GraphQL returns the legacy-plane record served on the GraphQL surface.
func (r LegacyPlaneRecord) GraphQL() LegacyPlaneRecord {
	return cloneLegacyPlaneRecord(r)
}

// MCP returns the legacy-plane record served on the MCP surface.
func (r LegacyPlaneRecord) MCP() LegacyPlaneRecord {
	return cloneLegacyPlaneRecord(r)
}

func cloneLegacyPlaneRecord(in LegacyPlaneRecord) LegacyPlaneRecord {
	out := in
	if len(in.Planes) > 0 {
		out.Planes = make([]LegacyPlane, len(in.Planes))
		for i, plane := range in.Planes {
			out.Planes[i] = plane
			out.Planes[i].Reads = cloneLegacyReads(plane.Reads)
		}
	}
	if len(in.Operations) > 0 {
		out.Operations = append([]LegacyOperation(nil), in.Operations...)
	}
	if len(in.Catalogues) > 0 {
		out.Catalogues = append([]string(nil), in.Catalogues...)
	}
	return out
}

func cloneLegacyReads(in []LegacyRead) []LegacyRead {
	if len(in) == 0 {
		return nil
	}
	out := make([]LegacyRead, len(in))
	for i, item := range in {
		out[i] = item
		out[i].Raw = append([]byte(nil), item.Raw...)
		out[i].Fields = cloneLegacyFields(item.Fields)
	}
	return out
}

func cloneLegacyFields(in []LegacyField) []LegacyField {
	if len(in) == 0 {
		return nil
	}
	out := make([]LegacyField, len(in))
	for i, item := range in {
		out[i] = item
		out[i].Raw = append([]byte(nil), item.Raw...)
		if item.Value != nil {
			value := *item.Value
			out[i].Value = &value
		}
		out[i].CircuitRoles = append([]string(nil), item.CircuitRoles...)
	}
	return out
}
