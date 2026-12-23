package native

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"math/bits"

	catalogvaillant "github.com/Project-Helianthus/helianthus-ebusreg/catalog/vaillant"
)

type localCatalogueInput struct {
	View      string                                      `json:"view"`
	Procedure catalogvaillant.B51BLocalBudgetCRCProcedure `json:"procedure"`
	Start     *int                                        `json:"start"`
	Length    *int                                        `json:"length"`
	Initial   *uint16                                     `json:"initial"`
	Prior     json.RawMessage                             `json:"prior"`
	Accepted  *bool                                       `json:"accepted"`
	Actual    json.RawMessage                             `json:"actual"`
}

func decodeLocalCatalogue(input localCatalogueInput, context replyContext, logical []byte) ([]byte, error) {
	var projection any
	switch input.View {
	case "b51b_budget":
		projection = projectLocalBudget(logical, input.Procedure)
	case "b51b_checksum":
		projection = projectLocalChecksum(logical, input)
	case "b51b_progress":
		projection = projectLocalProgress(input)
	case "simulator_adc_positive":
		view, err := projectSimulatorADC(logical)
		if err != nil {
			return nil, err
		}
		if view != nil {
			projection = view
		}
	default:
		if load, ok := localCatalogueTables[input.View]; ok {
			rows, err := projectLocalTable(load, context)
			if err != nil {
				return nil, err
			}
			if rows != nil {
				projection = rows
			}
		}
	}
	reply := VaillantCatalogueReply{Raw: logical, Found: projection != nil}
	if projection != nil {
		encoded, err := json.Marshal(projection)
		if err != nil {
			return nil, err
		}
		reply.Decode = encoded
	}
	return json.Marshal(reply)
}

type localBudgetState struct {
	Grade       string `json:"grade"`
	NativeGrade string `json:"native_grade"`
	Outcome     string `json:"outcome"`
	Reason      string `json:"reason,omitempty"`
}

type localBudgetPlan struct {
	localBudgetState
	catalogvaillant.B51BLocalBudgetCRCBudget
}

func projectLocalBudget(logical []byte, procedure catalogvaillant.B51BLocalBudgetCRCProcedure) localBudgetPlan {
	plan, err := catalogvaillant.B51BLocalBudgetCRCPlan(logical, procedure)
	state := localBudgetState{Grade: "Proven", NativeGrade: "Unknown", Outcome: "planned"}
	if err != nil {
		state.Outcome, state.Reason = "rejected", "unknown_procedure"
	}
	return localBudgetPlan{state, plan}
}

type localBudgetChecksum struct {
	localBudgetState
	Start  *int    `json:"start"`
	Length *int    `json:"length"`
	Value  *uint16 `json:"value,omitempty"`
}

func projectLocalChecksum(logical []byte, input localCatalogueInput) localBudgetChecksum {
	result := localBudgetChecksum{
		localBudgetState: localBudgetState{Grade: "Hypothesis", NativeGrade: "Unknown", Outcome: "rejected"},
		Start:            input.Start,
		Length:           input.Length,
	}
	if input.Start == nil || input.Length == nil {
		result.Reason = "malformed_span"
		return result
	}
	start, length := *input.Start, *input.Length
	if start < 0 || length < 0 {
		result.Reason = "negative_span"
		return result
	}
	if start > len(logical) || length > len(logical)-start {
		result.Reason = "span_out_of_range"
		return result
	}
	payload := logical[start : start+length]
	var value uint16
	if input.Initial == nil {
		value = catalogvaillant.B51BLocalBudgetCRC(payload)
	} else {
		value = catalogvaillant.B51BLocalBudgetCRCWithInitial(payload, *input.Initial)
	}
	result.Outcome, result.Value = "checksum", &value
	return result
}

type localBudgetProgress struct {
	localBudgetState
	LastKnownGood *uint64 `json:"last_known_good,omitempty"`
	Next          *uint64 `json:"next,omitempty"`
}

