package native

import (
	"strings"

	"github.com/Project-Helianthus/helianthus-ebusreg/providers/brink"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

// protocols/brink/brink-40xx.md
func brinkProfile(info registry.DeviceInfo) (VendorProfile, bool) {
	if !strings.EqualFold(strings.TrimSpace(info.Manufacturer), "Brink") {
		return VendorProfile{}, false
	}
	provider := brink.NewProvider()
	return VendorProfile{Name: "brink", plane: provider.CreatePlanes(info)[0], Messages: []VendorMessage{
		{Command: VendorCommand{0x40, 0x22}, Name: "sensor_status", Level: "documented", Read: true},
		{Command: VendorCommand{0x40, 0x50}, Name: "parameter_read", Level: "documented", Read: true},
		{Command: VendorCommand{0x40, 0x90}, Name: "error_history", Level: "unresolved_reply", Read: true},
		{Command: VendorCommand{0x40, 0x80}, Name: "parameter_write", Level: "documented", Write: true},
		{Command: VendorCommand{0x40, 0x91}, Name: "reset_notifications", Level: "documented", Write: true},
		{Command: VendorCommand{0x40, 0xa1}, Name: "fan_mode_temporary", Level: "documented", Write: true},
		{Command: VendorCommand{0x40, 0xcb}, Name: "fan_mode_persistent", Level: "documented", Write: true},
		{Command: VendorCommand{0x40, 0xff}, Name: "factory_reset", Level: "documented", Write: true},
	}}, true
}
