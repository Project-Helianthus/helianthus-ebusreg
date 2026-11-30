package native

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// DeclareBoilerPhoneWrite exposes the eight-byte B509 installer phone field on a boiler
// whose documented register map includes that field.
func DeclareBoilerPhoneWrite(registry semdriver.NativeRegistry, node semdriver.NodeRef, scope semdriver.ScopeID,
	source, target byte, send func(context.Context, protocol.Frame) (*protocol.Frame, error)) error {
	// protocols/vaillant/ebus-vaillant-b509-boiler-register-map.md
	return registry.Method(node, semdriver.MethodSpec{
		Local: "set_installer_phone_number", Schema: "ebusreg.installer_phone_write", Scope: scope,
	}, func(ctx context.Context, input []byte) ([]byte, error) {
		const width = 8
		var data []byte
		if err := json.Unmarshal(input, &data); err != nil {
			return nil, err
		}
		if len(data) != width {
			return nil, fmt.Errorf("B509: installer phone field requires %d bytes", width)
		}
		frame := protocol.Frame{
			FrameType: protocol.FrameTypeInitiatorTarget, Source: source, Target: target,
			Primary: 0xb5, Secondary: 9, Data: append([]byte{0x0e, 0x81, 0x04}, data...),
		}
		if _, err := send(ctx, frame); err != nil {
			return nil, err
		}
		frame.Data = []byte{0x0d, 0x81, 0x04}
		reply, err := send(ctx, frame)
		if err != nil {
			return nil, err
		}
		if reply == nil || !matchesBoilerPhoneReply(reply.Data, data) {
			return nil, fmt.Errorf("B509: installer phone readback mismatch")
		}
		return json.Marshal(data)
	})
}

func matchesBoilerPhoneReply(reply, expected []byte) bool {
	switch len(reply) - len(expected) {
	case 3:
		return bytes.HasPrefix(reply, []byte{0x0d, 0x81, 0x04}) && bytes.Equal(reply[3:], expected)
	case 2:
		return bytes.HasPrefix(reply, []byte{0x81, 0x04}) && bytes.Equal(reply[2:], expected)
	case 0:
		return bytes.Equal(reply, expected)
	default:
		return false
	}
}
