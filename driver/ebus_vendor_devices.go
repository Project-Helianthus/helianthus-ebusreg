package driver

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"log"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

// vendorDeviceMakers are the profiles whose identified devices get a native
// node, their passive messages and the documented reads.
var vendorDeviceMakers = map[string]bool{"wolf": true, "weishaupt": true, "kromschroeder": true}

// vendorDeviceKey is the maker and the bus position of one device. It names a
// native node only; no resource identity is derived from it.
type vendorDeviceKey struct {
	maker   string
	address byte
}

type vendorMessageKey struct {
	command  native.VendorCommand
	selector string
}

type vendorDevice struct {
	vendorDeviceKey
	profile native.VendorProfile
	node    semdriver.NodeRef
	// target is the address the reads go to; bus holds every address the device
	// sends from or is addressed at.
	target byte
	bus    map[byte]bool

	observations map[vendorMessageKey]native.VendorObservation
	attempted    map[vendorMessageKey]time.Time // used by the idle pass only
}

// vendorDevices holds the devices of the makers with their own protocol rows,
// the recognised Brink units and the latest observation of each of their
// messages.
type vendorDevices struct {
	registry *registry.DeviceRegistry
	native   semdriver.NativeRegistry
	nodes    *factoryDevices
	flow     *vendorFlow
	send     native.VendorSend

	mu      sync.Mutex
	devices map[vendorDeviceKey]*vendorDevice
	// brink holds the targets of the recognised Brink units, asked those of the
	// devices the recognition read reached.
	brink, asked map[byte]bool
	undelivered  map[byte]time.Time // used by the idle pass only
	done         chan struct{}
}

func newVendorDevices(source *registry.DeviceRegistry, nodes *factoryDevices, flow *vendorFlow) *vendorDevices {
	return &vendorDevices{registry: source, native: nodes.registry, nodes: nodes, flow: flow,
		devices: make(map[vendorDeviceKey]*vendorDevice), brink: make(map[byte]bool),
		asked: make(map[byte]bool), undelivered: make(map[byte]time.Time)}
}

// identified returns the devices the registry currently identifies and the
// recognised Brink units, in bus order, and registers the node of a device seen
// for the first time. Any other device of an unknown maker has none.
func (v *vendorDevices) identified() []*vendorDevice {
	if v == nil || v.registry == nil {
		return nil
	}
	var entries []registry.DeviceEntrySnapshot
	v.registry.IterateSnapshots(func(entry registry.DeviceEntrySnapshot) bool {
		entries = append(entries, entry)
		return true
	})
	v.mu.Lock()
	defer v.mu.Unlock()
	var found []*vendorDevice
	add := func(key vendorDeviceKey, profile native.VendorProfile, target byte, bus map[byte]bool) {
		if device := v.device(key, profile, target); device != nil {
			device.bus = bus
			found = append(found, device)
		}
	}
	for _, entry := range entries {
		address, target := targetOf(entry)
		profile, ok := native.EbusVendorProfile(registry.DeviceInfo{
			Address: target, Manufacturer: entry.Manufacturer, DeviceID: entry.DeviceID,
			SoftwareVersion: entry.SoftwareVersion, HardwareVersion: entry.HardwareVersion,
		})
		if !ok || !vendorDeviceMakers[profile.Name] || target == 0 {
			continue
		}
		add(vendorDeviceKey{profile.Name, address}, profile, target, deviceBusAddresses(entry, address, target))
	}
	for target := range v.brink {
		profile := native.BrinkProfile(registry.DeviceInfo{Address: target})
		add(vendorDeviceKey{profile.Name, target}, profile, target, deviceBusAddresses(registry.DeviceEntrySnapshot{}, target))
	}
	slices.SortFunc(found, func(a, b *vendorDevice) int {
		return cmp.Or(cmp.Compare(a.address, b.address), cmp.Compare(a.maker, b.maker))
	})
	return found
}

// device returns the device of the key and registers it when it is new. The
// caller holds mu.
func (v *vendorDevices) device(key vendorDeviceKey, profile native.VendorProfile, target byte) *vendorDevice {
	if device := v.devices[key]; device != nil {
		return device
	}
	device := &vendorDevice{vendorDeviceKey: key, profile: profile, target: target,
		observations: make(map[vendorMessageKey]native.VendorObservation),
		attempted:    make(map[vendorMessageKey]time.Time)}
	if err := v.register(device); err != nil {
		log.Printf("vendor_device_register_failed maker=%s address=0x%02x err=%v", key.maker, key.address, err)
		return nil
	}
	v.devices[key] = device
	return device
}

