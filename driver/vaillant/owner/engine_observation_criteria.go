package owner

import (
	"encoding/binary"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
)

// IsStrongDiscoveryEvidence reports whether the exchange qualifies for immediate discovery.
func (EngineCollaborator) IsStrongDiscoveryEvidence(request, response protocol.Frame) bool {
	switch {
	case request.Primary == vaillantExtRegisterPrimary && request.Secondary == vaillantExtRegisterSecondary:
		if len(request.Data) < 6 {
			return false
		}
		group := request.Data[2]
		address := binary.LittleEndian.Uint16(request.Data[4:6])
		return isB524ResponseCoherent(response.Data, group, address)
	case request.Primary == vaillantB509Primary && request.Secondary == vaillantB509Secondary:
		return len(request.Data) > 0 && request.Data[0] == 0x29 && len(response.Data) >= 4
	default:
		return false
	}
}

// IsImplementedFamily reports whether the traffic family is excluded from specimen retention.
func (EngineCollaborator) IsImplementedFamily(family string) bool {
	switch family {
	case "B509", "B516", "B524", "B555":
		return true
	default:
		return false
	}
}
