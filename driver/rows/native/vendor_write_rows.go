package native

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	wolfcat "github.com/Project-Helianthus/helianthus-ebusreg/catalog/wolf"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// VendorSend sends the frame that request builds for the source address that is
// valid now, and returns the reply. A frame that request refuses is not sent.
type VendorSend func(ctx context.Context, request func(source byte) (protocol.Frame, error)) (*protocol.Frame, error)

// DeclareVendorWrites exposes the identified profile's writable messages.
// Each method accepts the provider's JSON arguments and sends only on invocation.
func DeclareVendorWrites(registry semdriver.NativeRegistry, node semdriver.NodeRef, scope semdriver.ScopeID,
	profile VendorProfile, send VendorSend) error {
	for _, row := range profile.Messages {
		if !row.Write {
			continue
		}
		if err := registry.Method(node, semdriver.MethodSpec{
			Local: semdriver.MemberID(row.Name), Schema: "ebusreg.vendor_write", Scope: scope,
		}, vendorWrite(profile, row, send)); err != nil {
			return err
		}
	}
	return nil
}

func vendorWrite(profile VendorProfile, row VendorMessage, send VendorSend) semdriver.NativeMethod {
	return func(ctx context.Context, input []byte) ([]byte, error) {
		if send == nil {
			return nil, fmt.Errorf("%s: vendor write transport unavailable", row.Name)
		}
		params := make(map[string]any)
		if err := json.Unmarshal(input, &params); err != nil {
			return nil, err
		}
		if params == nil {
			return nil, fmt.Errorf("%s: expected a JSON argument object", row.Name)
		}
		reply, err := send(ctx, func(source byte) (protocol.Frame, error) {
			params["source"] = source
			request, err := profile.Request(row.Command, true, params)
			if err != nil {
				return protocol.Frame{}, err
			}
			if !documentedVendorValue(row.Command, request.Data) {
				return protocol.Frame{}, fmt.Errorf("%s: value outside the documented range", row.Name)
			}
			request.FrameType = protocol.FrameTypeForTarget(request.Target)
			return request, nil
		})
		if err != nil {
			return nil, err
		}
		var raw []byte
		if reply != nil {
			raw = reply.Data
		}
		return json.Marshal(raw)
	}
}

// wolfWireRanges holds, per write identifier of the Wolf register table, the
// range the table states, in wire units. A register without a stated range has
// no entry.
var wolfWireRanges = map[[2]byte][2]uint16{
	{0x84, 0x22}: {50, 300},  // hg01: 5 to 30 K, tenths
	{0x29, 0x5a}: {25, 100},  // hg02: percent
	{0x25, 0x41}: {0, 2},     // hg06: pump mode
	{0xc1, 0x42}: {0, 30},    // hg07: minutes
	{0xde, 0x84}: {400, 900}, // hg08: 40 to 90 degrees, tenths
	{0x9d, 0x43}: {1, 30},    // hg09: minutes
	{0x79, 0x40}: {10, 300},  // hg15: 1 to 30 K, tenths
	{0xb9, 0x55}: {20, 100},  // hg16: percent
	{0x5d, 0x56}: {20, 100},  // hg17: percent
}

// documentedVendorValue checks the built payload against the ranges of the
// pages that the request builders do not check themselves.
func documentedVendorValue(command VendorCommand, data []byte) bool {
	switch command {
	case VendorCommand{0x05, 0x07}:
		// The page lists the heat-request states; the catalogue names them.
		message, err := wolfcat.DecodeHeatRequest(data)
		if err != nil || len(message.Fields) == 0 {
			return false
		}
		_, named := message.Fields[0].Value.(string)
		return named
	case VendorCommand{0x50, 0x23}:
		if len(data) < 4 {
			return false
		}
		limits, ranged := wolfWireRanges[[2]byte{data[0], data[1]}]
		value := binary.LittleEndian.Uint16(data[2:4])
		return !ranged || (value >= limits[0] && value <= limits[1])
	default:
		return true
	}
}
