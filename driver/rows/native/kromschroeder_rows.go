package native

import (
	"strings"

	"github.com/Project-Helianthus/helianthus-ebusreg/providers/weishaupt"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

// protocols/weishaupt/kromschroeder-5000.md
func kromschroederProfile(info registry.DeviceInfo) (VendorProfile, bool) {
	switch strings.ToUpper(strings.TrimSpace(info.Manufacturer)) {
	case "KROMSCHROEDER", "0X50":
	default:
		return VendorProfile{}, false
	}
	provider := weishaupt.NewProvider()
	return VendorProfile{Name: "kromschroeder", plane: provider.CreatePlanes(info)[0], Messages: []VendorMessage{
		{Command: VendorCommand{0x50, 0x00}, Name: "memory_read", Level: "documented", Read: true},
		{Command: VendorCommand{0x50, 0x01}, Name: "memory_write", Level: "documented", Write: true},
		{Command: VendorCommand{0x09, 0x02}, Name: "sregr", Level: "declared_passive", Passive: true},
		{Command: VendorCommand{0x09, 0x03}, Name: "sregw", Level: "declared_passive", Passive: true},
	}}, true
}
