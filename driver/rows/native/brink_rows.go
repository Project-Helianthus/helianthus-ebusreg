package native

import (
	"strings"
	"sync"

	brinkcat "github.com/Project-Helianthus/helianthus-ebusreg/catalog/brink"
	"github.com/Project-Helianthus/helianthus-ebusreg/providers/brink"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

func brinkProfile(info registry.DeviceInfo) (VendorProfile, bool) {
	if !strings.EqualFold(strings.TrimSpace(info.Manufacturer), "Brink") {
		return VendorProfile{}, false
	}
	return BrinkProfile(info), true
}

// BrinkProfile is the profile of a Brink unit. The page names no manufacturer
// byte, so the caller selects the profile for a unit that answered a documented
// read (BrinkAnswer) and binds it to the unit's address in info.
// protocols/brink/brink-40xx.md
func BrinkProfile(info registry.DeviceInfo) VendorProfile {
	provider := brink.NewProvider()
	return VendorProfile{Name: "brink", plane: provider.CreatePlanes(info)[0], reads: brinkReads(), Messages: []VendorMessage{
		{Command: VendorCommand{0x40, 0x22}, Name: "sensor_status", Level: "documented", Read: true},
		{Command: VendorCommand{0x40, 0x50}, Name: "parameter_read", Level: "documented", Read: true},
		{Command: VendorCommand{0x40, 0x90}, Name: "error_history", Level: "unresolved_reply", Read: true},
		{Command: VendorCommand{0x40, 0x80}, Name: "parameter_write", Level: "documented", Write: true,
			Description: "id selects the parameter and value is its wire integer (physical value times the divisor). " +
				"Parameter 0xD0 (ebus_address) changes the bus position of the unit; the new position takes effect after the unit restarts."},
		{Command: VendorCommand{0x40, 0x91}, Name: "reset_notifications", Level: "documented", Write: true,
			Description: "Clears the active notification flags."},
		{Command: VendorCommand{0x40, 0xa1}, Name: "fan_mode_temporary", Level: "documented", Write: true,
			Description: "mode 0 to 3. The mode ends when the unit restarts."},
		{Command: VendorCommand{0x40, 0xcb}, Name: "fan_mode_persistent", Level: "documented", Write: true,
			Description: "mode 0 to 3. The mode is kept when the unit restarts."},
		{Command: VendorCommand{0x40, 0xff}, Name: "factory_reset", Level: "documented", Write: true,
			Description: "Resets all parameters to their factory defaults; the reset completes with a restart of the unit."},
	}}
}

// BrinkRecognitionRead is the one documented read that asks a device of an
// unknown maker whether it is a Brink unit: the model name, which every device
// cluster of the page has.
func BrinkRecognitionRead() VendorRead {
	return VendorRead{Command: VendorCommand{0x40, 0x22}, Params: map[string]any{"id": byte(0x52)}}
}

// BrinkAnswer reports whether reply answers the read that command and request
// name in the layout the page gives for that register. A request or a register
// the page does not lay out, and the error history, are no evidence.
func BrinkAnswer(command VendorCommand, request, reply []byte) bool {
	if len(request) != 1 {
		return false
	}
	switch command {
	case VendorCommand{0x40, 0x22}:
		reading, err := brinkcat.DecodeSensorReply(request[0], reply)
		register, _ := brinkcat.SensorRegister(request[0])
		return err == nil && reading.Known && (register.Kind != brinkcat.KindSTR || paddedASCII(reply))
	case VendorCommand{0x40, 0x50}:
		_, err := brinkcat.DecodeParameterReply(request[0], reply)
		return err == nil
	default:
		return false
	}
}

// paddedASCII reports whether text is printable ASCII followed by null padding.
func paddedASCII(text []byte) bool {
	padding := false
	for _, b := range text {
		switch {
		case b == 0:
			padding = true
		case padding || b < 0x20 || b > 0x7e:
			return false
		}
	}
	return true
}

// brinkReads is one read for each register and parameter of the page's tables
// and the error history.
var brinkReads = sync.OnceValue(func() []VendorRead {
	var reads []VendorRead
	add := func(secondary, id byte) {
		reads = append(reads, VendorRead{Command: VendorCommand{0x40, secondary}, Params: map[string]any{"id": id}})
	}
	for id := range 256 {
		if _, ok := brinkcat.SensorRegister(byte(id)); ok {
			add(brinkcat.SBSensorStatus, byte(id))
		}
	}
	for id := range 256 {
		if _, ok := brinkcat.ParameterByID(byte(id)); ok {
			add(brinkcat.SBParameterRead, byte(id))
		}
	}
	add(brinkcat.SBErrorHistory, 0)
	return reads
})
