package owner

import (
	"strings"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

type thermalProgramKey struct{ zone, hc byte }

type thermalProgramSample struct {
	witness registry.QualifiedIdentityWitness
	source  byte
	maximum byte
	stated  time.Time
	days    [7]heat.ProgramDay
}

type thermalProgramState struct {
	start   time.Time
	samples map[thermalProgramKey]thermalProgramSample
}

// publishesThermalProgram reports whether the graph carries the program: the
// heating program of a zone, or the hot-water program. The other timer programs
// stay in the native schedule reply.
func publishesThermalProgram(key thermalProgramKey) bool {
	return key.hc == b555HCHeating && key.zone != b555ZoneDHW || key == thermalProgramKey{b555ZoneDHW, b555HCDHW}
}

// thermalProgramWitness is the identity of the controller a program read is
// about to address.
func (p *vaillantSemanticPoller) thermalProgramWitness() (byte, registry.QualifiedIdentityWitness) {
	p.mu.Lock()
	target := p.controller
	p.mu.Unlock()
	return target, p.nativeDeviceWitness(target)
}

// retainThermalProgram changes the retained program of the controller that
// answered. A sample of another identity or source is discarded first.
func (p *vaillantSemanticPoller) retainThermalProgram(target byte, witness registry.QualifiedIdentityWitness, key thermalProgramKey, change func(*thermalProgramSample, time.Time)) {
	if !publishesThermalProgram(key) || !witness.Current || witness.IdentityAuthority.Manufacturer != "VAILLANT" ||
		witness != p.nativeDeviceWitness(target) {
		return
	}
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.installationSession == nil || p.controller != target {
		return
	}
	state := &p.thermalPrograms
	if state.samples == nil {
		state.start = now
		state.samples = make(map[thermalProgramKey]thermalProgramSample)
	}
	sample := state.samples[key]
	if sample.witness != witness || sample.source != p.source {
		sample = thermalProgramSample{witness: witness, source: p.source}
	}
	change(&sample, now)
	state.samples[key] = sample
}

func (p *vaillantSemanticPoller) retainThermalProgramConfig(target byte, witness registry.QualifiedIdentityWitness, key thermalProgramKey, config *vaillantScheduleConfig) {
	p.retainThermalProgram(target, witness, key, func(sample *thermalProgramSample, at time.Time) {
		sample.maximum, sample.stated = byte(config.MaxSlots), at
	})
}

// retainThermalProgramDay keeps a weekday only when every period the
// controller counts for it was read. An incomplete reading keeps the last one.
func (p *vaillantSemanticPoller) retainThermalProgramDay(target byte, witness registry.QualifiedIdentityWitness, key thermalProgramKey, weekday, counted int, slots []vaillantScheduleTimerSlot) {
	if len(slots) != counted || weekday < 0 || weekday >= 7 {
		return
	}
	periods := make([]heat.ProgramPeriod, len(slots))
	for i, slot := range slots {
		periods[i] = heat.ProgramPeriod{
			StartHour: byte(slot.StartHour), StartMinute: byte(slot.StartMinute),
			EndHour: byte(slot.EndHour), EndMinute: byte(slot.EndMinute),
		}
		if slot.TemperatureRaw != nil {
			raw := uint16(*slot.TemperatureRaw)
			periods[i].Temperature = &raw
		}
	}
	p.retainThermalProgram(target, witness, key, func(sample *thermalProgramSample, at time.Time) {
		sample.days[weekday] = heat.ProgramDay{ReceivedAt: at, Periods: periods}
	})
}

// dropThermalProgram removes a program the controller states it does not offer.
func (p *vaillantSemanticPoller) dropThermalProgram(target byte, witness registry.QualifiedIdentityWitness, key thermalProgramKey) {
	if !witness.Current || witness != p.nativeDeviceWitness(target) {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.controller == target {
		delete(p.thermalPrograms.samples, key)
	}
}

// thermalProgramStatement is the retained programs of the named controller. A
// program is current until the next schedule read is due and is then retained
// stale for the configured stale time.
func (p *vaillantSemanticPoller) thermalProgramStatement(target byte, statement heat.Statement) []heat.Program {
	if target == 0 {
		return nil
	}
	witness := p.nativeDeviceWitness(target)
	if !witness.Current || witness.IdentityAuthority.SerialNumber != strings.ToUpper(strings.TrimSpace(statement.ControllerSerial)) {
		return nil
	}
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	if target != p.controller {
		return nil
	}
	keys := []thermalProgramKey{{b555ZoneDHW, b555HCDHW}}
	for _, zone := range statement.Zones {
		keys = append(keys, thermalProgramKey{zone.Instance, b555HCHeating})
	}
	var programs []heat.Program
	for _, key := range keys {
		sample, ok := p.thermalPrograms.samples[key]
		if !ok || sample.witness != witness || sample.source != p.source {
			continue
		}
		program := heat.Program{
			HotWater: key.zone == b555ZoneDHW, MaximumPeriods: sample.maximum, StatedAt: sample.stated, Days: sample.days,
			EvaluatedAt: now, ClockStart: p.thermalPrograms.start,
			FreshFor: p.scheduleInterval, RetainFor: p.scheduleInterval + p.dhwStaleTTL,
		}
		if !program.HotWater {
			program.Zone = key.zone
		}
		programs = append(programs, program)
	}
	return programs
}
