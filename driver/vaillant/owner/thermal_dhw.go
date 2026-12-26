package owner

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/thermal"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/input"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

type dhwThermalSample struct {
	witness registry.QualifiedIdentityWitness
	source  byte
	result  input.Result
	fresh   time.Duration
}

type dhwThermalState struct {
	start          time.Time
	samples        map[uint16]dhwThermalSample
	setpointLimits *dhwLimitObservation
	// sources holds the last hot-water reply of each boiler and heat pump, by
	// its address. sourcesStart is the origin of their monotonic clock.
	sourcesStart time.Time
	sources      map[byte]dhwHeatSample
}

type dhwHeatSample struct {
	witness  registry.QualifiedIdentityWitness
	source   byte
	register uint16
	pump     bool
	demand   bool
	reply    []byte
	at       time.Time
	fresh    time.Duration
}

var (
	boilerDHWDemandSelector = native.RegisterSelector{Primary: vaillantB509Primary, Secondary: vaillantB509Secondary, Opcode: vaillantB509OpcodeRead, Register: boilerB509DhwDemandActive}
	// The documented heat-pump registers that name hot water: the compressor's
	// hot-water starts of a heat pump and the hot-water operating time of a
	// heat pump interface unit.
	heatPumpDHWStartsSelector = native.RegisterSelector{Primary: vaillantB509Primary, Secondary: vaillantB509Secondary, Opcode: vaillantB509OpcodeRead, Register: 0xA800}
	heatPumpDHWTimeSelector   = native.RegisterSelector{Primary: vaillantB509Primary, Secondary: vaillantB509Secondary, Opcode: 0x54, Group: 0x02, Register: 0xBC0B}
)

// retainDHWHeatSource keeps the reply that shows a heat generator as a source
// of hot water. A reply without a value keeps the earlier one.
func (p *vaillantSemanticPoller) retainDHWHeatSource(request protocol.Frame, selector native.RegisterSelector, witness registry.QualifiedIdentityWitness, reply, payload []byte, fresh time.Duration) {
	if selector != boilerDHWDemandSelector && selector != heatPumpDHWStartsSelector && selector != heatPumpDHWTimeSelector {
		return
	}
	if !witness.Current || witness.IdentityAuthority.Manufacturer != "VAILLANT" || witness != p.nativeDeviceWitness(request.Target) {
		return
	}
	device, ok := p.reg.LookupEntrySnapshot(request.Target)
	if !ok {
		return
	}
	sample := dhwHeatSample{witness: witness, source: request.Source, register: selector.Register, reply: bytes.Clone(reply), fresh: fresh}
	id := normalizeDeviceID(device.DeviceID)
	switch {
	case selector == boilerDHWDemandSelector && isBoilerDeviceSnapshotCandidate(device):
		demand, ok := decodeOnOff(payload)
		if !ok {
			return
		}
		sample.demand = demand
	case selector == heatPumpDHWStartsSelector && id == "EHP00", selector == heatPumpDHWTimeSelector && strings.HasPrefix(id, "HMU"):
		// An all-ones counter says that the value is not available.
		if len(payload) != 4 || bytes.Equal(payload, []byte{0xff, 0xff, 0xff, 0xff}) {
			return
		}
		sample.pump = true
	default:
		return
	}
	sample.at = p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.installationSession == nil || p.source != request.Source {
		return
	}
	state := &p.dhwThermal
	if state.sources == nil {
		state.sources = make(map[byte]dhwHeatSample)
	}
	if state.sourcesStart.IsZero() {
		state.sourcesStart = sample.at
	}
	state.sources[request.Target] = sample
}

// thermalDHWHeatSources returns the replies of the boiler and the heat pumps
// that still have the identity they were read from.
func (p *vaillantSemanticPoller) thermalDHWHeatSources(draft thermalDraft, statement heat.Statement) ([]heat.DHWBoilerDemand, []heat.DHWReading) {
	if !statement.HotWater || draft.controller == 0 {
		return nil, nil
	}
	p.mu.Lock()
	targets := make([]byte, 0, len(p.dhwThermal.sources))
	for target := range p.dhwThermal.sources {
		targets = append(targets, target)
	}
	p.mu.Unlock()
	slices.Sort(targets)
	var boilers []heat.DHWBoilerDemand
	var pumps []heat.DHWReading
	for _, target := range targets {
		witness := p.nativeDeviceWitness(target)
		now := p.now()
		p.mu.Lock()
		sample, ok := p.dhwThermal.sources[target]
		start := p.dhwThermal.sourcesStart
		ok = ok && witness.Current && sample.witness == witness && sample.source == p.source &&
			(sample.pump || target == draft.boilerAddress)
		p.mu.Unlock()
		if !ok {
			continue
		}
		reading := heat.DHWReading{
			Reading: heat.Reading{Present: true, Register: sample.register},
			Reply:   sample.reply, ReceivedAt: sample.at, EvaluatedAt: now, ClockStart: start,
			FreshFor: sample.fresh, RetainFor: p.dhwStaleTTL,
		}
		if sample.pump {
			// A refrigerant reply is fresh for one cycle, and a fact is retained
			// longer than it is fresh.
			reading.RetainFor = max(reading.RetainFor, 2*thermal.RefrigerantCycle)
			pumps = append(pumps, reading)
		} else {
			boilers = append(boilers, heat.DHWBoilerDemand{DHWReading: reading, Demand: sample.demand})
		}
	}
	return boilers, pumps
}

