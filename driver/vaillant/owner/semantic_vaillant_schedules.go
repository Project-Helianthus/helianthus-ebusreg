package owner

import (
	"context"
	"fmt"
	"math"
)

// The B555 reads and the time-program writes of the poller use the native
// schedule types below; the publication owner maps them to the GraphQL
// schedules and the writer adapters map them to the MCP time-program forms.

// vaillantScheduleTimerSlot is one timer slot read from B555 A5.
// TemperatureRaw holds the raw deci-degree value; both temperature fields
// are nil when the slot carries the unavailable sentinel.
type vaillantScheduleTimerSlot struct {
	StartHour      int
	StartMinute    int
	EndHour        int
	EndMinute      int
	TemperatureC   *float64
	TemperatureRaw *int
}

// vaillantScheduleDay is the timer slots of one weekday of a program.
type vaillantScheduleDay struct {
	Weekday string
	Slots   []vaillantScheduleTimerSlot
}

// vaillantScheduleConfig is the B555 A3 configuration of a program.
type vaillantScheduleConfig struct {
	MaxSlots       int
	TimeResolution int
	MinDuration    int
	HasTemperature bool
	TempSlots      int
	MinTempC       *float64
	MaxTempC       *float64
}

// vaillantScheduleProgram is one (zone, heating circuit kind) program with
// its configuration, slots per day and day programs.
type vaillantScheduleProgram struct {
	Zone      int
	HC        string
	Config    *vaillantScheduleConfig
	SlotsUsed []int
	Days      []vaillantScheduleDay
}

// vaillantTimeProgramSlot is one slot of a time-program write request.
type vaillantTimeProgramSlot struct {
	StartHour    int
	StartMinute  int
	EndHour      int
	EndMinute    int
	TemperatureC *float64
}

// vaillantTimeProgramSlotResult is the B555 outcome of one written slot.
type vaillantTimeProgramSlotResult struct {
	SlotIndex int
	Accepted  bool
	ErrorCode int
	ErrorDesc string
}

// vaillantTimeProgramWriteResult is the outcome of a time-program write.
type vaillantTimeProgramWriteResult struct {
	Success     bool
	SlotResults []vaillantTimeProgramSlotResult
	Error       string
}

// VaillantScheduleWriter writes the weekly time programs in native form; the
// poller implements it.
type VaillantScheduleWriter interface {
	SetZoneTimeProgram(ctx context.Context, kind string, zone, weekday int, slots []vaillantTimeProgramSlot) (*vaillantTimeProgramWriteResult, error)
	SetDhwTimeProgram(ctx context.Context, weekday int, slots []vaillantTimeProgramSlot) (*vaillantTimeProgramWriteResult, error)
	SetCirculationTimeProgram(ctx context.Context, weekday int, slots []vaillantTimeProgramSlot) (*vaillantTimeProgramWriteResult, error)
	SetSilentTimeProgram(ctx context.Context, weekday int, slots []vaillantTimeProgramSlot) (*vaillantTimeProgramWriteResult, error)
}

const (
	timeProgramUnverified = "B555 time program write sent, readback unverified"
	timeProgramDiffers    = "B555 time program read back differs from the request"
)

// vaillantTimeProgramTarget is one writable program: its selector, its name in
// refusals and what a slot of it says about the temperature.
type vaillantTimeProgramTarget struct {
	zone, hc byte
	name     string
	// temperature is set for a program whose slots may carry a temperature, and
	// required for one whose slots must.
	temperature, required bool
	// minTempC and maxTempC apply where the controller states no limit.
	minTempC, maxTempC float64
}

// The hot-water, circulation and silent programs belong to no zone; they are
// written with the zone byte the schedule reads get an answer to.
var (
	dhwTimeProgram         = vaillantTimeProgramTarget{zone: b555ZoneDHW, hc: b555HCDHW, name: "DHW", temperature: true, minTempC: 35, maxTempC: 65}
	circulationTimeProgram = vaillantTimeProgramTarget{zone: b555ZoneDHW, hc: b555HCCC, name: "circulation"}
	silentTimeProgram      = vaillantTimeProgramTarget{zone: b555ZoneDHW, hc: b555HCSilent, name: "silent"}
)

var b555ErrorDescriptions = map[byte]string{
	0x00: "accepted",
	0x01: "parameter out of range",
	0x03: "timer unavailable",
	0x06: "validation failure",
}