func projectLocalProgress(input localCatalogueInput) localBudgetProgress {
	result := localBudgetProgress{
		localBudgetState: localBudgetState{Grade: "Hypothesis", NativeGrade: "Unknown", Outcome: "rejected"},
	}
	var prior, actual *uint64
	priorErr := json.Unmarshal(input.Prior, &prior)
	actualErr := json.Unmarshal(input.Actual, &actual)
	if priorErr == nil {
		result.LastKnownGood = prior
	}
	if bytes.HasPrefix(input.Prior, []byte("-")) || bytes.HasPrefix(input.Actual, []byte("-")) {
		result.Reason = "negative_count"
		return result
	}
	if priorErr != nil || actualErr != nil || prior == nil || actual == nil || input.Accepted == nil {
		result.Reason = "invalid_progress"
		return result
	}
	if !*input.Accepted || *actual == 0 {
		result.Outcome, result.Next = "unchanged", prior
		return result
	}
	// The local contract defines an unsigned 64-bit count. The catalogue helper uses int.
	next, carry := bits.Add64(*prior, *actual, 0)
	if carry != 0 {
		result.Reason = "overflow"
		return result
	}
	result.Outcome, result.Next = "advanced", &next
	return result
}

type simulatorADCProjection struct {
	Grade                 string                       `json:"grade"`
	RepresentationGrade   string                       `json:"representation_grade"`
	PhysicalQualification string                       `json:"physical_qualification"`
	Fields                map[string]simulatorADCValue `json:"fields"`
}

type simulatorADCValue struct {
	Raw      []byte   `json:"raw"`
	RawValue int      `json:"raw_value"`
	Value    *float64 `json:"value,omitempty"`
	Unit     string   `json:"unit,omitempty"`
	Grade    string   `json:"grade"`
}

func projectSimulatorADC(logical []byte) (*simulatorADCProjection, error) {
	if !bytes.HasPrefix(logical, []byte{0xb5, 0x20, 0x00}) {
		return nil, nil
	}
	var catalogue struct {
		RepresentationGrade   string `json:"representation_grade"`
		PhysicalQualification string `json:"physical_qualification"`
		Entries               []struct {
			Service     string `json:"service"`
			Operation   byte   `json:"operation"`
			Alternative string `json:"alternative"`
			Extent      int    `json:"logical_extent"`
			Grade       string `json:"grade"`
			Fields      []struct {
				Name       string `json:"name"`
				Position   int    `json:"logical_position"`
				Width      int    `json:"width"`
				Signed     bool   `json:"signed"`
				Unit       string `json:"unit"`
				Grade      string `json:"grade"`
				Conversion *struct {
					Divisor float64 `json:"divide_by"`
				} `json:"conversion"`
			} `json:"fields"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(catalogvaillant.SimulatorADC(), &catalogue); err != nil {
		return nil, err
	}
	for _, entry := range catalogue.Entries {
		if entry.Service != "B520" || entry.Operation != 0 || entry.Alternative != "positive" || len(logical) != entry.Extent {
			continue
		}
		result := simulatorADCProjection{
			Grade: entry.Grade, RepresentationGrade: catalogue.RepresentationGrade,
			PhysicalQualification: catalogue.PhysicalQualification,
			Fields:                make(map[string]simulatorADCValue, len(entry.Fields)),
		}
		for _, field := range entry.Fields {
			raw := logical[field.Position : field.Position+field.Width]
			if field.Position == 13 {
				// AC20 leaves this byte's role unknown.
				result.Fields["unknown13"] = simulatorADCValue{Raw: raw, RawValue: int(raw[0]), Grade: field.Grade}
				continue
			}
			word := binary.LittleEndian.Uint16(raw)
			rawValue := int(word)
			if field.Signed {
				rawValue = int(int16(word))
			}
			value := float64(rawValue)
			if field.Conversion != nil {
				value /= field.Conversion.Divisor
			}
			result.Fields[field.Name] = simulatorADCValue{
				Raw: raw, RawValue: rawValue, Value: &value, Unit: field.Unit, Grade: field.Grade,
			}
		}
		return &result, nil
	}
	return nil, nil
}
