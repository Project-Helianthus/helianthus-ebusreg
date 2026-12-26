package native

import (
	"bytes"
	"encoding/json"
	"slices"
	"strconv"
	"time"

	catalogvaillant "github.com/Project-Helianthus/helianthus-ebusreg/catalog/vaillant"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/nativepoints"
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

// EnergySweepReads selects the B524 lifetime yield registers from the native sweep.
func EnergySweepReads(family string) []RegisterRead {
	reads := RegisterSweep(nativepoints.DeviceClassController, family, nil, nil)
	return slices.DeleteFunc(reads, func(read RegisterRead) bool {
		return !isEnergyYield(read.Selector)
	})
}

func isEnergyYield(key RegisterSelector) bool {
	return key.Primary == 0xb5 && key.Secondary == 0x24 && key.Opcode == 2 && key.Group == 0 &&
		(key.Register == 0x003d || key.Register == 0x003e)
}

func energyYieldSource(register uint16) string {
	switch register {
	case 0x003d:
		return "solar"
	case 0x003e:
		return "environment"
	default:
		return ""
	}
}

// AcquiredEnergyDirections lists every direction that the lifetime yield
// registers and the B516 statistics queries acquire. A direction with an entry
// in replied is that entry; every other one has freshness Unknown and no value.
func AcquiredEnergyDirections(replied []output.EnergyDirection) []output.EnergyDirection {
	var directions []output.EnergyDirection
	for _, read := range EnergySweepReads("") {
		directions = append(directions, output.EnergyDirection{
			Name: read.Name, Period: "all", Source: energyYieldSource(read.Selector.Register), Usage: "yield",
			Freshness: "Unknown", Level: read.Level,
		})
	}
	directions = append(directions, unreadStatisticsDirections()...)
	for i := range directions {
		for _, entry := range replied {
			if entry.Name == directions[i].Name {
				directions[i] = entry
				break
			}
		}
	}
	return directions
}

// EnergySweepDirection projects a retained lifetime yield beside the energy
// merge. An unknown codec or a refused decode keeps only the raw observation.
func EnergySweepDirection(entry RetainedRegister, freshness string) output.EnergyDirection {
	direction := output.EnergyDirection{
		Name: entry.Name, Period: "all", Usage: "yield", Freshness: freshness,
		Level: entry.Level, Raw: bytes.Clone(entry.Raw),
		ObservedAt: entry.ReceivedAt.UTC().Format(time.RFC3339Nano),
	}
	direction.Source = energyYieldSource(entry.Selector.Register)
	if entry.DecodeError != nil {
		direction.Label = entry.DecodeError.Error()
	} else if entry.Native != nil && entry.Native.NativeUnit == "kWh" {
		if kwh, err := strconv.ParseFloat(entry.Native.Native, 64); err == nil && kwh != 0xffffffff {
			direction.ValueKWh = &kwh
		}
	}
	return direction
}
