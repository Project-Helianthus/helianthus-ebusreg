package native

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// DeviceAccess is the route of one command to a resolved device, read when the command is called.
type DeviceAccess struct {
	Source, Target byte
	Send           func(context.Context, protocol.Frame) (*protocol.Frame, error)
}

// DeviceRoute resolves the current route of a device. It fails when no frame may be sent to it.
type DeviceRoute func(context.Context) (DeviceAccess, error)

// command sends one Vaillant service request on the route that is current now.
func (route DeviceRoute) command(ctx context.Context, secondary byte, data []byte) (*protocol.Frame, error) {
	access, err := route(ctx)
	if err != nil {
		return nil, err
	}
	return access.Send(ctx, protocol.Frame{
		FrameType: protocol.FrameTypeInitiatorTarget, Source: access.Source, Target: access.Target,
		Primary: 0xb5, Secondary: secondary, Data: data,
	})
}

type vaillantWriteRow struct {
	name          string
	secondary     byte
	operation     byte
	width         int
	valid         func([]byte) bool
	feedbackWidth int
}

var heatPumpWrites = []vaillantWriteRow{
	{name: "set_circulation_pump", secondary: 0x12, operation: 0, width: 1,
		valid: func(data []byte) bool { return data[0] <= 100 }},
	{name: "set_diverter_valve", secondary: 0x12, operation: 2, width: 1,
		valid: func(data []byte) bool { return data[0] <= 100 || data[0] >= 0xfe }},
	{name: "set_heating_pump", secondary: 0x12, operation: 4, width: 1, feedbackWidth: 1,
		valid: func(data []byte) bool { return data[0] <= 100 || data[0] == 0xff }},
	{name: "set_accessory_relays", secondary: 0x12, operation: 5, width: 3,
		valid: func(data []byte) bool {
			return (data[0] <= 100 || data[0] == 0xff) && (data[1] <= 100 || data[1] == 0xff) &&
				(data[2] <= 100 || data[2] == 0xff)
		}},
	{name: "read_power_limits", secondary: 0x12, operation: 7, width: 0},
	{name: "set_io_expander", secondary: 0x12, operation: 0x0f, width: 2,
		valid: func(data []byte) bool { return data[0]&^3 == 0 && data[1] <= 2 }},
}

var moduleWrites = map[byte]vaillantWriteRow{
	3: {name: "set_module_outputs", secondary: 0x23, operation: 1, width: 7, feedbackWidth: 1},
	5: {name: "set_module_outputs", secondary: 0x23, operation: 5, width: 14, feedbackWidth: 1},
}

// DeclareHeatPumpWrites exposes the B512 output commands and power-limit query on a resolved heat-pump node.
func DeclareHeatPumpWrites(registry semdriver.NativeRegistry, node semdriver.NodeRef, scope semdriver.ScopeID,
	route DeviceRoute) error {
	for _, row := range heatPumpWrites {
		if err := row.declare(registry, node, scope, route); err != nil {
			return err
		}
	}
	return nil
}

// DeclareModuleWrites exposes the B523 relay, PWM and mixer commands for the resolved module family.
func DeclareModuleWrites(registry semdriver.NativeRegistry, node semdriver.NodeRef, scope semdriver.ScopeID,
	family byte, route DeviceRoute) error {
	row, ok := moduleWrites[family]
	if !ok {
		return fmt.Errorf("B523: unknown module family %d", family)
	}
	if err := row.declare(registry, node, scope, route); err != nil {
		return err
	}
	circuits := byte(2)
	if family == 5 {
		circuits = 3
	}
	mixer := vaillantWriteRow{
		name: "set_module_mixer", secondary: 0x23, operation: 2, width: 3, feedbackWidth: 2,
		valid: func(data []byte) bool { return data[0] < circuits && data[1] <= 5 },
	}
	return mixer.declare(registry, node, scope, route)
}

func (row vaillantWriteRow) declare(registry semdriver.NativeRegistry, node semdriver.NodeRef, scope semdriver.ScopeID,
	route DeviceRoute) error {
	return registry.Method(node, semdriver.MethodSpec{
		Local: semdriver.MemberID(row.name), Schema: "ebusreg.vaillant_output_write", Scope: scope,
	}, func(ctx context.Context, input []byte) ([]byte, error) {
		var data []byte
		if err := json.Unmarshal(input, &data); err != nil {
			return nil, err
		}
		if len(data) != row.width || (row.valid != nil && !row.valid(data)) {
			return nil, fmt.Errorf("%s: invalid output arguments", row.name)
		}
		reply, err := route.command(ctx, row.secondary, append([]byte{row.operation}, data...))
		if err != nil {
			return nil, err
		}
		if row.feedbackWidth != 0 && (reply == nil || len(reply.Data) != row.feedbackWidth || reply.Data[0] != 1) {
			return nil, fmt.Errorf("%s: positive command feedback missing", row.name)
		}
		var raw []byte
		if reply != nil {
			raw = reply.Data
		}
		return json.Marshal(raw)
	})
}
