package owner

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/nativepoints"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

// NativeDevice identifies one acquired device and its retained native data.
type NativeDevice struct {
	// Resource names the device node: the published resource of the controller
	// and the generator, a local name of the instance for the other devices.
	Resource         semreg.ResourceID
	Kind             semreg.DefinitionID
	PointClass       nativepoints.DeviceClass
	PointFamily      string
	PointIdentity    string
	PointSample      func(native.RegisterSelector) (native.RetainedRegister, time.Duration)
	Registers        func() ([]native.RetainedRegister, error)
	Now              func() time.Time
	BoilerConfig     func(context.Context) (native.BoilerConfigAccess, error)
	ControllerConfig func(context.Context, string, *byte, string, string) ([]byte, error)
	// Command resolves the route of an explicit command to this device.
	Command native.DeviceRoute
	// HeatPump marks a heat pump, which has the B512 output commands.
	HeatPump bool
	// ModuleFamily is the B523 family of a function module, 0 for other devices.
	ModuleFamily byte
	schedule     *boundSchedule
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
	p.registerBusDevices()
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
		Registers: p.retainedRegisters(target, authority),
		Command: (boundDeviceCommand{poller: p, target: target, identity: busIdentity{
			manufacturer: authority.Manufacturer, deviceID: authority.DeviceID, serial: authority.SerialNumber,
		}}).resolve,
	}
	snap, found := p.reg.LookupEntrySnapshot(target)
	if found && witness == p.nativeDeviceWitness(target) {
		switch {
		case controller:
			device.PointClass = nativepoints.DeviceClassController
			device.PointFamily = controllerCodebookFamily(snap)
		case isBoilerDeviceSnapshotCandidate(snap):
			device.PointClass = nativepoints.DeviceClassBoiler
		}
	}
	if device.PointClass != "" {
		device.PointIdentity = nativePointIdentity(authority)
		device.PointSample = p.retainedSample(target, authority)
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

// retainedRegisters reads the replies of the device with this authority. It
// refuses once the address no longer carries that qualified identity.
func (p *vaillantSemanticPoller) retainedRegisters(target byte, authority registry.QualifiedIdentityAuthority) func() ([]native.RetainedRegister, error) {
	return func() ([]native.RetainedRegister, error) {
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
	}
}

func (p *vaillantSemanticPoller) retainedSample(target byte, authority registry.QualifiedIdentityAuthority) func(native.RegisterSelector) (native.RetainedRegister, time.Duration) {
	return func(selector native.RegisterSelector) (native.RetainedRegister, time.Duration) {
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

// busIdentity is the identity a device reports. The serial is empty for a
// device that reports none.
type busIdentity struct {
	manufacturer, deviceID, serial string
}

func snapshotBusIdentity(snap registry.DeviceEntrySnapshot) busIdentity {
	normalize := func(value string) string { return strings.ToUpper(strings.TrimSpace(value)) }
	return busIdentity{
		manufacturer: normalize(snap.Manufacturer), deviceID: normalize(snap.DeviceID), serial: normalize(snap.SerialNumber),
	}
}

// busDeviceName is the node name given to a heat pump, an interface unit or a
// function module during this instance.
type busDeviceName struct {
	class, deviceID, serial string
	target                  byte
	name                    semreg.ResourceID
}

// busDeviceName keeps one name for one device. A serial identifies the device
// at any address; without one the name comes from the bus position. A device
// whose serial arrives after it was named keeps its name.
func (p *vaillantSemanticPoller) busDeviceName(class string, target byte, identity busIdentity) semreg.ResourceID {
	for i := range p.busDeviceNames {
		known := &p.busDeviceNames[i]
		if identity.serial != "" && known.class == class && known.deviceID == identity.deviceID && known.serial == identity.serial {
			known.target = target
			return known.name
		}
	}
	for i := range p.busDeviceNames {
		known := &p.busDeviceNames[i]
		if known.class == class && known.target == target && known.deviceID == identity.deviceID && known.serial == "" {
			known.serial = identity.serial
			return known.name
		}
	}
	name := semreg.ResourceID(fmt.Sprintf("native.%s.address_%02x", class, target))
	if identity.serial != "" {
		name = semreg.ResourceID("native." + class + "." + nativePointIdentity(registry.QualifiedIdentityAuthority{
			Manufacturer: identity.manufacturer, DeviceID: identity.deviceID, SerialNumber: identity.serial,
		}))
	}
	// A device that moved keeps its position name, so a later device at that position needs another one.
	for i, base := 2, name; slices.ContainsFunc(p.busDeviceNames, func(known busDeviceName) bool { return known.name == name }); i++ {
		name = semreg.ResourceID(fmt.Sprintf("%s.%d", base, i))
	}
	p.busDeviceNames = append(p.busDeviceNames, busDeviceName{
		class: class, deviceID: identity.deviceID, serial: identity.serial, target: target, name: name,
	})
	return name
}

// registerBusDevices registers the heat pumps, heat-pump interface units and
// function modules of the inventory. It reads the registry only and sends
// nothing. These devices need no published resource and no serial number.
func (p *vaillantSemanticPoller) registerBusDevices() {
	if p.registerNativeDevice == nil || p.reg == nil {
		return
	}
	p.busDeviceMu.Lock()
	defer p.busDeviceMu.Unlock()
	p.reg.IterateSnapshots(func(snap registry.DeviceEntrySnapshot) bool {
		p.registerBusDevice(snap)
		return true
	})
}

func (p *vaillantSemanticPoller) registerBusDevice(snap registry.DeviceEntrySnapshot) {
	identity := snapshotBusIdentity(snap)
	target := snapshotTargetAddressForRouting(snap)
	if identity.manufacturer != "VAILLANT" || protocol.AddressClassOf(target) != protocol.AddressClassSlave {
		return
	}
	device := NativeDevice{Kind: "resource.equipment", Now: p.now}
	var class string
	var pointClass nativepoints.DeviceClass
	switch id := normalizeDeviceID(snap.DeviceID); {
	case id == "VR70":
		class, device.ModuleFamily = "function_module_vr_70", 3
	case id == "VR71":
		class, device.ModuleFamily = "function_module_vr_71", 5
	case strings.HasPrefix(id, "HMU"):
		class, pointClass = "heat_pump_interface_unit", nativepoints.DeviceClassHeatPumpInterfaceUnit
	case isHeatPumpDeviceSnapshotCandidate(snap, p.catalog, p.catalogErr):
		class, device.HeatPump, device.Kind = "heat_pump", true, "resource.heat_generator"
		if id == "EHP00" {
			pointClass = nativepoints.DeviceClassHeatPump
		}
	default:
		return
	}
	device.Resource = p.busDeviceName(class, target, identity)
	authority := registry.QualifiedIdentityAuthority{
		Manufacturer: identity.manufacturer, DeviceID: identity.deviceID, SerialNumber: identity.serial,
	}
	device.Registers = p.retainedRegisters(target, authority)
	device.Command = (boundDeviceCommand{poller: p, target: target, identity: identity}).resolve
	// Retained points are bound to a qualified identity, which needs a serial.
	if pointClass != "" && p.nativeDeviceWitness(target).IdentityAuthority == authority && identity.serial != "" {
		device.PointClass = pointClass
		device.PointIdentity = nativePointIdentity(authority)
		device.PointSample = p.retainedSample(target, authority)
	}
	if err := p.registerNativeDevice(device); err != nil {
		log.Printf("native device registration failed address=0x%02x: %v", target, err)
	}
}

var errDeviceCommandRoute = errors.New("device command route is no longer admitted")

// boundDeviceCommand is the command route of the device with one identity at one address.
type boundDeviceCommand struct {
	poller   *vaillantSemanticPoller
	target   byte
	identity busIdentity
}

type deviceCommandRoute struct {
	boundDeviceCommand
	source       byte
	installation context.Context
	timeout      time.Duration
	witness      registry.QualifiedIdentityWitness
}

// resolve reads the source that is admitted now. Source address zero is a valid
// initiator, so the suspension of the acquisition decides, not the source byte.
func (b boundDeviceCommand) resolve(ctx context.Context) (native.DeviceAccess, error) {
	p := b.poller
	p.mu.Lock()
	route := deviceCommandRoute{boundDeviceCommand: b, source: p.source, installation: p.installationCtx, timeout: p.requestTimeout}
	p.mu.Unlock()
	route.witness = p.nativeDeviceWitness(b.target)
	if route.timeout <= 0 {
		route.timeout = 2 * time.Second
	}
	if !route.current(ctx) {
		return native.DeviceAccess{}, errDeviceCommandRoute
	}
	return native.DeviceAccess{Source: route.source, Target: b.target, Send: route.send}, nil
}

func (r deviceCommandRoute) current(ctx context.Context) bool {
	p := r.poller
	if ctx.Err() != nil || r.installation == nil || r.installation.Err() != nil || p.reg == nil {
		return false
	}
	schedule := semanticPollSchedule{pollMu: &p.pollMu}
	if _, suspended := schedule.suspension(); suspended {
		return false
	}
	p.mu.Lock()
	routed := p.source == r.source && p.installationCtx == r.installation
	p.mu.Unlock()
	snap, found := p.reg.LookupEntrySnapshot(r.target)
	return routed && found && snapshotBusIdentity(snap) == r.identity && p.nativeDeviceWitness(r.target) == r.witness
}

// send transmits a command once: a command is never repeated on its own.
func (r deviceCommandRoute) send(ctx context.Context, frame protocol.Frame) (*protocol.Frame, error) {
	p := r.poller
	p.readMu.Lock()
	defer p.readMu.Unlock()
	if p.bus == nil || frame.Source != r.source || frame.Target != r.target || !r.current(ctx) {
		return nil, errDeviceCommandRoute
	}
	reqCtx, cancel := context.WithTimeout(ctx, r.timeout)
	stop := context.AfterFunc(r.installation, cancel)
	defer stop()
	defer cancel()
	delivery, reply, err := p.bus.SendOnce(reqCtx, frame)
	switch delivery {
	case protocol.RequestNotSent:
		return nil, fmt.Errorf("device command not sent: %w", errors.Join(errDeviceCommandRoute, err))
	case protocol.RequestSent:
		if errors.Is(err, ebuserrors.ErrNACK) {
			return nil, fmt.Errorf("device command rejected by target: %w", err)
		}
		if err == nil && !r.current(ctx) {
			err = errDeviceCommandRoute
		}
		if err != nil {
			return nil, fmt.Errorf("device command sent, outcome unverified: %w", err)
		}
		return reply, nil
	default:
		return nil, fmt.Errorf("device command delivery unknown: %v", err)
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
