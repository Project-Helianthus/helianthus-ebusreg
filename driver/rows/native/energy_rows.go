package native

import (
	"encoding/json"

	catalogvaillant "github.com/Project-Helianthus/helianthus-ebusreg/catalog/vaillant"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
)

// EnergyDirections projects B516 statistics directions and unresolved directional types.
func EnergyDirections() ([]output.EnergyDirection, error) {
	entries, err := catalogvaillant.B516StatisticsDirectionEntries()
	if err != nil {
		return nil, err
	}
	directions := make([]output.EnergyDirection, 0, len(entries))
	for _, entry := range entries {
		key := entry.B516StatisticsDirectionKey
		directions = append(directions, output.EnergyDirection{
			Name:      key.B516StatisticsDirectionField,
			Family:    key.B516StatisticsDirectionFamily,
			Variant:   key.B516StatisticsDirectionVariant,
			Field:     key.B516StatisticsDirectionField,
			Direction: key.B516StatisticsDirection,
			Freshness: entry.B516StatisticsDirectionFreshness,
			Level:     entry.B516StatisticsDirectionGrade,
		})
	}
	raw, err := catalogvaillant.B516DirectionalTypeEntries()
	if err != nil {
		return nil, err
	}
	var typed []struct {
		Key struct {
			Family    string `json:"family"`
			Variant   string `json:"variant"`
			Field     string `json:"field"`
			Direction string `json:"direction"`
		} `json:"key"`
		Grade string `json:"grade"`
	}
	if err := json.Unmarshal(raw, &typed); err != nil {
		return nil, err
	}
	for _, entry := range typed {
		directions = append(directions, output.EnergyDirection{
			Name:      entry.Key.Field,
			Family:    entry.Key.Family,
			Variant:   entry.Key.Variant,
			Field:     entry.Key.Field,
			Direction: entry.Key.Direction,
			Freshness: "Unknown",
			Level:     entry.Grade,
			Label:     "unresolved",
		})
	}
	return directions, nil
}

// EnergyCandidates projects B507 residual fields and records where no register is documented.
func EnergyCandidates() ([]output.EnergyResidual, error) {
	entries, err := catalogvaillant.B507EnergyCandidateEntries()
	if err != nil {
		return nil, err
	}
	candidates := make([]output.EnergyResidual, 0, len(entries))
	for _, entry := range entries {
		key := entry.B507EnergyCandidateKey
		item := output.EnergyResidual{
			Name:     key.B507EnergyCandidateField,
			Family:   key.B507EnergyCandidateFamily,
			Variant:  key.B507EnergyCandidateVariant,
			Field:    key.B507EnergyCandidateField,
			Level:    entry.B507EnergyCandidateGrade,
			Register: key.B507EnergyCandidateRegister,
			Note:     "register absent",
		}
		if key.B507EnergyCandidateRegister != nil {
			item.Note = ""
		}
		candidates = append(candidates, item)
	}
	return candidates, nil
}
