package owner

import (
	"context"
	"errors"
	"log"
	"strings"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

// NativeDevice identifies one acquired device and its retained native data.
type NativeDevice struct {
	Resource         semreg.ResourceID
	Kind             semreg.DefinitionID
	Registers        func() ([]native.RetainedRegister, error)
	Now              func() time.Time
	BoilerConfig     func(context.Context) (native.BoilerConfigAccess, error)
	ControllerConfig func(context.Context, string, *byte, string, string) error
	schedule         *boundSchedule
}

// BindNativeDevices installs the callback for resolved Vaillant device routes.
func (a *Acquisition) BindNativeDevices(register func(NativeDevice) error) {
	a.poller.registerNativeDevice = register
}

func (p *vaillantSemanticPoller) registerNativeDevices(draft thermalDraft, statement heat.Statement) {
	if p.registerNativeDevice == nil {
		return
	}
	p.registerNativeTarget(draft.controller, statement.ControllerSerial, statement, true)
	p.registerNativeTarget(draft.boilerAddress, statement.GeneratorSerial, statement, false)
}

func (p *vaillantSemanticPoller) registerNativeTarget(target byte, serial string, statement heat.Statement, controller bool) {
	witness := p.nativeDeviceWitness(target)
	authority := witness.IdentityAuthority
	if authority.Manufacturer != "VAILLANT" || authority.SerialNumber != strings.ToUpper(strings.TrimSpace(serial)) {
		return
	}
	resource, kind, ok := heat.DeviceResource(statement, controller)
	if !ok {
		return
	}
	device := NativeDevice{
		Resource: resource, Kind: kind, Now: p.now,
		Registers: func() ([]native.RetainedRegister, error) {
			current := p.nativeDeviceWitness(target)
			if current.IdentityAuthority == authority {
				snapshot := p.registerSweep.snapshotForWitness(target, &current)
				if current == p.nativeDeviceWitness(target) {
					return snapshot, nil
				}
			}
			return nil, errors.New("retained device route is no longer uniquely observed")
		},
	}
	if controller {
		device.schedule = &boundSchedule{poller: p, target: target, authority: authority}
		device.ControllerConfig = (boundControllerConfig{poller: p, target: target, authority: authority}).SetControllerConfig
	} else if snap, found := p.reg.LookupEntrySnapshot(target); found &&
		isBoilerDeviceSnapshotCandidate(snap) && witness == p.nativeDeviceWitness(target) {
		binding := boundBoilerConfig{poller: p, target: target, authority: authority}
		device.BoilerConfig = binding.resolve
	}
	if err := p.registerNativeDevice(device); err != nil {
		log.Printf("native device registration failed address=0x%02x: %v", target, err)
	}
}

func (p *vaillantSemanticPoller) nativeDeviceWitness(target byte) registry.QualifiedIdentityWitness {
	var witness registry.QualifiedIdentityWitness
	p.reg.WithCurrentQualifiedIdentityWitness(target, func(current registry.QualifiedIdentityWitness) {
		witness = current
	})
	return witness
}
