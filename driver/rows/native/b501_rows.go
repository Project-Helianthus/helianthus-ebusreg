package native

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	catalogvaillant "github.com/Project-Helianthus/helianthus-ebusreg/catalog/vaillant"
)

func decodeLegacyReply(secondary byte) (json.RawMessage, error) {
	key := catalogvaillant.B501LegacySequenceKey{
		B501LegacySequenceFamily:        "legacy-interface",
		B501LegacySequenceVariant:       "legacy-computer-interface",
		B501LegacySequencePrimary:       0xb5,
		B501LegacySequenceSecondary:     &secondary,
		B501LegacySequenceDirection:     "initiator-to-initiator",
		B501LegacySequenceField:         "status",
		B501LegacySequenceAlternative:   "positive",
		B501LegacySequenceInstanceScope: "none",
	}
	if secondary == 0x02 {
		key.B501LegacySequenceField = "data"
		key.B501LegacySequenceAlternative = "none"
	}
	entry, _, err := catalogvaillant.B501LegacySequenceLookup(key)
	return entry, err
}

// DeclareLegacySymbolicWrite exposes the B501 symbolic write envelope with caller-supplied data.
func DeclareLegacySymbolicWrite(registry semdriver.NativeRegistry, node semdriver.NodeRef, scope semdriver.ScopeID,
	source, target byte, send func(context.Context, protocol.Frame) (*protocol.Frame, error)) error {
	return registry.Method(node, semdriver.MethodSpec{
		Local: "write_legacy_symbolic", Schema: "ebusreg.b501_symbolic_write", Scope: scope,
	}, func(ctx context.Context, input []byte) ([]byte, error) {
		var args struct {
			Address *uint16 `json:"address"`
			Data    []byte  `json:"data"`
		}
		if err := json.Unmarshal(input, &args); err != nil {
			return nil, err
		}
		if args.Address == nil || len(args.Data) == 0 {
			return nil, fmt.Errorf("B501: a symbolic address and write data are required")
		}
		payload := binary.LittleEndian.AppendUint16([]byte{0xc0, 0}, *args.Address)
		reply, err := send(ctx, protocol.Frame{
			FrameType: protocol.FrameTypeInitiatorTarget, Source: source, Target: target,
			Primary: 0xb5, Secondary: 1, Data: append(payload, args.Data...),
		})
		if err != nil {
			return nil, err
		}
		var raw []byte
		if reply != nil {
			raw = reply.Data
		}
		return json.Marshal(raw)
	})
}
