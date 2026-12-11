package driver

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/nativepoints"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func registerFactoryIndex(registry semdriver.NativeRegistry, instance semdriver.InstanceKey, acquired *owner.Acquisition, admission func() busAdmissionTransition) error {
	bus := busViewSource{acquired: acquired, cadence: acquired.Schedule()["refresh_state"], admission: admission}
	for _, register := range ebusFactoryViewRegistrations {
		if err := register(registry, instance, acquired.RetainedView(), bus.roots()...); err != nil {
			return err
		}
	}
	devices := &factoryDevices{registry: registry, nodes: make(map[semreg.ResourceID]*factoryDeviceNode)}
	acquired.BindNativeDevices(func(device owner.NativeDevice) error {
		return devices.register(device, device.RetainedSchedule())
	})
	return nil
}

type factoryDevices struct {
	mu        sync.Mutex
	registry  semdriver.NativeRegistry
	transport semdriver.NodeRef
	nodes     map[semreg.ResourceID]*factoryDeviceNode
}

type factoryDeviceNode struct {
	ref         semdriver.NodeRef
	route       atomic.Pointer[factoryDeviceRoute]
	snapshots   int
	decoders    int
	schedules   int
	boilers     int
	controllers int
	points      map[semdriver.NodeID]factoryPointNode
	pointSet    factoryPointSet
}

type factoryPointNode struct {
	ref        semdriver.NodeRef
	registered bool
}

type factoryPointSet struct {
	identity, family string
	class            nativepoints.DeviceClass
}

func pointSet(device owner.NativeDevice) factoryPointSet {
	return factoryPointSet{identity: device.PointIdentity, family: device.PointFamily, class: device.PointClass}
}

type factoryDeviceRoute struct {
	device   owner.NativeDevice
	schedule output.ScheduleSource
}

func (n *factoryDeviceNode) registers() ([]native.RetainedRegister, error) {
	return n.route.Load().device.Registers()
}

func (n *factoryDeviceNode) boilerConfig(ctx context.Context) (native.BoilerConfigAccess, error) {
	resolve := n.route.Load().device.BoilerConfig
	if resolve == nil {
		return native.BoilerConfigAccess{}, errors.New("boiler config device route is no longer admitted")
	}
	return resolve(ctx)
}

func (n *factoryDeviceNode) SetControllerConfig(ctx context.Context, surface string, position *byte, field, value string) error {
	writer := n.route.Load().device.ControllerConfig
	if writer == nil {
		return errors.New("controller configuration device route is no longer admitted")
	}
	return writer(ctx, surface, position, field, value)
}

func (n *factoryDeviceNode) now() time.Time {
	return n.route.Load().device.Now()
}

func (n *factoryDeviceNode) SetZoneTimeProgram(ctx context.Context, zone, weekday int, slots []output.MCPTimeProgramSlot) (*output.MCPTimeProgramWriteResult, error) {
	schedule := n.route.Load().schedule
	if schedule == nil {
		return nil, errors.New("time program device route is no longer admitted")
	}
	return schedule.SetZoneTimeProgram(ctx, zone, weekday, slots)
}

func (n *factoryDeviceNode) SetDhwTimeProgram(ctx context.Context, weekday int, slots []output.MCPTimeProgramSlot) (*output.MCPTimeProgramWriteResult, error) {
	schedule := n.route.Load().schedule
	if schedule == nil {
		return nil, errors.New("time program device route is no longer admitted")
	}
	return schedule.SetDhwTimeProgram(ctx, weekday, slots)
}

func (d *factoryDevices) register(device owner.NativeDevice, schedule output.ScheduleSource) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.transport.ID == "" {
		node, err := d.registry.Node(semdriver.NodeSpec{
			Kind: "resource.equipment", Local: transportProvider, Contract: "ebusreg.transport",
		})
		if err != nil {
			return err
		}
		d.transport = node
	}
	node := d.nodes[device.Resource]
	if node == nil {
		ref, err := d.registry.Node(semdriver.NodeSpec{
			Parent: &d.transport, Kind: device.Kind, Local: semdriver.NodeID(device.Resource), Contract: "ebusreg.device",
		})
		if err != nil {
			return err
		}
		node = &factoryDeviceNode{
			ref: ref, points: make(map[semdriver.NodeID]factoryPointNode),
		}
		d.nodes[device.Resource] = node
	}
	node.route.Store(&factoryDeviceRoute{device: device, schedule: schedule})
	const scope = semdriver.ScopeID(Kind)
	for _, register := range ebusFactoryDeviceSnapshots[node.snapshots:] {
		if err := register(d.registry, node.ref, scope, node.registers, node.now); err != nil {
			return err
		}
		node.snapshots++
	}
	for _, register := range ebusFactoryDeviceDecoders[node.decoders:] {
		if err := register(d.registry, node.ref, scope); err != nil {
			return err
		}
		node.decoders++
	}
	if schedule != nil {
		for _, register := range ebusFactoryScheduleRegistrations[node.schedules:] {
			if err := register(d.registry, node.ref, scope, node); err != nil {
				return err
			}
			node.schedules++
		}
	}
	if device.ControllerConfig != nil {
		for _, register := range ebusFactoryControllerRegistrations[node.controllers:] {
			if err := register(d.registry, node.ref, scope, node); err != nil {
				return err
			}
			node.controllers++
		}
	}
	if device.BoilerConfig != nil {
		for _, register := range ebusFactoryBoilerRegistrations[node.boilers:] {
			if err := register(d.registry, node.ref, scope, node.boilerConfig); err != nil {
				return err
			}
			node.boilers++
		}
	}
	if observed, ok := d.registry.(semdriver.ObservedNativeRegistry); ok && device.PointSample != nil && device.PointIdentity != "" && node.pointSet != pointSet(device) {
		return node.registerPoints(observed, device, scope)
	}
	return nil
}

func (n *factoryDeviceNode) registerPoints(registry semdriver.ObservedNativeRegistry, device owner.NativeDevice, scope semdriver.ScopeID) error {
	set := pointSet(device)
	for _, member := range native.RetainedPointMembers(set.class, set.family, scope) {
		id := member.NodeID(set.identity)
		point := n.points[id]
		if point.registered {
			continue
		}
		if point.ref.ID == "" {
			ref, err := registry.Node(semdriver.NodeSpec{
				Parent: &n.ref, Kind: semreg.DefinitionID("native.device." + set.class), Local: id, Contract: "ebusreg.retained_point",
			})
			if err != nil {
				return err
			}
			point.ref = ref
			n.points[id] = point
		}
		if err := registry.ObserveMember(point.ref, member.Spec, func(ctx context.Context) (semdriver.NativeObservation, error) {
			current := n.route.Load().device
			if pointSet(current) != set || current.PointSample == nil {
				return semdriver.NativeObservation{Absent: true}, nil
			}
			return member.Reader(current.PointSample, current.Now)(ctx)
		}); err != nil {
			return err
		}
		point.registered = true
		n.points[id] = point
	}
	n.pointSet = set
	return nil
}
