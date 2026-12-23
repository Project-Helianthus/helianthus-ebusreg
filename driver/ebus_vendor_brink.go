package driver

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

// A Brink unit reports no manufacturer the protocol pages name. It is
// recognised by answering a documented 40xx read in the documented layout,
// seen on the bus or as the answer to the one recognition read.

// sendVendorWrite sends a write a caller invoked. The source address and the
// stopping signal are those of the instance at the time of the call. A call that
// is still in flight when the instance is replaced under the same key finds its
// own stopped instance.
func (i *instance) sendVendorWrite(ctx context.Context, request func(source byte) (protocol.Frame, error)) (*protocol.Frame, error) {
	factory := &Factory{instances: map[semdriver.InstanceKey]*instance{i.key: i}}
	acquired, dispatch, release, err := factory.writeAcquisition(i.key, ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return acquired.SendAdmittedFrame(dispatch, request)
}

// makerKnown reports whether the identification of a device names a maker the
// driver has rows for.
func makerKnown(manufacturer string) bool {
	switch strings.ToUpper(strings.TrimSpace(manufacturer)) {
	case "VAILLANT", "0XB5":
		return true
	}
	profile, ok := native.EbusVendorProfile(registry.DeviceInfo{Manufacturer: manufacturer})
	return ok && vendorDeviceMakers[profile.Name]
}

// targetOf returns the display position of an entry and the address a request
// to it goes to.
func targetOf(entry registry.DeviceEntrySnapshot) (address, target byte) {
	address, ok := entry.AddressByRole(registry.SlotRoleSlave)
	if !ok {
		address = entry.PrimaryDisplayAddress()
	}
	target = address
	if companion, ok := protocol.CompanionOfSource(address); ok && protocol.IsInitiatorCapableAddress(address) {
		target = companion
	}
	return address, target
}

// unasked returns, in bus order, the targets of the devices on the bus whose
// maker is not known and that were neither recognised nor asked.
func (v *vendorDevices) unasked() []byte {
	if v == nil || v.registry == nil {
		return nil
	}
	known := make(map[byte]bool)
	var unknown []byte
	v.registry.IterateSnapshots(func(entry registry.DeviceEntrySnapshot) bool {
		address, target := targetOf(entry)
		if makerKnown(entry.Manufacturer) {
			maps.Copy(known, deviceBusAddresses(entry, address, target))
		} else if target != 0 && target != protocol.AddressBroadcast {
			unknown = append(unknown, target)
		}
		return true
	})
	v.mu.Lock()
	defer v.mu.Unlock()
	unknown = slices.DeleteFunc(unknown, func(target byte) bool {
		return known[target] || v.brink[target] || v.asked[target]
	})
	slices.Sort(unknown)
	return slices.Compact(unknown)
}

// recognise sends the recognition read once to each device of an unknown maker.
// A request whose command the bus did not transmit in full is due again after
// the refresh interval.
// It reports false when the idle pass has to end.
func (v *vendorDevices) recognise(ctx context.Context, work owner.IdleWork) bool {
	read := native.BrinkRecognitionRead()
	for _, target := range v.unasked() {
		if at, tried := v.undelivered[target]; tried && work.Now().Sub(at) < work.FreshFor {
			continue
		}
		params := maps.Clone(read.Params)
		params["source"], params["target"] = byte(0), target
		profile := native.BrinkProfile(registry.DeviceInfo{Address: target})
		frame, err := profile.Request(read.Command, false, params)
		if err != nil {
			continue
		}
		if !work.Hold(ctx, func() { v.ask(ctx, frame, read, work) }) {
			return false
		}
	}
	return true
}

func (v *vendorDevices) ask(ctx context.Context, frame protocol.Frame, read native.VendorRead, work owner.IdleWork) {
	send := func() (protocol.RequestDelivery, *protocol.Frame, error) {
		return work.ReadOnce(ctx, func(source byte) (protocol.Frame, error) {
			companion, ok := protocol.CompanionOfSource(source)
			if frame.Target == source || ok && frame.Target == companion {
				return protocol.Frame{}, context.Canceled
			}
			frame.Source, frame.FrameType = source, protocol.FrameTypeForTarget(frame.Target)
			return frame, nil
		})
	}
	delivery, reply, err := send()
	// A command the target refused is repeated once, as on every other read.
	if delivery == protocol.RequestSent && errors.Is(err, ebuserrors.ErrNACK) {
		delivery, reply, err = send()
	}
	if delivery != protocol.RequestSent || err != nil && owner.RequestUndelivered(err) {
		v.undelivered[frame.Target] = work.Now()
		return
	}
	answered := err == nil && reply != nil && native.BrinkAnswer(read.Command, frame.Data, reply.Data)
	v.mu.Lock()
	v.asked[frame.Target] = true
	if answered {
		v.brink[frame.Target] = true
	}
	v.mu.Unlock()
	if !answered {
		return
	}
	for _, device := range v.identified() {
		if device.maker == "brink" && device.target == frame.Target {
			v.reply(device, read.Command, frame.Data, reply.Data, work.Now())
			device.attempted[vendorMessageKey{read.Command, string(frame.Data)}] = work.Now()
		}
	}
}

// observeBrink recognises a unit by the answer to a documented read that any
// participant sent to it.
func (v *vendorDevices) observeBrink(event engine.PassiveClassifiedEvent) {
	if event.Kind != engine.PassiveClassifiedEventTransaction || !event.HasRequest || !event.HasResponse {
		return
	}
	request := event.Request
	command := native.VendorCommand{Primary: request.Primary, Secondary: request.Secondary}
	if request.Target == protocol.AddressBroadcast || !native.BrinkAnswer(command, request.Data, event.Response.Data) {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.brink[request.Target] = true
}
