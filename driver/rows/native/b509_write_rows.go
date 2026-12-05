package native

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"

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

// EncodeBoilerPhoneNumber encodes the pre-port B509 installer phone value.
func EncodeBoilerPhoneNumber(text string) ([]byte, string, error) {
	var digits []byte
	for _, value := range []byte(text) {
		if value >= '0' && value <= '9' {
			digits = append(digits, value)
		}
	}
	if len(digits) > 16 {
		return nil, "", fmt.Errorf("phone number has %d digits (max 16)", len(digits))
	}
	payload := bytes.Repeat([]byte{0xff}, 8)
	for i, digit := range digits {
		if i%2 == 0 {
			payload[i/2] = (digit-'0')<<4 | 0x0f
		} else {
			payload[i/2] = payload[i/2]&0xf0 | (digit - '0')
		}
	}
	return payload, string(digits), nil
}

// DeclareQualifiedBoilerPhoneWrite preserves the pre-port text argument on a resolved boiler.
func DeclareQualifiedBoilerPhoneWrite(registry semdriver.NativeRegistry, node semdriver.NodeRef, scope semdriver.ScopeID,
	resolve func(context.Context) (BoilerConfigAccess, error)) error {
	return registry.Method(node, semdriver.MethodSpec{
		Local: "set_installer_phone_number", Schema: "ebusreg.boiler_phone_number", Scope: scope,
	}, func(ctx context.Context, input []byte) ([]byte, error) {
		var phone *string
		if err := json.Unmarshal(input, &phone); err != nil {
			return nil, err
		}
		if phone == nil {
			return nil, fmt.Errorf("B509: installer phone number requires text")
		}
		payload, normalized, err := EncodeBoilerPhoneNumber(*phone)
		if err != nil {
			return nil, err
		}
		access, err := resolve(ctx)
		if err != nil {
			return nil, err
		}
		frame := protocol.Frame{
			FrameType: protocol.FrameTypeInitiatorTarget, Source: access.Source, Target: access.Target,
			Primary: 0xb5, Secondary: 9, Data: append([]byte{0x0e, 0x81, 0x04}, payload...),
		}
		reply, err := access.Send(ctx, frame)
		if err != nil {
			return nil, err
		}
		if !BoilerConfigWriteAcknowledged(reply, 0x8104) {
			return nil, fmt.Errorf("B509: write sent, acknowledgement invalid, outcome unverified")
		}
		frame.Data = []byte{0x0d, 0x81, 0x04}
		reply, err = access.Send(ctx, frame)
		if err != nil {
			return nil, fmt.Errorf("B509: installer phone readback unverified: %w", err)
		}
		if reply == nil || boilerRegisterReply(reply.Data, 0x8104, len(payload)) == nil {
			return nil, fmt.Errorf("B509: installer phone readback unverified")
		}
		if !matchesBoilerPhoneReply(reply.Data, payload) {
			return nil, fmt.Errorf("B509: installer phone readback mismatch")
		}
		return json.Marshal(normalized)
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

// DeclareBoilerConfigWrites exposes the documented numeric boiler settings.
// The 0x4904 alias requires a resolved device contract before it can be exposed.
func DeclareBoilerConfigWrites(registry semdriver.NativeRegistry, node semdriver.NodeRef, scope semdriver.ScopeID,
	source, target byte, send func(context.Context, protocol.Frame) (*protocol.Frame, error)) error {
	return DeclareQualifiedBoilerConfigWrites(registry, node, scope, func(context.Context) (BoilerConfigAccess, error) {
		return BoilerConfigAccess{Source: source, Target: target, Send: send}, nil
	})
}

// BoilerConfigAccess is one resolved source and boiler target for a numeric setting exchange.
type BoilerConfigAccess struct {
	Source, Target byte
	Send           func(context.Context, protocol.Frame) (*protocol.Frame, error)
}

// DeclareQualifiedBoilerConfigWrites resolves the qualified target for each invocation.
func DeclareQualifiedBoilerConfigWrites(registry semdriver.NativeRegistry, node semdriver.NodeRef, scope semdriver.ScopeID,
	resolve func(context.Context) (BoilerConfigAccess, error)) error {
	for _, row := range boilerConfigWriteRows {
		if err := registry.Method(node, semdriver.MethodSpec{
			Local: semdriver.MemberID(row.name), Schema: "ebusreg.boiler_config_write", Scope: scope,
		}, func(ctx context.Context, input []byte) ([]byte, error) {
			access, err := resolve(ctx)
			if err != nil {
				return nil, err
			}
			return row.invoke(ctx, input, access.Source, access.Target, access.Send)
		}); err != nil {
			return err
		}
	}
	return nil
}

var boilerConfigWriteRows = [...]boilerConfigWriteRow{
	{"maximum_heating_flow_temperature_setpoint", 0x0e04, 0xa500, 20, 80, 2},
	{"maximum_dhw_flow_temperature_setpoint", 0x0f04, 0, 30, 65, 2},
	{"heating_partial_load_power", 0x0704, 0, 0, 40, 1},
	{"dhw_partial_load_power", 0x0804, 0, 0, 40, 1},
}

// BoilerTemperatureBounds returns the Celsius bounds of a primary DATA2c write row.
func BoilerTemperatureBounds(address uint16) (min, max int64, ok bool) {
	for _, row := range boilerConfigWriteRows {
		if row.address == address && row.width == 2 {
			return int64(row.min), int64(row.max), true
		}
	}
	return 0, 0, false
}

// BoilerTemperatureReadback decodes the addressed DATA2c reply in sixteenths of a degree Celsius.
func BoilerTemperatureReadback(reply []byte, address uint16) (int16, bool) {
	raw := boilerRegisterReply(reply, address, 2)
	if raw == nil {
		return 0, false
	}
	value := int16(binary.LittleEndian.Uint16(raw))
	return value, value != -32768
}

type boilerConfigWriteRow struct {
	name              string
	address, fallback uint16
	min, max          float64
	width             int
}

func (row boilerConfigWriteRow) invoke(ctx context.Context, input []byte, source, target byte,
	send func(context.Context, protocol.Frame) (*protocol.Frame, error)) ([]byte, error) {
	var value *float64
	if err := json.Unmarshal(input, &value); err != nil {
		return nil, err
	}
	if value == nil || *value < row.min || *value > row.max || (row.width == 1 && *value != math.Trunc(*value)) {
		return nil, fmt.Errorf("%s: invalid boiler setting", row.name)
	}
	wire := []byte{byte(*value)}
	normalized := *value
	if row.width == 2 {
		scaled := uint16(*value * 16)
		wire = []byte{byte(scaled), byte(scaled >> 8)}
		normalized = float64(scaled) / 16
	}
	frame := protocol.Frame{FrameType: protocol.FrameTypeInitiatorTarget, Source: source, Target: target, Primary: 0xb5, Secondary: 9}
	transfer := func(op byte, addr uint16, data []byte) (*protocol.Frame, error) {
		frame.Data = append([]byte{op, byte(addr >> 8), byte(addr)}, data...)
		return send(ctx, frame)
	}
	addr := row.address
	if row.fallback != 0 {
		found := false
		for _, candidate := range []uint16{row.address, row.fallback} {
			reply, err := transfer(0x0d, candidate, nil)
			if err != nil && ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if err == nil && reply != nil {
				if data := boilerRegisterReply(reply.Data, candidate, row.width); data != nil && binary.LittleEndian.Uint16(data) != 0x8000 {
					addr, found = candidate, true
					break
				}
			}
		}
		if !found {
			return nil, fmt.Errorf("%s: no decodable register", row.name)
		}
	}
	reply, err := transfer(0x0e, addr, wire)
	if err != nil {
		return nil, err
	}
	if !BoilerConfigWriteAcknowledged(reply, addr) {
		return nil, fmt.Errorf("%s: write sent, acknowledgement invalid, outcome unverified", row.name)
	}
	reply, err = transfer(0x0d, addr, nil)
	if err != nil {
		return nil, fmt.Errorf("%s: write acknowledgement received, readback unverified: %w", row.name, err)
	}
	if reply == nil {
		return nil, fmt.Errorf("%s: write acknowledgement received, readback unverified", row.name)
	}
	readback := boilerRegisterReply(reply.Data, addr, row.width)
	if readback == nil {
		return nil, fmt.Errorf("%s: write acknowledgement received, readback unverified", row.name)
	}
	if !bytes.Equal(readback, wire) {
		return nil, fmt.Errorf("%s: readback mismatch", row.name)
	}
	return json.Marshal(normalized)
}

func boilerRegisterReply(reply []byte, addr uint16, width int) []byte {
	selector := []byte{byte(addr >> 8), byte(addr)}
	switch {
	case len(reply) == width:
		return reply
	case len(reply) == width+2 && bytes.HasPrefix(reply, selector):
		return reply[2:]
	case len(reply) == width+3 && reply[0] == 0x0d && bytes.HasPrefix(reply[1:], selector):
		return reply[3:]
	}
	return nil
}

func boilerRegisterAck(reply []byte, addr uint16) bool {
	if len(reply) == 0 {
		return true
	}
	if len(reply) == 1 {
		return reply[0] != 0
	}
	selector := []byte{byte(addr >> 8), byte(addr)}
	if reply[0] == 0x0e && bytes.HasPrefix(reply[1:], selector) {
		reply = reply[1:]
	}
	return bytes.HasPrefix(reply, selector) && (len(reply) == 2 || (len(reply) == 3 && reply[2] != 0))
}

// BoilerConfigWriteAcknowledged checks the same acknowledgement as the native write hook.
func BoilerConfigWriteAcknowledged(reply *protocol.Frame, address uint16) bool {
	return reply != nil && boilerRegisterAck(reply.Data, address)
}
