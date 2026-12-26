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
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func registerFactoryIndex(registry semdriver.NativeRegistry, instance semdriver.InstanceKey, acquired *owner.Acquisition, roots ...output.QueryViewRoot) error {
	_, err := registerFactoryDevices(registry, instance, acquired, roots...)
	return err
}

// registerFactoryDevices registers the indexed views and returns the device
// nodes of the instance, which share one transport node.
func registerFactoryDevices(registry semdriver.NativeRegistry, instance semdriver.InstanceKey, acquired *owner.Acquisition, roots ...output.QueryViewRoot) (*factoryDevices, error) {
	for _, register := range ebusFactoryViewRegistrations {
		if err := register(registry, instance, acquired.RetainedView(), roots...); err != nil {
			return nil, err
		}
	}
	devices := &factoryDevices{registry: registry, nodes: make(map[semreg.ResourceID]*factoryDeviceNode)}
	acquired.BindNativeDevices(func(device owner.NativeDevice) error {
		return devices.register(device, device.RetainedSchedule())
	})
	return devices, nil
}

// transportNode registers the transport node once; the caller holds mu.
func (d *factoryDevices) transportNode() error {
	if d.transport.ID != "" {
		return nil
	}
	node, err := d.registry.Node(semdriver.NodeSpec{
		Kind: "resource.equipment", Local: transportProvider, Contract: "ebusreg.transport",
	})
	if err != nil {
		return err
	}
	d.transport = node
	return nil
}

// vendorNode registers one device node of another maker under the transport.
func (d *factoryDevices) vendorNode(spec semdriver.NodeSpec) (semdriver.NodeRef, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.transportNode(); err != nil {
		return semdriver.NodeRef{}, err
	}
	spec.Parent = &d.transport
	return d.registry.Node(spec)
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
	symbolic    bool
	heatPump    bool
	module      bool
	points      map[semdriver.NodeID]factoryPointNode
	pointSet    native.RetainedPointSource
}

type factoryPointNode struct {
	ref        semdriver.NodeRef
	registered bool
}

func pointSet(device owner.NativeDevice) native.RetainedPointSource {
	return native.RetainedPointSource{
		Resource: device.Resource, Authority: device.PointIdentity, Class: device.PointClass, Family: device.PointFamily,
	}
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

func (n *factoryDeviceNode) command(ctx context.Context) (native.DeviceAccess, error) {
	resolve := n.route.Load().device.Command
	if resolve == nil {
		return native.DeviceAccess{}, errors.New("device command route is no longer admitted")
	}
	return resolve(ctx)
}

func (n *factoryDeviceNode) SetControllerConfig(ctx context.Context, surface string, position *byte, field, value string) ([]byte, error) {
	writer := n.route.Load().device.ControllerConfig
	if writer == nil {
		return nil, errors.New("controller configuration device route is no longer admitted")
	}
	return writer(ctx, surface, position, field, value)
}

func (n *factoryDeviceNode) now() time.Time {
	return n.route.Load().device.Now()
}

func (n *factoryDeviceNode) scheduleSource() (output.ScheduleSource, error) {
	schedule := n.route.Load().schedule
	if schedule == nil {
		return nil, errors.New("time program device route is no longer admitted")
	}
	return schedule, nil
}

func (n *factoryDeviceNode) SetZoneTimeProgram(ctx context.Context, kind string, zone, weekday int, slots []output.MCPTimeProgramSlot) (*output.MCPTimeProgramWriteResult, error) {
	schedule, err := n.scheduleSource()
	if err != nil {
		return nil, err
	}
	return schedule.SetZoneTimeProgram(ctx, kind, zone, weekday, slots)
}

func (n *factoryDeviceNode) SetDhwTimeProgram(ctx context.Context, weekday int, slots []output.MCPTimeProgramSlot) (*output.MCPTimeProgramWriteResult, error) {
	schedule, err := n.scheduleSource()
	if err != nil {
		return nil, err
	}
	return schedule.SetDhwTimeProgram(ctx, weekday, slots)
}

func (n *factoryDeviceNode) SetCirculationTimeProgram(ctx context.Context, weekday int, slots []output.MCPTimeProgramSlot) (*output.MCPTimeProgramWriteResult, error) {
	schedule, err := n.scheduleSource()
	if err != nil {
		return nil, err
	}
	return schedule.SetCirculationTimeProgram(ctx, weekday, slots)
}

func (n *factoryDeviceNode) SetSilentTimeProgram(ctx context.Context, weekday int, slots []output.MCPTimeProgramSlot) (*output.MCPTimeProgramWriteResult, error) {
	schedule, err := n.scheduleSource()
	if err != nil {
		return nil, err
	}
	return schedule.SetSilentTimeProgram(ctx, weekday, slots)
}

func (d *factoryDevices) register(device owner.NativeDevice, schedule output.ScheduleSource) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.transportNode(); err != nil {
		return err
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
	if err := node.registerCommands(d.registry, device, scope); err != nil {
		return err
	}
	if observed, ok := d.registry.(semdriver.ObservedNativeRegistry); ok && device.PointSample != nil && device.PointIdentity != "" && node.pointSet != pointSet(device) {
		return node.registerPoints(observed, d.transport, device, scope)
	}
	return nil
}

// registerCommands declares the explicit commands of the device. Nothing calls them on its own.
func (n *factoryDeviceNode) registerCommands(registry semdriver.NativeRegistry, device owner.NativeDevice, scope semdriver.ScopeID) error {
	if device.Command == nil {
		return nil
	}
	if !n.symbolic {
		if err := native.DeclareLegacySymbolicWrite(registry, n.ref, scope, n.command); err != nil {
			return err
		}
		n.symbolic = true
	}
	if device.HeatPump && !n.heatPump {
		if err := native.DeclareHeatPumpWrites(registry, n.ref, scope, n.command); err != nil {
			return err
		}
		n.heatPump = true
	}
	if device.ModuleFamily != 0 && !n.module {
		if err := native.DeclareModuleWrites(registry, n.ref, scope, device.ModuleFamily, n.command); err != nil {
			return err
		}
		n.module = true
	}
	return nil
}

func (n *factoryDeviceNode) registerPoints(registry semdriver.ObservedNativeRegistry, transport semdriver.NodeRef, device owner.NativeDevice, scope semdriver.ScopeID) error {
	set := pointSet(device)
	for _, member := range native.RetainedPointMembers(set.Class, set.Family, scope) {
		id := member.NodeID(set)
		point := n.points[id]
		if point.registered {
			continue
		}
		if point.ref.ID == "" {
			ref, err := registry.Node(semdriver.NodeSpec{
				Parent: &transport, Kind: semreg.DefinitionID("native.device." + set.Class), Local: id, Contract: "ebusreg.retained_point",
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
