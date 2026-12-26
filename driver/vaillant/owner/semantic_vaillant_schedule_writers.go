package owner

import (
	"context"
	"fmt"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/thermal"
)

// SetZoneTimeProgram writes a weekday of the heating or cooling program of a zone.
func (p *vaillantSemanticPoller) SetZoneTimeProgram(ctx context.Context, kind string, zone, weekday int, slots []vaillantTimeProgramSlot) (*vaillantTimeProgramWriteResult, error) {
	return p.setZoneTimeProgram(ctx, kind, zone, weekday, slots)
}

// SetDhwTimeProgram writes a weekday of the hot-water program.
func (p *vaillantSemanticPoller) SetDhwTimeProgram(ctx context.Context, weekday int, slots []vaillantTimeProgramSlot) (*vaillantTimeProgramWriteResult, error) {
	return p.writeTimeProgram(ctx, dhwTimeProgram, weekday, slots)
}

// SetCirculationTimeProgram writes a weekday of the circulation pump program.
func (p *vaillantSemanticPoller) SetCirculationTimeProgram(ctx context.Context, weekday int, slots []vaillantTimeProgramSlot) (*vaillantTimeProgramWriteResult, error) {
	return p.writeTimeProgram(ctx, circulationTimeProgram, weekday, slots)
}

// SetSilentTimeProgram writes a weekday of the silent mode program.
func (p *vaillantSemanticPoller) SetSilentTimeProgram(ctx context.Context, weekday int, slots []vaillantTimeProgramSlot) (*vaillantTimeProgramWriteResult, error) {
	return p.writeTimeProgram(ctx, silentTimeProgram, weekday, slots)
}

// refreshScheduleForProgram rereads one weekday of a program after a write,
// publishes it only after reading all periods counted by the controller, and
// reports when the controller explicitly says the program is unavailable.
func (p *vaillantSemanticPoller) refreshScheduleForProgram(ctx context.Context, zone, hc, weekday byte) (timerSlots []vaillantScheduleTimerSlot, read, unavailable bool) {
	if p == nil || p.bus == nil {
		return nil, false, false
	}

	p.mu.Lock()
	controller := p.controller
	p.mu.Unlock()
	if controller == 0 {
		return nil, false, false
	}

	target, witness := p.thermalProgramWitness()
	key := thermalProgramKey{zone, hc}
	cfg, unavailable := p.readB555ConfigStatus(ctx, zone, hc)
	if cfg == nil {
		return nil, false, unavailable
	}
	p.retainThermalProgramConfig(target, witness, key, cfg)

	maxSlots := cfg.MaxSlots
	if maxSlots <= 0 {
		maxSlots = 3
	}

	slotsPerDay, unavailable := p.readB555SlotsStatus(ctx, zone, hc)
	if unavailable {
		return nil, false, true
	}

	slotCount := maxSlots
	if slotsPerDay != nil && int(weekday) < len(slotsPerDay) && slotsPerDay[weekday] < slotCount {
		slotCount = slotsPerDay[weekday]
	}

	for ss := 0; ss < slotCount; ss++ {
		slot := p.readB555Timer(ctx, zone, hc, weekday, byte(ss))
		if slot == nil {
			break
		}
		timerSlots = append(timerSlots, *slot)
	}
	if int(weekday) >= len(slotsPerDay) || len(timerSlots) != slotsPerDay[weekday] {
		return nil, false, false
	}
	p.retainThermalProgramDay(target, witness, key, int(weekday), slotCount, timerSlots)
	if !p.publishing() {
		return timerSlots, true, false
	}

	hcName := b555HCNames[hc]
	if hcName == "" {
		hcName = fmt.Sprintf("unknown_%d", hc)
	}
	zoneIdx := int(zone)
	if zone == b555ZoneDHW {
		zoneIdx = 255
	}

	p.publication.publishScheduleDay(zoneIdx, hcName, int(weekday), vaillantScheduleDay{
		Weekday: b555WeekdayNames[weekday],
		Slots:   timerSlots,
	}, slotsPerDay)
	p.refreshThermalGraph()
	return timerSlots, true, false
}