// deviceBusAddresses adds to the addresses of a device the paired initiator or
// target address of each of them.
func deviceBusAddresses(entry registry.DeviceEntrySnapshot, known ...byte) map[byte]bool {
	bus := make(map[byte]bool)
	for _, address := range slices.Concat(entry.Addresses, known) {
		bus[address] = true
		if companion, ok := protocol.CompanionOfSource(address); ok {
			bus[companion] = true
		}
		if source, ok := protocol.SourceOfCompanion(address); ok {
			bus[source] = true
		}
	}
	delete(bus, protocol.AddressBroadcast)
	return bus
}

func (v *vendorDevices) register(device *vendorDevice) error {
	kind := semreg.DefinitionID("resource.equipment")
	if device.profile.HeatGenerator(device.target) {
		kind = "resource.heat_generator"
	}
	node, err := v.nodes.vendorNode(semdriver.NodeSpec{
		Kind: kind, Local: semdriver.NodeID(fmt.Sprintf("native.%s.address_%02x", device.maker, device.address)),
		Contract: "ebusreg.device",
	})
	if err != nil {
		return err
	}
	device.node = node
	if err := native.DeclareVendorWrites(v.native, node, semdriver.ScopeID(Kind), device.profile, v.send); err != nil {
		return err
	}
	return native.DeclareVendorObservations(v.native, node, semdriver.ScopeID(Kind), device.profile,
		func() []native.VendorObservation { return v.observations(device) })
}

// observations returns independent copies of the latest observations of the
// device, ordered by command and selector.
func (v *vendorDevices) observations(device *vendorDevice) []native.VendorObservation {
	v.mu.Lock()
	defer v.mu.Unlock()
	keys := make([]vendorMessageKey, 0, len(device.observations))
	for key := range device.observations {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b vendorMessageKey) int {
		return cmp.Or(cmp.Compare(a.command.Primary, b.command.Primary),
			cmp.Compare(a.command.Secondary, b.command.Secondary), cmp.Compare(a.selector, b.selector))
	})
	out := make([]native.VendorObservation, 0, len(keys))
	for _, key := range keys {
		observation := device.observations[key]
		observation.Raw = bytes.Clone(observation.Raw)
		observation.Selector = bytes.Clone(observation.Selector)
		out = append(out, observation)
	}
	return out
}

func (v *vendorDevices) record(device *vendorDevice, observation native.VendorObservation, selector []byte, at time.Time) {
	observation.Selector = bytes.Clone(selector)
	observation.ObservedAt = at
	key := vendorMessageKey{observation.Command, string(selector)}
	v.mu.Lock()
	defer v.mu.Unlock()
	if previous, ok := device.observations[key]; !ok || !at.Before(previous.ObservedAt) {
		device.observations[key] = observation
	}
}

// reply records the reply of one documented read, decoded with the parameters
// of its request. A reply that does not decode keeps its bytes.
func (v *vendorDevices) reply(device *vendorDevice, command native.VendorCommand, request, response []byte, at time.Time) {
	params, ok := device.profile.ReadParams(command, request)
	if !ok {
		return
	}
	frame := protocol.Frame{Primary: command.Primary, Secondary: command.Secondary, Data: bytes.Clone(response)}
	if command == (native.VendorCommand{Primary: 0x50, Secondary: 0x00}) {
		// The memory read is answered under the response command 50 01.
		frame.Secondary = 0x01
	}
	observation, err := device.profile.RetainReply(command, frame, params)
	if observation.Name == "" {
		return
	}
	if err != nil {
		log.Printf("vendor_reply_undecoded maker=%s address=0x%02x command=%02x%02x err=%v",
			device.maker, device.address, command.Primary, command.Secondary, err)
	}
	v.record(device, observation, request, at)
}

