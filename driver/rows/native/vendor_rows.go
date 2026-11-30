package native

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/router"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// VendorCommand identifies a vendor message by its primary and secondary bytes.
type VendorCommand struct {
	Primary, Secondary byte
}

// VendorMessage describes the documented directions and verification level of a command.
type VendorMessage struct {
	Command VendorCommand
	Name    string
	Level   string
	Read    bool
	Write   bool
	Passive bool

	decode func([]byte) (any, error)
}

// VendorProfile contains the documented messages for one identified vendor.
type VendorProfile struct {
	Name     string
	Messages []VendorMessage

	plane registry.Plane
}

// VendorObservation holds a native observation beside an independent copy of the wire bytes.
type VendorObservation struct {
	Command VendorCommand
	Name    string
	Level   string
	Raw     []byte
	Value   any
}

// EbusVendorProfile selects the vendor rows using the identified manufacturer name.
func EbusVendorProfile(info registry.DeviceInfo) (VendorProfile, bool) {
	for _, factory := range vendorProfiles {
		if profile, ok := factory(info); ok {
			return profile, true
		}
	}
	return VendorProfile{}, false
}

var vendorProfiles = []func(registry.DeviceInfo) (VendorProfile, bool){
	wolfProfile, weishauptProfile, kromschroederProfile, brinkProfile,
}

// Request builds an admitted read or an explicitly invoked write using the vendor provider.
func (p VendorProfile) Request(command VendorCommand, write bool, params map[string]any) (protocol.Frame, error) {
	plane, ok := p.plane.(router.Plane)
	if !ok {
		return protocol.Frame{}, fmt.Errorf("%s: no routable vendor plane", p.Name)
	}
	_, method := vendorMethod(p.Messages, plane, command, write)
	if method == nil {
		return protocol.Frame{}, fmt.Errorf("%s: no request for %02x/%02x in this direction", p.Name, command.Primary, command.Secondary)
	}
	return plane.BuildRequest(method, params)
}

// RetainReply decodes a reply using the matching read row and its request parameters.
func (p VendorProfile) RetainReply(command VendorCommand, reply protocol.Frame, params map[string]any) (VendorObservation, error) {
	plane, ok := p.plane.(router.Plane)
	if !ok {
		return VendorObservation{}, fmt.Errorf("%s: no routable vendor plane", p.Name)
	}
	row, method := vendorMethod(p.Messages, plane, command, false)
	if method == nil {
		return VendorObservation{}, fmt.Errorf("%s: no read for %02x/%02x", p.Name, command.Primary, command.Secondary)
	}
	wire := reply
	if p.Name == "kromschroeder" && command == (VendorCommand{0x50, 0x00}) &&
		wire.Primary == 0x50 && wire.Secondary == 0x01 {
		// The memory provider dispatches using the request pair.
		wire.Secondary = 0x00
	} else if p.Name == "kromschroeder" && command == (VendorCommand{0x50, 0x00}) {
		return row.retain(reply.Data, nil), fmt.Errorf("kromschroeder: expected memory reply 50/01")
	}
	value, err := plane.DecodeResponse(method, wire, params)
	return row.retain(reply.Data, value), err
}

// Observe decodes an admitted passive message or retains its bytes if the layout is open.
func (p VendorProfile) Observe(frame protocol.Frame) (VendorObservation, bool, error) {
	for _, row := range p.Messages {
		if row.Command != (VendorCommand{frame.Primary, frame.Secondary}) || !row.Passive {
			continue
		}
		if row.decode == nil {
			return row.retain(frame.Data, nil), true, nil
		}
		value, err := row.decode(frame.Data)
		return row.retain(frame.Data, value), true, err
	}
	return VendorObservation{}, false, nil
}

// DeclareVendorObservations exposes the vendor profile and its retained observations on a device node.
func DeclareVendorObservations(registry semdriver.NativeRegistry, node semdriver.NodeRef, scope semdriver.ScopeID,
	profile VendorProfile, snapshot func() []VendorObservation) error {
	return registry.Method(node, semdriver.MethodSpec{
		Local: "vendor_observations", Schema: "ebusreg.vendor_observations", Scope: scope,
	}, func(context.Context, []byte) ([]byte, error) {
		return json.Marshal(struct {
			Profile      string
			Messages     []VendorMessage
			Observations []VendorObservation
		}{profile.Name, profile.Messages, snapshot()})
	})
}

// PublishVendorBinding passes an observed value to the thermal feed when the caller has resolved the heat-generator subject.
func PublishVendorBinding(observation VendorObservation, heatGenerator bool, publish func(semreg.DefinitionID, float64) error) error {
	return publishWolfFlow(observation, heatGenerator, publish)
}

func vendorMethod(messages []VendorMessage, plane router.Plane, command VendorCommand, write bool) (VendorMessage, registry.Method) {
	for _, row := range messages {
		if row.Command != command || (write && !row.Write) || (!write && !row.Read) {
			continue
		}
		for _, method := range plane.Methods() {
			template := method.Template()
			if template.Primary() == command.Primary && template.Secondary() == command.Secondary && method.ReadOnly() != write {
				return row, method
			}
		}
	}
	return VendorMessage{}, nil
}

func (row VendorMessage) retain(raw []byte, value any) VendorObservation {
	return VendorObservation{Command: row.Command, Name: row.Name, Level: row.Level, Raw: bytes.Clone(raw), Value: value}
}
