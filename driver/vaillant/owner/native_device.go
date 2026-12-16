package owner

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/nativepoints"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

// NativeDevice identifies one acquired device and its retained native data.
type NativeDevice struct {
	Resource         semreg.ResourceID
	Kind             semreg.DefinitionID
	PointClass       nativepoints.DeviceClass
	PointFamily      string
	PointIdentity    string
	PointSample      func(native.RegisterSelector) (native.RetainedRegister, time.Duration)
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
			var snapshot []native.RetainedRegister
			resolved := false
			p.reg.WithCurrentQualifiedIdentityContinuity(target, func(current registry.QualifiedIdentityWitness, continuity registry.QualifiedIdentityContinuity) {
				if current.IdentityAuthority == authority {
					snapshot = p.registerSweep.snapshotForContinuity(target, &continuity)
					resolved = true
				}
			})
			if resolved {
				return snapshot, nil
			}
			return nil, errors.New("retained device route is no longer uniquely observed")
		},
	}
	snap, found := p.reg.LookupEntrySnapshot(target)
	if found && witness == p.nativeDeviceWitness(target) {
		switch {
		case controller:
			device.PointClass = nativepoints.DeviceClassController
			device.PointFamily = controllerCodebookFamily(snap)
		case isBoilerDeviceSnapshotCandidate(snap):
			device.PointClass = nativepoints.DeviceClassBoiler
		case normalizeDeviceID(snap.DeviceID) == "EHP00":
			device.PointClass = nativepoints.DeviceClassHeatPump
		case strings.HasPrefix(normalizeDeviceID(snap.DeviceID), "HMU"):
			device.PointClass = nativepoints.DeviceClassHeatPumpInterfaceUnit
		}
	}
	if device.PointClass != "" {
		device.PointIdentity = nativePointIdentity(authority)
		device.PointSample = func(selector native.RegisterSelector) (native.RetainedRegister, time.Duration) {
			key := sweepKey{target: target, RegisterSelector: selector}
			var sample sweepSample
			p.reg.WithCurrentQualifiedIdentityContinuity(target, func(current registry.QualifiedIdentityWitness, continuity registry.QualifiedIdentityContinuity) {
				if current.IdentityAuthority != authority {
					return
				}
				if retained, ok := p.registerSweep.sample(key); ok && retained.continuity == continuity {
					sample = retained
				}
			})
			if sample.at.IsZero() {
				return native.RetainedRegister{}, 0
			}
			_, ttl := p.sweepFreshness(sweepWatch(key), selector.Opcode)
			return sample.read.Retain(sample.raw, sample.at), ttl
		}
	}
	if controller {
		device.schedule = &boundSchedule{poller: p, target: target, authority: authority}
		device.ControllerConfig = (boundControllerConfig{poller: p, target: target, authority: authority}).SetControllerConfig
	} else if device.PointClass == nativepoints.DeviceClassBoiler {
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

func nativePointIdentity(authority registry.QualifiedIdentityAuthority) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%q/%q/%q",
		authority.Manufacturer, authority.DeviceID, authority.SerialNumber))))
}