// passive retains the messages of the identified devices that were seen on the
// bus: the passive messages a device sends or is addressed with, and the reply
// to a documented read that another participant sent to it.
func (v *vendorDevices) passive(event engine.PassiveClassifiedEvent) {
	switch event.Kind {
	case engine.PassiveClassifiedEventBroadcastFrame, engine.PassiveClassifiedEventMasterFrame, engine.PassiveClassifiedEventTransaction:
	default:
		return
	}
	if !event.HasRequest {
		return
	}
	request := event.Request
	command := native.VendorCommand{Primary: request.Primary, Secondary: request.Secondary}
	v.observeBrink(event)
	for _, device := range v.identified() {
		v.mu.Lock()
		sent, addressed := device.bus[request.Source], device.bus[request.Target]
		v.mu.Unlock()
		received := request.Target == protocol.AddressBroadcast && device.profile.Receives(command)
		if !sent && !addressed && !received {
			continue
		}
		observation, ok, err := device.profile.Observe(request)
		if ok {
			if err != nil {
				log.Printf("vendor_message_undecoded maker=%s address=0x%02x command=%02x%02x err=%v",
					device.maker, device.address, command.Primary, command.Secondary, err)
			}
			v.record(device, observation, nil, event.ObservedAt)
		}
		if addressed && event.HasResponse {
			v.reply(device, command, request.Data, event.Response.Data, event.ObservedAt)
		}
	}
}

// consume follows a passive subscription until ctx ends.
func (v *vendorDevices) consume(ctx context.Context, subscription *engine.PassiveClassifiedSubscription) {
	v.done = make(chan struct{})
	go func() {
		defer close(v.done)
		defer subscription.Close()
		events := subscription.Events()
		for {
			select {
			case <-ctx.Done():
				return
			case event, open := <-events:
				if !open {
					return
				}
				v.passive(event)
			}
		}
	}()
}

// idle publishes what a heat generator reported, asks the devices of an unknown
// maker whether they are Brink units and sends the documented reads that are due
// to the identified devices, one at a time.
func (v *vendorDevices) idle(ctx context.Context, work owner.IdleWork) {
	devices := v.identified()
	for _, device := range devices {
		if device.profile.HeatGenerator(device.target) && !work.Hold(ctx, func() { v.publish(ctx, device, work) }) {
			return
		}
	}
	if !v.recognise(ctx, work) {
		return
	}
	for _, device := range v.identified() {
		for _, read := range device.profile.DocumentedReads() {
			if !v.read(ctx, device, read, work) {
				return
			}
		}
	}
}

// read sends one documented read unless it was sent within the refresh
// interval. It reports false when the idle pass has to end.
func (v *vendorDevices) read(ctx context.Context, device *vendorDevice, read native.VendorRead, work owner.IdleWork) bool {
	params := maps.Clone(read.Params)
	params["source"], params["target"] = byte(0), device.target
	frame, err := device.profile.Request(read.Command, false, params)
	if err != nil {
		log.Printf("vendor_read_request_failed maker=%s address=0x%02x err=%v", device.maker, device.address, err)
		return true
	}
	key := vendorMessageKey{read.Command, string(frame.Data)}
	if at, sent := device.attempted[key]; sent && work.Now().Sub(at) < work.FreshFor {
		return true
	}
	held := work.Hold(ctx, func() {
		reply, err := work.Read(ctx, func(source byte) (protocol.Frame, error) {
			frame.Source, frame.FrameType = source, protocol.FrameTypeForTarget(frame.Target)
			return frame, nil
		})
		if err != nil || reply == nil {
			return
		}
		v.reply(device, read.Command, frame.Data, reply.Data, work.Now())
		if device.profile.HeatGenerator(device.target) {
			v.publish(ctx, device, work)
		}
	})
	if held {
		device.attempted[key] = work.Now()
	}
	return held
}

func (v *vendorDevices) publish(ctx context.Context, device *vendorDevice, work owner.IdleWork) {
	if err := v.flow.publish(ctx, device, v.observations(device), work); err != nil {
		log.Printf("vendor_flow_publish_failed maker=%s address=0x%02x err=%v", device.maker, device.address, err)
	}
}

// wait returns once the passive consumer has ended.
func (v *vendorDevices) wait() {
	if v != nil && v.done != nil {
		<-v.done
	}
}

// startVendorConsumer registers the devices the registry already identifies and
// follows the passive lane, when the instance has one.
func (i *instance) startVendorConsumer(ctx context.Context) {
	i.vendor.identified()
	if i.passive == nil {
		return
	}
	subscription, err := i.passive.reconstructor.Subscribe("vendor_devices", engine.PassiveSubscriberNonCritical, 0)
	if err != nil {
		log.Printf("vendor_devices subscribe failed: %v", err)
		return
	}
	i.vendor.consume(ctx, subscription)
}
