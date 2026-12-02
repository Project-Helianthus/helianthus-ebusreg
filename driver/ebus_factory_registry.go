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

func registerFactoryIndex(session semdriver.Session, instance semdriver.InstanceKey, acquired *owner.Acquisition) error {
	if session == nil {
		return nil
	}
	registry := session.Native()
	if registry == nil {
		return nil
	}
	for _, register := range ebusFactoryViewRegistrations {
		if err := register(registry, instance, acquired.RetainedView()); err != nil {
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
	ref       semdriver.NodeRef
	route     atomic.Pointer[factoryDeviceRoute]
	snapshots int
	decoders  int
	schedules int
}

type factoryDeviceRoute struct {
	device   owner.NativeDevice
	schedule output.ScheduleSource
}

func (n *factoryDeviceNode) registers() ([]native.RetainedRegister, error) {
	return n.route.Load().device.Registers()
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
		node = &factoryDeviceNode{ref: ref}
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
	return nil
}
