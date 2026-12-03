package owner

import (
	"strings"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/input"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

func (p *vaillantSemanticPoller) recordThermalZoneBinding(request protocol.Frame, instance byte, witness registry.QualifiedIdentityWitness, reply []byte) {
	if !witness.Current || witness.IdentityAuthority.Manufacturer != "VAILLANT" || p.nativeDeviceWitness(request.Target) != witness {
		return
	}
	record := input.Record{
		Selector: input.B524Selector{Opcode: localZones.opcode, Group: localZones.group, Instance: instance, Register: zoneTargetTemp, Operation: input.OperationRead},
		Request:  request.Data, Reply: reply, Replied: true,
		Source: request.Source, Target: request.Target, Clock: p.now(),
	}
	if decodeThermalRegister(record).Outcome != input.OutcomeValue {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.installationSession == nil || p.controller != request.Target || p.source != request.Source {
		return
	}
	if p.zoneBindingWitnesses == nil {
		p.zoneBindingWitnesses = make(map[byte]registry.QualifiedIdentityWitness)
	}
	p.zoneBindingWitnesses[instance] = witness
}

func (p *vaillantSemanticPoller) thermalBoundZones(target byte, statement heat.Statement) []byte {
	witness := p.nativeDeviceWitness(target)
	if !witness.Current || witness.IdentityAuthority.Manufacturer != "VAILLANT" ||
		witness.IdentityAuthority.SerialNumber != strings.ToUpper(strings.TrimSpace(statement.ControllerSerial)) {
		return nil
	}
	p.mu.Lock()
	var bound []byte
	if p.controller == target {
		for _, zone := range statement.Zones {
			if p.zoneBindingWitnesses[zone.Instance] == witness {
				bound = append(bound, zone.Instance)
			}
		}
	}
	p.mu.Unlock()
	if len(bound) != 0 && p.nativeDeviceWitness(target) != witness {
		return nil
	}
	return bound
}