func b555ErrorDesc(code byte) string {
	if desc, ok := b555ErrorDescriptions[code]; ok {
		return desc
	}
	return fmt.Sprintf("unknown error 0x%02X", code)
}

// scheduleReadbackContext outlives the caller, ends with the admission of the
// write and stays bound to the device the write addressed.
func scheduleReadbackContext(ctx context.Context) context.Context {
	readback := context.Background()
	if dispatch := admissionFromContext(ctx); dispatch != nil {
		readback = dispatch.generation
	}
	if bound, ok := ctx.Value(scheduleDispatchKey{}).(scheduleDispatch); ok {
		readback = context.WithValue(readback, scheduleDispatchKey{}, bound)
	}
	return readback
}

func refusedTimeProgram(reason string) (*vaillantTimeProgramWriteResult, error) {
	return &vaillantTimeProgramWriteResult{Success: false, Error: reason}, nil
}

// setZoneTimeProgram writes a weekday of the heating or cooling program of a
// zone. The temperature of both is written in tenths of a degree Celsius; that
// scale is confirmed for heating, and for cooling it is the one the reads use.
func (p *vaillantSemanticPoller) setZoneTimeProgram(ctx context.Context, kind string, zone, weekday int, slots []vaillantTimeProgramSlot) (*vaillantTimeProgramWriteResult, error) {
	program := vaillantTimeProgramTarget{temperature: true, required: true}
	switch kind {
	case b555HCNames[b555HCHeating]:
		program.hc = b555HCHeating
		program.minTempC, program.maxTempC = 5, 30
	case b555HCNames[b555HCCooling]:
		program.hc = b555HCCooling
	default:
		return refusedTimeProgram("kind must be heating or cooling")
	}
	if zone < 0 || zone > 2 {
		return refusedTimeProgram("zone must be 0-2")
	}
	program.zone, program.name = byte(zone), "zone "+kind
	return p.writeTimeProgram(ctx, program, weekday, slots)
}

// writeTimeProgram writes one weekday of a program slot by slot and reads the
// day back. The result is successful only when every slot was accepted and the
// day read back equals the request.
func (p *vaillantSemanticPoller) writeTimeProgram(ctx context.Context, program vaillantTimeProgramTarget, weekday int, slots []vaillantTimeProgramSlot) (*vaillantTimeProgramWriteResult, error) {
	if p == nil {
		return nil, fmt.Errorf("schedule writer unavailable")
	}
	if weekday < 0 || weekday > 6 {
		return refusedTimeProgram("weekday must be 0-6")
	}
	if len(slots) == 0 {
		return refusedTimeProgram("slots array must not be empty")
	}

	cfg, unavailable := p.readB555ConfigStatus(ctx, program.zone, program.hc)
	notAvailable := program.name + " time program is not available"
	if unavailable {
		return refusedTimeProgram(notAvailable)
	}
	if cfg == nil {
		return refusedTimeProgram("unable to read B555 config for " + program.name)
	}
	if len(slots) > cfg.MaxSlots {
		return refusedTimeProgram(fmt.Sprintf("slot count %d exceeds max_slots %d", len(slots), cfg.MaxSlots))
	}
	if reason := program.refusal(cfg, slots); reason != "" {
		return refusedTimeProgram(reason)
	}

	result := &vaillantTimeProgramWriteResult{
		Success:     true,
		SlotResults: make([]vaillantTimeProgramSlotResult, len(slots)),
	}

	for i, slot := range slots {
		tempRaw := uint16(0xFFFF)
		if slot.TemperatureC != nil {
			tempRaw = timeProgramTemperatureRaw(*slot.TemperatureC)
		}
		code, err := p.writeB555TimerSlot(ctx,
			program.zone, program.hc, byte(weekday),
			byte(i), byte(len(slots)),
			byte(slot.StartHour), byte(slot.StartMinute),
			byte(slot.EndHour), byte(slot.EndMinute),
			tempRaw,
		)
		if err != nil {
			result.SlotResults[i] = vaillantTimeProgramSlotResult{
				SlotIndex: i,
				Accepted:  false,
				ErrorCode: 0xFF,
				ErrorDesc: err.Error(),
			}
			result.Success = false
			continue
		}
		accepted := code == 0x00
		if !accepted {
			result.Success = false
		}
		if code == b555StatusUnavailable {
			result.Error = notAvailable
		}
		result.SlotResults[i] = vaillantTimeProgramSlotResult{
			SlotIndex: i,
			Accepted:  accepted,
			ErrorCode: int(code),
			ErrorDesc: b555ErrorDesc(code),
		}
	}

	day, read, unavailable := p.refreshScheduleForProgram(scheduleReadbackContext(ctx), program.zone, program.hc, byte(weekday))
	switch {
	case unavailable:
		result.Success, result.Error = false, notAvailable
	case !result.Success:
	case !read:
		result.Success, result.Error = false, timeProgramUnverified
	case !timeProgramDayEquals(day, slots):
		result.Success, result.Error = false, timeProgramDiffers
	}

	return result, nil
}