func (p *vaillantSemanticPoller) dhwThermalRead(opcode, group, instance byte, register uint16) bool {
	if opcode != localDHW.opcode || group != localDHW.group || instance != dhwInstance ||
		(register != dhwOperationMode && register != dhwTargetTemp && register != dhwCurrentTemp) {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.installationSession != nil
}

func (p *vaillantSemanticPoller) retainThermalDHW(request protocol.Frame, register uint16, witness registry.QualifiedIdentityWitness, reply []byte, fresh time.Duration) time.Time {
	if !witness.Current || witness.IdentityAuthority.Manufacturer != "VAILLANT" || witness != p.nativeDeviceWitness(request.Target) {
		return time.Time{}
	}
	record := input.Record{
		Selector: input.B524Selector{Opcode: localDHW.opcode, Group: localDHW.group, Instance: dhwInstance, Register: register, Operation: input.OperationRead},
		Request:  request.Data, Reply: bytes.Clone(reply), Replied: true,
		Source: request.Source, Target: request.Target, Clock: p.now(),
	}
	result := decodeThermalRegister(record)
	if result.Outcome != input.OutcomeValue {
		return time.Time{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.controller != request.Target || p.source != request.Source {
		return time.Time{}
	}
	state := &p.dhwThermal
	if state.samples == nil {
		state.start = record.Clock
		state.samples = make(map[uint16]dhwThermalSample)
	}
	state.samples[register] = dhwThermalSample{witness: witness, source: request.Source, result: result, fresh: fresh}
	return result.AcquiredAt
}

// bufferSensorRows decode the buffer sensors, which have no row in the input
// inventory. The catalogue refresh reads them, so the sweep leaves them out.
func bufferSensorRows() []input.Row {
	row := func(register uint16) input.Row {
		return input.Row{ID: fmt.Sprintf("thermal.buffer_sensor.%04x", register), Opcode: localRegulator.opcode,
			Operation: input.OperationRead, Group: localRegulator.group, Register: register,
			Decodes: []input.Decode{{Purpose: input.PurposeValueRead, Codec: input.CodecFloatStrict}}}
	}
	return []input.Row{row(0x009F), row(0x00A0)}
}

func decodeThermalRegister(record input.Record) input.Result {
	selector := record.Selector.(input.B524Selector)
	for _, row := range append(input.ExtendedRows(), bufferSensorRows()...) {
		if !row.Matches(selector) {
			continue
		}
		for _, decode := range row.Decodes {
			if decode.Purpose == input.PurposeValueRead {
				return row.Decode(record, decode)
			}
		}
	}
	return input.Result{}
}

func (p *vaillantSemanticPoller) thermalDHWReadings(target byte, statement heat.Statement) []heat.DHWReading {
	if !statement.HotWater || target == 0 {
		return nil
	}
	witness := p.nativeDeviceWitness(target)
	if !witness.Current || witness.IdentityAuthority.SerialNumber != strings.ToUpper(strings.TrimSpace(statement.ControllerSerial)) {
		return nil
	}
	device, ok := p.reg.LookupEntrySnapshot(target)
	if !ok || p.nativeDeviceWitness(target) != witness {
		return nil
	}
	family := controllerCodebookFamily(device)
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	if target != p.controller {
		return nil
	}
	var readings []heat.DHWReading
	for _, register := range []uint16{dhwOperationMode, dhwTargetTemp, dhwCurrentTemp} {
		sample, ok := p.dhwThermal.samples[register]
		if !ok || sample.witness != witness || sample.source != p.source {
			continue
		}
		reading := heat.Reading{Present: true, Text: sample.result.Value.Text, Family: family, Group: localDHW.group, Instance: dhwInstance, Register: register, Poll: sample.result.RowID}
		if register == dhwOperationMode {
			raw, ok := parseUint16Token(reading.Text)
			if !ok {
				continue
			}
			code := int(*raw)
			reading.Code = &code
		}
		readings = append(readings, heat.DHWReading{
			Reading: reading,
			Reply:   sample.result.Reply, ReceivedAt: sample.result.AcquiredAt, EvaluatedAt: now, ClockStart: p.dhwThermal.start,
			FreshFor: sample.fresh, RetainFor: p.dhwStaleTTL,
		})
	}
	return readings
}
