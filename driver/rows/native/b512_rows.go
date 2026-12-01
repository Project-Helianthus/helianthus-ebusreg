package native

import (
	"bytes"
	"encoding/json"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	catalogvaillant "github.com/Project-Helianthus/helianthus-ebusreg/catalog/vaillant"
)

// HeatPumpHydraulicsRead requests the HMU B512 shape whose reply offsets are unresolved.
func HeatPumpHydraulicsRead() RegisterRead {
	return RegisterRead{
		Selector: RegisterSelector{Primary: 0xb5, Secondary: 0x12, Opcode: 0x13},
		Name:     "heat_pump_hydraulics", Level: "Hypothesis", serviceData: []byte{0x13, 0},
	}
}

// VWZHydraulicsObservation matches the observed B512 hydraulic exchange and
// describes its retention on the VWZ/VWZIO target.
func VWZHydraulicsObservation(request protocol.Frame, reply []byte) (RegisterRead, bool) {
	// protocols/vaillant/ebus-vaillant-b512.md documents the controller's
	// target face. Passive requests carry its canonical initiator face.
	controller, ok := protocol.CompanionOfSource(request.Source)
	if !ok || controller != 0x15 || request.Target != 0x76 ||
		request.Primary != 0xb5 || request.Secondary != 0x12 ||
		!bytes.Equal(request.Data, []byte{0x0f, 0, 1}) || len(reply) != 7 {
		return RegisterRead{}, false
	}
	output, valve := int(request.Data[1]), int(request.Data[2])
	return RegisterRead{
		Selector: RegisterSelector{Primary: 0xb5, Secondary: 0x12, Opcode: 0x0f},
		Name:     "heat_pump_hydraulics", Level: "Hypothesis",
		serviceDecode: func([]byte) (json.RawMessage, error) {
			return vwzHydraulicsCatalogue(output, valve)
		},
	}, true
}

func vwzHydraulicsCatalogue(output, valve int) (json.RawMessage, error) {
	input, err := json.Marshal(struct {
		Context map[string]any   `json:"context"`
		Fields  map[string][]int `json:"fields"`
	}{
		Context: map[string]any{"primary": 0xb5, "secondary": 0x12, "operation": 0x0f, "view": "valve-io", "direction": "request"},
		Fields:  map[string][]int{"output": {output}, "valve": {valve}},
	})
	if err != nil {
		return nil, err
	}
	request, err := catalogvaillant.B512HeatpumpIOEvaluate(input)
	if err != nil {
		return nil, err
	}
	catalogue, err := catalogvaillant.B512HeatpumpIOEntries()
	if err != nil {
		return nil, err
	}
	var rows []json.RawMessage
	if err := json.Unmarshal(catalogue, &rows); err != nil {
		return nil, err
	}
	// The reply correspondence remains hypothetical. Retain the candidate
	// definitions alongside the full raw payload without assigning offsets.
	var candidates []json.RawMessage
	for _, row := range rows {
		var entry struct {
			Key struct {
				Operation byte   `json:"operation"`
				Direction string `json:"direction"`
			} `json:"key"`
		}
		if err := json.Unmarshal(row, &entry); err != nil {
			return nil, err
		}
		if entry.Key.Operation == 0x0f && entry.Key.Direction == "positive" {
			candidates = append(candidates, row)
		}
	}
	return json.Marshal(struct {
		Request         json.RawMessage   `json:"request"`
		ReplyCandidates []json.RawMessage `json:"reply_candidates"`
	}{request, candidates})
}

func decodeHeatPumpDHW(logical []byte) (json.RawMessage, error) {
	view := catalogvaillant.B512DHWViewInterpret(catalogvaillant.B512DHWViewFamily,
		catalogvaillant.B512DHWViewVariant, "positive", logical)
	return json.Marshal(view)
}

func decodeHeatPumpPowerAndStepper(operation byte, body []byte) (json.RawMessage, error) {
	fields := make(map[string][]int)
	for _, field := range heatPumpPowerAndStepperFields[operation] {
		for position := field.start; position < min(field.end, len(body)); position++ {
			fields[field.name] = append(fields[field.name], int(body[position]))
		}
	}
	input, err := json.Marshal(map[string]any{
		"context": map[string]any{
			"primary": 0xb5, "secondary": 0x12, "operation": operation,
			"direction": "positive", "view": "power-stepper",
		},
		"fields": fields,
	})
	if err != nil {
		return nil, err
	}
	return catalogvaillant.B512PowerStepperFieldEvaluate(input)
}

var heatPumpPowerAndStepperFields = map[byte][]struct {
	name       string
	start, end int
}{
	7: {{"maximum_power", 0, 1}, {"minimum_power", 1, 2}},
	8: {{"setpoint", 0, 2}, {"stepper", 2, 3}},
	9: {{"release", 0, 1}},
}
