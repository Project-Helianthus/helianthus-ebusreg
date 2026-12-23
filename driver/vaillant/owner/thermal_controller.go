package owner

import (
	"bytes"
	"strings"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/input"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

type controllerThermalState struct {
	start      time.Time
	samples    map[input.B524Selector]dhwThermalSample
	zoneLimits map[byte]zoneLimitObservation
}

func controllerThermalRead(selector input.B524Selector) bool {
	return selector.Opcode == input.OpcodeLocal && heat.ControllerFactRead(heat.Reading{
		Group: selector.Group, Instance: selector.Instance, Register: selector.Register,
	})
}

func (p *vaillantSemanticPoller) retainThermalController(request protocol.Frame, selector input.B524Selector, witness registry.QualifiedIdentityWitness, reply []byte, fresh time.Duration) {
	record := input.Record{
		Selector: selector, Request: request.Data, Reply: bytes.Clone(reply), Replied: true,
		Source: request.Source, Target: request.Target, Clock: p.now(),
	}
	result := decodeThermalRegister(record)
	// The circuit special-function table documents 255 as a code, not as an
	// absent value: it has to replace the code retained before it.
	if selector.Group == localCircuits.group && selector.Register == circuitSpecialFunctionMode &&
		result.Reason == input.ReasonSentinel && bytes.Equal(result.Raw, []byte{0xff}) {
		result.Outcome, result.Value.Text = input.OutcomeValue, "255"
	}
	if result.Outcome != input.OutcomeValue || (len(reply)-len(result.Raw) == 5 && reply[1] != selector.Instance) {
		return
	}
	p.retainControllerResult(request, selector, witness, result, fresh)
}

func (p *vaillantSemanticPoller) retainControllerResult(request protocol.Frame, selector input.B524Selector, witness registry.QualifiedIdentityWitness, result input.Result, fresh time.Duration) {
	if !witness.Current || witness.IdentityAuthority.Manufacturer != "VAILLANT" || witness != p.nativeDeviceWitness(request.Target) {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.installationSession == nil || p.controller != request.Target || p.source != request.Source {
		return
	}
	state := &p.controllerThermal
	if state.samples == nil {
		state.start = result.AcquiredAt
		state.samples = make(map[input.B524Selector]dhwThermalSample)
	}
	if prior := state.samples[selector]; prior.witness == witness && prior.source == request.Source &&
		prior.result.AcquiredAt.After(result.AcquiredAt) {
		return
	}
	fresh = p.zoneHoldFreshnessLocked(selector, witness, fresh)
	state.samples[selector] = dhwThermalSample{witness: witness, source: request.Source, result: result, fresh: fresh}
}

func (p *vaillantSemanticPoller) observeSweptControllerRead(request protocol.Frame, row native.RegisterRead, witness registry.QualifiedIdentityWitness, reply []byte, at time.Time, fresh time.Duration) {
	key := row.Selector
	if key.Secondary != vaillantExtRegisterSecondary {
		return
	}
	selector := input.B524Selector{Opcode: key.Opcode, Group: key.Group, Instance: key.Instance, Register: key.Register, Operation: input.OperationRead}
	if controllerWriteAccessRead(selector) {
		p.observeControllerWriteAccess(request, selector, witness, reply)
	}
	if !controllerThermalRead(selector) {
		return
	}
	payload, ok := exactControllerReply(selector, reply)
	if !ok {
		return
	}
	value := row.Retain(payload, at)
	if value.Native == nil {
		return
	}
	p.retainControllerResult(request, selector, witness, input.Result{
		RowID: row.Name, Value: input.Value{Text: value.Native.Native}, Reply: bytes.Clone(reply), AcquiredAt: at,
	}, fresh)
}

func (p *vaillantSemanticPoller) withdrawControllerPosition(position thermalBindingPosition) {
	for selector := range p.controllerThermal.samples {
		if selector.Group == position.group && selector.Instance == position.instance {
			delete(p.controllerThermal.samples, selector)
		}
	}
	for selector := range p.controllerWriteWitnesses {
		if selector.Group == position.group && selector.Instance == position.instance {
			delete(p.controllerWriteWitnesses, selector)
		}
	}
}

func (p *vaillantSemanticPoller) thermalControllerReadings(target byte, serial string) []heat.DHWReading {
	witness := p.nativeDeviceWitness(target)
	if !witness.Current || witness.IdentityAuthority.Manufacturer != "VAILLANT" ||
		witness.IdentityAuthority.SerialNumber != strings.ToUpper(strings.TrimSpace(serial)) {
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
	if p.controller != target {
		return nil
	}
	var readings []heat.DHWReading
	for selector, sample := range p.controllerThermal.samples {
		if sample.witness != witness || sample.source != p.source {
			continue
		}
		reading := heat.Reading{Present: true, Text: sample.result.Value.Text, Family: family, Group: selector.Group,
			Instance: selector.Instance, Register: selector.Register, Poll: sample.result.RowID}
		if raw, ok := parseUint16Token(reading.Text); ok {
			code := int(*raw)
			reading.Code = &code
		}
		readings = append(readings, heat.DHWReading{
			Reading: reading, Reply: sample.result.Reply, ReceivedAt: sample.result.AcquiredAt, EvaluatedAt: now,
			ClockStart: p.controllerThermal.start, FreshFor: sample.fresh, RetainFor: p.dhwStaleTTL,
		})
	}
	return readings
}
