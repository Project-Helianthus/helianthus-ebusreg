package owner

import (
	"bytes"
	"strings"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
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

func decodeThermalRegister(record input.Record) input.Result {
	selector := record.Selector.(input.B524Selector)
	for _, row := range input.ExtendedRows() {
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