// readB555Config reads a B555 A3 config response for a zone+HC.
func (p *vaillantSemanticPoller) readB555Config(ctx context.Context, zone, hc byte) *vaillantScheduleConfig {
	config, _ := p.readB555ConfigStatus(ctx, zone, hc)
	return config
}

// readB555ConfigStatus also reports a controller that answers that it does not
// offer the program. A failed or unusable read reports neither.
func (p *vaillantSemanticPoller) readB555ConfigStatus(ctx context.Context, zone, hc byte) (*vaillantScheduleConfig, bool) {
	data, ok := p.readB555Frame(ctx, []byte{b555OpcodeConfigRead, zone, hc})
	if !ok || len(data) == 0 {
		return nil, false
	}
	status := data[0]
	if status != 0x00 {
		return nil, status == b555StatusUnavailable
	}
	if len(data) < 9 {
		return nil, false
	}
	cfg := &vaillantScheduleConfig{
		MaxSlots:       int(data[1]),
		TimeResolution: int(data[2]),
		MinDuration:    int(data[3]),
		HasTemperature: data[4] != 0,
		TempSlots:      int(data[5]),
	}
	// A3 layout: status(1)+max_slots(1)+time_res(1)+min_dur(1)+has_temp(1)+temp_slots(1)+min_temp(1)+max_temp(1)+pad(1) = 9 bytes
	// min_temp and max_temp are UCH (whole °C), sentinel 0xFF = unavailable.
	if data[6] != 0xFF {
		v := float64(data[6])
		cfg.MinTempC = &v
	}
	if data[7] != 0xFF {
		v := float64(data[7])
		cfg.MaxTempC = &v
	}
	return cfg, false
}

// readB555Slots reads B555 A4 slots-per-day response for a zone+HC.
func (p *vaillantSemanticPoller) readB555Slots(ctx context.Context, zone, hc byte) ([]int, bool) {
	slots, _ := p.readB555SlotsStatus(ctx, zone, hc)
	return slots, slots != nil
}

// readB555SlotsStatus also reports an explicit program-unavailable reply.
func (p *vaillantSemanticPoller) readB555SlotsStatus(ctx context.Context, zone, hc byte) ([]int, bool) {
	data, ok := p.readB555Frame(ctx, []byte{b555OpcodeSlotsRead, zone, hc})
	if !ok || len(data) == 0 {
		return nil, false
	}
	if data[0] == b555StatusUnavailable {
		return nil, true
	}
	observation := thermal.EvaluateB555(thermal.B555Selector{Operation: b555OpcodeSlotsRead, Direction: "reply"}, data)
	if observation.Reason != "" {
		return nil, false
	}
	days := [...]string{"monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday"}
	slots := make([]int, len(days))
	for i, day := range days {
		slots[i] = int(observation.Fields[day])
	}
	return slots, false
}

// readB555Timer reads a single timer slot from B555 A5.
func (p *vaillantSemanticPoller) readB555Timer(ctx context.Context, zone, hc, weekday, slotIdx byte) *vaillantScheduleTimerSlot {
	data, ok := p.readB555Frame(ctx, []byte{b555OpcodeTimerRead, zone, hc, weekday, slotIdx})
	if !ok {
		return nil
	}
	observation := thermal.EvaluateB555(thermal.B555Selector{Operation: b555OpcodeTimerRead, Direction: "reply"}, data)
	if observation.Reason != "" {
		return nil
	}
	slot := &vaillantScheduleTimerSlot{
		StartHour:   int(observation.Fields["start_hour"]),
		StartMinute: int(observation.Fields["start_minute"]),
		EndHour:     int(observation.Fields["end_hour"]),
		EndMinute:   int(observation.Fields["end_minute"]),
	}
	tempRaw := observation.Fields["setpoint_raw"]
	if tempRaw != 0xFFFF {
		v := float64(tempRaw) / 10.0
		slot.TemperatureC = &v
		rawInt := int(tempRaw)
		slot.TemperatureRaw = &rawInt
	}
	return slot
}