// refusal names the first slot the program cannot take, or nothing.
func (program vaillantTimeProgramTarget) refusal(cfg *vaillantScheduleConfig, slots []vaillantTimeProgramSlot) string {
	minTemp, maxTemp := cfg.MinTempC, cfg.MaxTempC
	if program.hc != b555HCCooling {
		if minTemp == nil {
			minTemp = &program.minTempC
		}
		if maxTemp == nil {
			maxTemp = &program.maxTempC
		}
	}
	for i, slot := range slots {
		switch {
		case slot.StartHour < 0 || slot.StartHour > 24:
			return fmt.Sprintf("slot %d: start_hour %d out of range 0-24", i, slot.StartHour)
		case slot.StartMinute < 0 || slot.StartMinute > 59:
			return fmt.Sprintf("slot %d: start_minute %d out of range 0-59", i, slot.StartMinute)
		case slot.EndHour < 0 || slot.EndHour > 24:
			return fmt.Sprintf("slot %d: end_hour %d out of range 0-24", i, slot.EndHour)
		case slot.EndMinute < 0 || slot.EndMinute > 59:
			return fmt.Sprintf("slot %d: end_minute %d out of range 0-59", i, slot.EndMinute)
		case slot.TemperatureC == nil:
			if program.required {
				return fmt.Sprintf("slot %d: temperature_c is required for %s", i, b555HCNames[program.hc])
			}
		case !program.temperature:
			return fmt.Sprintf("slot %d: the %s program has no temperature_c", i, program.name)
		default:
			temperature := *slot.TemperatureC
			below := minTemp != nil && temperature < *minTemp
			above := maxTemp != nil && temperature > *maxTemp
			switch {
			case (below || above) && minTemp != nil && maxTemp != nil:
				return fmt.Sprintf("slot %d: temperature_c %.1f out of range [%.0f, %.0f]", i, temperature, *minTemp, *maxTemp)
			case below:
				return fmt.Sprintf("slot %d: temperature_c %.1f below minimum %.0f", i, temperature, *minTemp)
			case above:
				return fmt.Sprintf("slot %d: temperature_c %.1f exceeds maximum %.0f", i, temperature, *maxTemp)
			case !timeProgramTemperatureFits(temperature):
				return fmt.Sprintf("slot %d: temperature_c %.1f cannot be written as a setpoint", i, temperature)
			}
		}
	}
	return ""
}

// timeProgramTemperatureRaw is a temperature in tenths of a degree Celsius.
func timeProgramTemperatureRaw(celsius float64) uint16 {
	return uint16(math.Round(celsius * 10))
}

// timeProgramTemperatureFits reports whether the two-byte field of a slot
// carries the temperature as a setpoint: it is unsigned, and FF FF states no
// temperature.
func timeProgramTemperatureFits(celsius float64) bool {
	raw := math.Round(celsius * 10)
	return raw >= 0 && raw < 0xFFFF
}

// timeProgramDayEquals reports whether the day read back has the requested
// slots. A temperature is compared where the request states one.
func timeProgramDayEquals(day []vaillantScheduleTimerSlot, slots []vaillantTimeProgramSlot) bool {
	if len(day) != len(slots) {
		return false
	}
	for i, want := range slots {
		got := day[i]
		if got.StartHour != want.StartHour || got.StartMinute != want.StartMinute ||
			got.EndHour != want.EndHour || got.EndMinute != want.EndMinute {
			return false
		}
		if want.TemperatureC != nil &&
			(got.TemperatureRaw == nil || *got.TemperatureRaw != int(timeProgramTemperatureRaw(*want.TemperatureC))) {
			return false
		}
	}
	return true
}
