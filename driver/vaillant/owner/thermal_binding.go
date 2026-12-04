package owner

import (
	"strings"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/input"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

type thermalBindingPosition struct {
	group    byte
	instance byte
}

func isThermalBindingRead(selector input.B524Selector) bool {
	return selector.Opcode == localZones.opcode &&
		(selector.Group == localZones.group && selector.Register == zoneTargetTemp ||
			selector.Group == localCircuits.group && selector.Register == circuitTypeRegister)
}

func (p *vaillantSemanticPoller) recordThermalBinding(request protocol.Frame, selector input.B524Selector, witness registry.QualifiedIdentityWitness, reply []byte) {
	if !witness.Current || witness.IdentityAuthority.Manufacturer != "VAILLANT" || p.nativeDeviceWitness(request.Target) != witness {
		return
	}
	record := input.Record{
		Selector: selector,
		Request:  request.Data, Reply: reply, Replied: true,
		Source: request.Source, Target: request.Target, Clock: p.now(),
	}
	decoded := decodeThermalRegister(record)
	if decoded.Outcome != input.OutcomeValue || (len(reply)-len(decoded.Raw) == 5 && reply[1] != selector.Instance) {
		return
	}
	absent := false
	if selector.Group == localCircuits.group {
		circuitType, ok := decodeB524Uint16(decoded.Raw)
		if !ok {
			return
		}
		absent = absentCircuitType(circuitType)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.installationSession == nil || p.controller != request.Target || p.source != request.Source {
		return
	}
	position := thermalBindingPosition{group: selector.Group, instance: selector.Instance}
	if absent {
		if p.thermalBindingWitnesses[position] == witness {
			delete(p.thermalBindingWitnesses, position)
			p.withdrawControllerPosition(position)
		}
		return
	}
	if p.thermalBindingWitnesses == nil {
		p.thermalBindingWitnesses = make(map[thermalBindingPosition]registry.QualifiedIdentityWitness)
	}
	p.thermalBindingWitnesses[position] = witness
}

func (p *vaillantSemanticPoller) thermalBoundPositions(target byte, statement heat.Statement) (zones, circuits []byte) {
	witness := p.nativeDeviceWitness(target)
	if !witness.Current || witness.IdentityAuthority.Manufacturer != "VAILLANT" ||
		witness.IdentityAuthority.SerialNumber != strings.ToUpper(strings.TrimSpace(statement.ControllerSerial)) {
		return nil, nil
	}
	p.mu.Lock()
	if p.controller == target {
		for _, zone := range statement.Zones {
			if p.thermalBindingWitnesses[thermalBindingPosition{group: localZones.group, instance: zone.Instance}] == witness {
				zones = append(zones, zone.Instance)
			}
		}
		for _, circuit := range statement.Circuits {
			if p.thermalBindingWitnesses[thermalBindingPosition{group: localCircuits.group, instance: circuit.Instance}] == witness {
				circuits = append(circuits, circuit.Instance)
			}
		}
	}
	p.mu.Unlock()
	if (len(zones) != 0 || len(circuits) != 0) && p.nativeDeviceWitness(target) != witness {
		return nil, nil
	}
	return zones, circuits
}
