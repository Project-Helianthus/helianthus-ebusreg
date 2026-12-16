package owner

import (
	"time"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/input"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/nativepoints"
)

func (p *vaillantSemanticPoller) retainScheduledB524Read(target byte, selector input.B524Selector, witness registry.QualifiedIdentityWitness, reply []byte, at time.Time) {
	if !witness.Current {
		return
	}
	raw, ok := exactControllerReply(selector, reply)
	if !ok {
		return
	}
	key := sweepKey{target: target, RegisterSelector: native.RegisterSelector{
		Primary: vaillantExtRegisterPrimary, Secondary: vaillantExtRegisterSecondary,
		Opcode: selector.Opcode, Group: selector.Group, Instance: selector.Instance, Register: selector.Register,
	}}
	p.retainScheduledRegister(key, witness, raw, at)
}

func (p *vaillantSemanticPoller) retainScheduledRegister(key sweepKey, witness registry.QualifiedIdentityWitness, raw []byte, at time.Time) {
	if !witness.Current || witness.Address != key.target || witness.IdentityAuthority.Manufacturer != "VAILLANT" {
		return
	}
	device, found := p.reg.LookupEntrySnapshot(key.target)
	if !found {
		return
	}

	class := nativepoints.DeviceClassController
	var family string
	var instances map[native.RegisterGroup][]byte
	if key.Secondary == vaillantB509Secondary {
		if !isBoilerDeviceSnapshotCandidate(device) {
			return
		}
		class = nativepoints.DeviceClassBoiler
	} else {
		family = controllerCodebookFamily(device)
		instances = p.registerSweepInstances()
		// Foreground discovery reads details before publishing the new instance.
		group := native.RegisterGroup{Opcode: key.Opcode, Group: key.Group}
		instances[group] = append(instances[group], key.Instance)
	}

	for _, read := range native.RegisterSweep(class, family, instances, nil) {
		if read.Selector != key.RegisterSelector {
			continue
		}
		if read.Retain(raw, at).DecodeError != nil {
			return
		}
		freshness, _ := p.sweepFreshness(sweepWatch(key), key.Opcode)
		p.storeQualifiedSweepSample(key, witness, sweepSample{
			read: read, raw: raw, at: at, freshness: freshness,
		})
		return
	}
}

func (p *vaillantSemanticPoller) storeQualifiedSweepSample(key sweepKey, witness registry.QualifiedIdentityWitness, sample sweepSample) bool {
	stored := false
	p.reg.WithCurrentQualifiedIdentityContinuity(key.target, func(current registry.QualifiedIdentityWitness, continuity registry.QualifiedIdentityContinuity) {
		if current == witness {
			sample.continuity = continuity
			p.registerSweep.storeSample(key, sample)
			stored = true
		}
	})
	return stored
}