// b555ProgramSpec defines a (zone, hc) combination to poll.
type b555ProgramSpec struct {
	zone byte
	hc   byte
}

// refreshSchedules polls B555 timer schedules and hands the native programs
// to the publication owner.
func (p *vaillantSemanticPoller) refreshSchedules(ctx context.Context) {
	if p == nil || p.bus == nil || !p.publishing() {
		return
	}

	p.mu.Lock()
	controller := p.controller
	p.mu.Unlock()
	if controller == 0 {
		return
	}

	// Define which (zone, HC) combinations to poll.
	// Per-zone programs: zone 0-2 × heating/cooling
	// Zone-agnostic programs: 0xFF × DHW/CC/Silent
	specs := []b555ProgramSpec{
		{zone: 0x00, hc: b555HCHeating},
		{zone: 0x01, hc: b555HCHeating},
		{zone: 0x02, hc: b555HCHeating},
		{zone: 0x00, hc: b555HCCooling},
		{zone: 0x01, hc: b555HCCooling},
		{zone: 0x02, hc: b555HCCooling},
		{zone: b555ZoneDHW, hc: b555HCDHW},
		{zone: b555ZoneDHW, hc: b555HCCC},
		{zone: b555ZoneDHW, hc: b555HCSilent},
	}

	var programs []vaillantScheduleProgram
	target, witness := p.thermalProgramWitness()

	for _, spec := range specs {
		select {
		case <-ctx.Done():
			return
		default:
		}

		// Step 1: Read config (A3)
		key := thermalProgramKey(spec)
		cfg, unavailable := p.readB555ConfigStatus(ctx, spec.zone, spec.hc)
		if unavailable {
			p.dropThermalProgram(target, witness, key)
		}
		if cfg == nil {
			continue
		}
		p.retainThermalProgramConfig(target, witness, key, cfg)

		hcName := b555HCNames[spec.hc]
		if hcName == "" {
			hcName = fmt.Sprintf("unknown_%d", spec.hc)
		}
		zoneIdx := int(spec.zone)
		if spec.zone == b555ZoneDHW {
			zoneIdx = 255
		}

		prog := vaillantScheduleProgram{
			Zone:   zoneIdx,
			HC:     hcName,
			Config: cfg,
		}

		// Step 2: Read slots per day (A4)
		slotsPerDay, ok := p.readB555Slots(ctx, spec.zone, spec.hc)
		if ok {
			prog.SlotsUsed = slotsPerDay
		}

		// Step 3: Read timer entries (A5) for each day/slot
		maxSlots := cfg.MaxSlots
		if maxSlots <= 0 {
			maxSlots = 3
		}

		days := make([]vaillantScheduleDay, 7)
		for dd := byte(0); dd < 7; dd++ {
			select {
			case <-ctx.Done():
				return
			default:
			}

			day := vaillantScheduleDay{
				Weekday: b555WeekdayNames[dd],
			}

			slotCount := maxSlots
			if ok && int(dd) < len(slotsPerDay) && slotsPerDay[dd] < slotCount {
				slotCount = slotsPerDay[dd]
			}

			for ss := 0; ss < slotCount; ss++ {
				slot := p.readB555Timer(ctx, spec.zone, spec.hc, dd, byte(ss))
				if slot == nil {
					break
				}
				day.Slots = append(day.Slots, *slot)
			}
			if ok {
				p.retainThermalProgramDay(target, witness, key, int(dd), slotCount, day.Slots)
			}
			days[dd] = day
		}
		prog.Days = days

		programs = append(programs, prog)
	}

	if len(programs) > 0 {
		p.publication.publishSchedulePrograms(programs)
	}
	p.refreshThermalGraph()
}
