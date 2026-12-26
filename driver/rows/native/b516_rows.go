package native

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
)

var statisticsPeriods = map[byte]string{0: "all", 1: "day", 2: "month", 3: "year"}

var statisticsSources = map[byte]string{1: "solar", 3: "electricity", 4: "gas"}

var statisticsUsages = map[byte]string{3: "climate", 4: "hot_water"}

// EnergyStatisticsReads returns the documented B516 statistics query pairs.
// A zero reference admits only undated totals.
func EnergyStatisticsReads(reference time.Time) []RegisterRead {
	var reads []RegisterRead
	for period := byte(0); period <= 3; period++ {
		var date uint16
		if period != 0 {
			if reference.IsZero() || reference.Year() < 2000 || reference.Year() > 2127 {
				break
			}
			date = uint16(reference.Year()-2000) << 9
			if period <= 2 {
				date |= uint16(reference.Month()) << 5
			}
			if period == 1 {
				date |= uint16(reference.Day())
			}
		}
		for _, source := range []byte{1, 3, 4} {
			for _, usage := range []byte{3, 4} {
				name := statisticsName(period, source, usage)
				data := binary.LittleEndian.AppendUint16([]byte{0x10, period, 0xff, 0xff, source, usage}, date)
				reads = append(reads, RegisterRead{
					Selector: RegisterSelector{Primary: 0xb5, Secondary: 0x16, Opcode: 0x10, Group: period, Instance: source, Register: uint16(usage)},
					Name:     name, Level: "Hypothesis", serviceData: data,
					serviceDecode: func(raw []byte) (json.RawMessage, error) {
						if err := checkStatisticsReply(data, raw); err != nil {
							return nil, err
						}
						return json.Marshal(parseStatisticsReply(raw))
					},
				})
			}
		}
	}
	return reads
}

func statisticsName(period, source, usage byte) string {
	return "statistics_" + statisticsPeriods[period] + "_" + statisticsSources[source] + "_" + statisticsUsages[usage]
}

// unreadStatisticsDirections lists the directions of every documented B516
// statistics query. A dated query needs a calendar, the list does not.
func unreadStatisticsDirections() []output.EnergyDirection {
	var directions []output.EnergyDirection
	for period := byte(0); period <= 3; period++ {
		for _, source := range []byte{1, 3, 4} {
			for _, usage := range []byte{3, 4} {
				directions = append(directions, output.EnergyDirection{
					Name: statisticsName(period, source, usage), Family: "B516", Direction: "read-positive",
					Period: statisticsPeriods[period], Source: statisticsSources[source], Usage: statisticsUsages[usage],
					Freshness: "Unknown", Level: "Hypothesis",
				})
			}
		}
	}
	return directions
}

func checkStatisticsReply(request, raw []byte) error {
	if len(raw) < 11 {
		return fmt.Errorf("B516: statistics reply has %d bytes, want at least 11", len(raw))
	}
	if raw[0]&7 != request[1] || raw[3] != request[4] || raw[4] != request[5] ||
		(request[1] != 0 && !bytes.Equal(raw[5:7], request[6:8])) {
		return fmt.Errorf("B516: statistics reply selector mismatch")
	}
	return nil
}

// EnergyStatisticsDirection projects a retained B516 read beside the existing energy totals.
func EnergyStatisticsDirection(entry RetainedRegister, freshness string) output.EnergyDirection {
	key := entry.Selector
	direction := output.EnergyDirection{
		Name: entry.Name, Family: "B516", Direction: "read-positive",
		Period: statisticsPeriods[key.Group], Source: statisticsSources[key.Instance], Usage: statisticsUsages[byte(key.Register)],
		Freshness: freshness, Level: entry.Level, Raw: bytes.Clone(entry.Raw),
		ObservedAt: entry.ReceivedAt.UTC().Format(time.RFC3339Nano),
	}
	if entry.DecodeError != nil {
		direction.Label = entry.DecodeError.Error()
		return direction
	}
	if len(entry.Raw) >= 11 {
		direction.ValueKWh = parseStatisticsReply(entry.Raw).Value
		if key.Group != 0 {
			date := binary.LittleEndian.Uint16(entry.Raw[5:7])
			direction.ScopeYear = 2000 + int(date>>9)
			direction.ScopeMonth = int(date>>5) & 15
		}
	}
	return direction
}

type statisticsReply struct {
	Grade    string   `json:"grade"`
	Period   *byte    `json:"period,omitempty"`
	Source   *byte    `json:"source,omitempty"`
	Usage    *byte    `json:"usage,omitempty"`
	Value    *float64 `json:"value_kwh,omitempty"`
	Residual []byte   `json:"residual,omitempty"`
}

// protocols/vaillant/ebus-vaillant-b516-energy.md
func decodeStatisticsReply(logical []byte) (json.RawMessage, error) {
	if len(logical) >= 14 && bytes.Equal(logical[:3], []byte{0xb5, 0x16, 0x10}) {
		return json.Marshal(parseStatisticsReply(logical[3:]))
	}
	return json.Marshal(statisticsReply{Grade: "Hypothesis"})
}

func parseStatisticsReply(body []byte) statisticsReply {
	period := body[0]
	result := statisticsReply{
		Grade: "Hypothesis", Source: &body[3], Usage: &body[4], Residual: body[11:],
	}
	if period <= 3 {
		result.Period = &period
		value := float64(math.Float32frombits(binary.LittleEndian.Uint32(body[7:11]))) / 1000
		if !math.IsNaN(value) && !math.IsInf(value, 0) {
			result.Value = &value
		}
	}
	return result
}
