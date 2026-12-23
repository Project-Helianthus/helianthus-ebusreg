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

// ModuleReading is one raw function-module sensor, actuator or mixer value.
type ModuleReading struct {
	Name       string `json:"name,omitempty"`
	Operation  byte   `json:"operation,omitempty"`
	Raw        []byte `json:"raw,omitempty"`
	Level      string `json:"level,omitempty"`
	Placement  string `json:"placement,omitempty"`
	Unresolved string `json:"unresolved,omitempty"`
}

// ModuleOperation is a hand-called function-module operation in the ebusreg namespace.
type ModuleOperation struct {
	Namespace    string   `json:"namespace,omitempty"`
	Name         string   `json:"name,omitempty"`
	Operation    byte     `json:"operation,omitempty"`
	Circuit      *byte    `json:"circuit,omitempty"`
	Unresolved   []string `json:"unresolved,omitempty"`
	Alternatives []string `json:"alternatives,omitempty"`
}

// FunctionModuleRecord is the native view of one module identified by its identification reply.
type FunctionModuleRecord struct {
	DeviceID          string            `json:"device_id,omitempty"`
	Address           byte              `json:"address,omitempty"`
	Manufacturer      byte              `json:"manufacturer,omitempty"`
	Software          []byte            `json:"software,omitempty"`
	Hardware          []byte            `json:"hardware,omitempty"`
	RawIdentification []byte            `json:"raw_identification,omitempty"`
	Family            string            `json:"family,omitempty"`
	Sensors           []ModuleReading   `json:"sensors,omitempty"`
	Actuators         []ModuleReading   `json:"actuators,omitempty"`
	Mixer             []ModuleReading   `json:"mixer,omitempty"`
	Operations        []ModuleOperation `json:"operations,omitempty"`
	Ambiguity         string            `json:"ambiguity,omitempty"`
}

// GraphQL returns the function-module record served on the GraphQL surface.
func (r FunctionModuleRecord) GraphQL() FunctionModuleRecord {
	return cloneFunctionModule(r)
}

// MCP returns the function-module record served on the MCP surface.
func (r FunctionModuleRecord) MCP() FunctionModuleRecord {
	return cloneFunctionModule(r)
}

// LegacyField is one decoded plane field kept beside its raw bytes.
type LegacyField struct {
	Name  string   `json:"name,omitempty"`
	Raw   []byte   `json:"raw,omitempty"`
	Value *float64 `json:"value,omitempty"`
	Valid bool     `json:"valid,omitempty"`
	Level string   `json:"level,omitempty"`
	Unit  string   `json:"unit,omitempty"`
}

// LegacyRead is one plane method result.
type LegacyRead struct {
	Method     string        `json:"method,omitempty"`
	Raw        []byte        `json:"raw,omitempty"`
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

// LegacyPlaneRecord is the native view of heating, hot water and a standalone solar station.
type LegacyPlaneRecord struct {
	ExtendedRegister bool              `json:"extended_register,omitempty"`
	Planes           []LegacyPlane     `json:"planes,omitempty"`
	Operations       []LegacyOperation `json:"operations,omitempty"`
	Catalogues       []string          `json:"catalogues,omitempty"`
	Ambiguity        string            `json:"ambiguity,omitempty"`
}

// GraphQL returns the legacy-plane record served on the GraphQL surface.
func (r LegacyPlaneRecord) GraphQL() LegacyPlaneRecord {
	return cloneLegacyPlaneRecord(r)
}

// MCP returns the legacy-plane record served on the MCP surface.
func (r LegacyPlaneRecord) MCP() LegacyPlaneRecord {
	return cloneLegacyPlaneRecord(r)
}

// SetFunctionModule stores the shared function-module record on the system record.
func (s *SystemStatus) SetFunctionModule(record *FunctionModuleRecord) {
	if s == nil {
		return
	}
	s.functionModule = cloneFunctionModulePtr(record)
}

// FunctionModule returns the shared function-module record.
func (s SystemStatus) FunctionModule() *FunctionModuleRecord {
	return cloneFunctionModulePtr(s.functionModule)
}

// SetLegacyPlanes stores the shared legacy-plane record on the system record.
func (s *SystemStatus) SetLegacyPlanes(record *LegacyPlaneRecord) {
	if s == nil {
		return
	}
	s.legacyPlanes = cloneLegacyPlanePtr(record)
}

// LegacyPlanes returns the shared legacy-plane record.
func (s SystemStatus) LegacyPlanes() *LegacyPlaneRecord {
	return cloneLegacyPlanePtr(s.legacyPlanes)
}

// SetFunctionModule stores the shared function-module record on the MCP system record.
func (s *MCPSystemStatus) SetFunctionModule(record *FunctionModuleRecord) {
	if s == nil {
		return
	}
	s.functionModule = cloneFunctionModulePtr(record)
}

// FunctionModule returns the MCP shared function-module record.
func (s MCPSystemStatus) FunctionModule() *FunctionModuleRecord {
	return cloneFunctionModulePtr(s.functionModule)
}

// SetLegacyPlanes stores the shared legacy-plane record on the MCP system record.
func (s *MCPSystemStatus) SetLegacyPlanes(record *LegacyPlaneRecord) {
	if s == nil {
		return
	}
	s.legacyPlanes = cloneLegacyPlanePtr(record)
}

// LegacyPlanes returns the MCP shared legacy-plane record.
func (s MCPSystemStatus) LegacyPlanes() *LegacyPlaneRecord {
	return cloneLegacyPlanePtr(s.legacyPlanes)
}

func cloneFunctionModulePtr(in *FunctionModuleRecord) *FunctionModuleRecord {
	if in == nil {
		return nil
	}
	out := cloneFunctionModule(*in)
	return &out
}

func cloneFunctionModule(in FunctionModuleRecord) FunctionModuleRecord {
	out := in
	out.Software = append([]byte(nil), in.Software...)
	out.Hardware = append([]byte(nil), in.Hardware...)
	out.RawIdentification = append([]byte(nil), in.RawIdentification...)
	out.Sensors = cloneModuleReadings(in.Sensors)
	out.Actuators = cloneModuleReadings(in.Actuators)
	out.Mixer = cloneModuleReadings(in.Mixer)
	out.Operations = cloneModuleOperations(in.Operations)
	return out
}

func cloneModuleReadings(in []ModuleReading) []ModuleReading {
	if len(in) == 0 {
		return nil
	}
	out := make([]ModuleReading, len(in))
	for i, item := range in {
		out[i] = item
		out[i].Raw = append([]byte(nil), item.Raw...)
	}
	return out
}

func cloneModuleOperations(in []ModuleOperation) []ModuleOperation {
	if len(in) == 0 {
		return nil
	}
	out := make([]ModuleOperation, len(in))
	for i, item := range in {
		out[i] = item
		if item.Circuit != nil {
			value := *item.Circuit
			out[i].Circuit = &value
		}
		if len(item.Unresolved) > 0 {
			out[i].Unresolved = append([]string(nil), item.Unresolved...)
		}
		if len(item.Alternatives) > 0 {
			out[i].Alternatives = append([]string(nil), item.Alternatives...)
		}
	}
	return out
}

func cloneLegacyPlanePtr(in *LegacyPlaneRecord) *LegacyPlaneRecord {
	if in == nil {
		return nil
	}
	out := cloneLegacyPlaneRecord(*in)
	return &out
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
	}
	return out
}
