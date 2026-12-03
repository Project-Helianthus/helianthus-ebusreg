package native

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// DeclareVendorWrites exposes the identified profile's writable messages.
// Each method accepts the provider's JSON arguments and sends only on invocation.
func DeclareVendorWrites(registry semdriver.NativeRegistry, node semdriver.NodeRef, scope semdriver.ScopeID,
	profile VendorProfile, source byte, send func(context.Context, protocol.Frame) (*protocol.Frame, error)) error {
	for _, row := range profile.Messages {
		if !row.Write {
			continue
		}
		if err := registry.Method(node, semdriver.MethodSpec{
			Local: semdriver.MemberID(row.Name), Schema: "ebusreg.vendor_write", Scope: scope,
		}, func(ctx context.Context, input []byte) ([]byte, error) {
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
			params["source"] = source
			request, err := profile.Request(row.Command, true, params)
			if err != nil {
				return nil, err
			}
			request.FrameType = protocol.FrameTypeForTarget(request.Target)
			reply, err := send(ctx, request)
			if err != nil {
				return nil, err
			}
			var raw []byte
			if reply != nil {
				raw = reply.Data
			}
			return json.Marshal(raw)
		}); err != nil {
			return err
		}
	}
	return nil
}
