package output

// EnergyDirection is one catalogued energy direction and any value the receiver read.
type EnergyDirection struct {
	Name       string   `json:"name,omitempty"`
	Family     string   `json:"family,omitempty"`
	Variant    string   `json:"variant,omitempty"`
	Field      string   `json:"field,omitempty"`
	Direction  string   `json:"direction,omitempty"`
	Period     string   `json:"period,omitempty"`
	Source     string   `json:"source,omitempty"`
	Usage      string   `json:"usage,omitempty"`
	Freshness  string   `json:"freshness,omitempty"`
	Level      string   `json:"level,omitempty"`
	Label      string   `json:"label,omitempty"`
	ValueKWh   *float64 `json:"value_kwh,omitempty"`
	Raw        []byte   `json:"raw,omitempty"`
	ScopeYear  int      `json:"scope_year,omitempty"`
	ScopeMonth int      `json:"scope_month,omitempty"`
	ObservedAt string   `json:"observed_at,omitempty"`
}

func cloneEnergyDirections(in []EnergyDirection) []EnergyDirection {
	if len(in) == 0 {
		return nil
	}
	out := make([]EnergyDirection, len(in))
	for i, item := range in {
		out[i] = item
		out[i].Raw = append([]byte(nil), item.Raw...)
		if item.ValueKWh != nil {
			value := *item.ValueKWh
			out[i].ValueKWh = &value
		}
	}
	return out
}

func cloneEnergyResiduals(in []EnergyResidual) []EnergyResidual {
	if len(in) == 0 {
		return nil
	}
	out := make([]EnergyResidual, len(in))
	for i, item := range in {
		out[i] = item
		out[i].Raw = append([]byte(nil), item.Raw...)
		if item.Register != nil {
			register := *item.Register
			out[i].Register = &register
		}
	}
	return out
}

// EnergyResidual is a residual or undefined energy field kept raw.
type EnergyResidual struct {
	Name     string  `json:"name,omitempty"`
	Family   string  `json:"family,omitempty"`
	Variant  string  `json:"variant,omitempty"`
	Field    string  `json:"field,omitempty"`
	Level    string  `json:"level,omitempty"`
	Raw      []byte  `json:"raw,omitempty"`
	Register *uint16 `json:"register,omitempty"`
	Note     string  `json:"note,omitempty"`
}

// SetRegisterDirections stores the register energy directions.
func (s *EnergyTotals) SetRegisterDirections(items []EnergyDirection) {
	if s == nil {
		return
	}
	s.RegisterDirections = cloneEnergyDirections(items)
}

// SetCatalogueDirections stores the catalogue energy directions.
func (s *EnergyTotals) SetCatalogueDirections(items []EnergyDirection) {
	if s == nil {
		return
	}
	s.CatalogueDirections = cloneEnergyDirections(items)
}

// SetResidualFields stores the residual energy fields.
func (s *EnergyTotals) SetResidualFields(items []EnergyResidual) {
	if s == nil {
		return
	}
	s.ResidualFields = cloneEnergyResiduals(items)
}

// SetCandidateFields stores the candidate energy fields.
func (s *EnergyTotals) SetCandidateFields(items []EnergyResidual) {
	if s == nil {
		return
	}
	s.CandidateFields = cloneEnergyResiduals(items)
}

// SetRegisterDirections stores the MCP register energy directions.
func (s *MCPEnergyTotals) SetRegisterDirections(items []EnergyDirection) {
	if s == nil {
		return
	}
	s.RegisterDirections = cloneEnergyDirections(items)
}

// SetCatalogueDirections stores the MCP catalogue energy directions.
func (s *MCPEnergyTotals) SetCatalogueDirections(items []EnergyDirection) {
	if s == nil {
		return
	}
	s.CatalogueDirections = cloneEnergyDirections(items)
}

// SetResidualFields stores the MCP residual energy fields.
func (s *MCPEnergyTotals) SetResidualFields(items []EnergyResidual) {
	if s == nil {
		return
	}
	s.ResidualFields = cloneEnergyResiduals(items)
}

// SetCandidateFields stores the MCP candidate energy fields.
func (s *MCPEnergyTotals) SetCandidateFields(items []EnergyResidual) {
	if s == nil {
		return
	}
	s.CandidateFields = cloneEnergyResiduals(items)
}
