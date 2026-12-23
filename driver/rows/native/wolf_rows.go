package native

import (
	"sync"

	wolfcat "github.com/Project-Helianthus/helianthus-ebusreg/catalog/wolf"
	"github.com/Project-Helianthus/helianthus-ebusreg/providers/wolf"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

// protocols/wolf/wolf-protocols.md
func wolfProfile(info registry.DeviceInfo) (VendorProfile, bool) {
	provider := wolf.NewProvider()
	if !provider.Match(info) {
		return VendorProfile{}, false
	}
	return VendorProfile{Name: "wolf", plane: provider.CreatePlanes(info)[0], reads: wolfReads(), heatGenerator: isWolfBurner, Messages: []VendorMessage{
		wolfPassive(0x05, 0x03, "burner_status", true),
		wolfPassive(0x05, 0x04, "modulation_actual", true),
		wolfPassive(0x05, 0x07, "heat_request_status", true),
		wolfPassive(0x08, 0x00, "boiler_setpoint_transfer", true),
		wolfPassive(0x50, 0x14, "solar_status", false),
		wolfPassive(0x50, 0x17, "solar_pump", false),
		wolfPassive(0x50, 0x18, "solar_power", false),
		{Command: VendorCommand{0x50, 0x22}, Name: "service_parameter", Level: "documented", Read: true},
		{Command: VendorCommand{0x50, 0x23}, Name: "service_parameter_write", Level: "documented", Write: true},
	}}, true
}

// isWolfBurner reports the address the page's device table gives the boiler's
// primary burner controller.
func isWolfBurner(address byte) bool { return address == 0x08 }

// wolfServiceRegisters are the read identifiers of the page's register table.
var wolfServiceRegisters = [][3]byte{
	{0x84, 0x22, 0x00}, {0x29, 0x5a, 0x01}, {0xcd, 0x59, 0x01}, {0x1d, 0x3f, 0x01}, {0x25, 0x41, 0x01},
	{0xc1, 0x42, 0x01}, {0xde, 0x84, 0x02}, {0x9d, 0x43, 0x01}, {0xad, 0x78, 0x01}, {0x79, 0x40, 0x01},
	{0xb9, 0x55, 0x01}, {0x5d, 0x56, 0x01}, {0x20, 0x1f, 0x00}, {0xf4, 0x27, 0x00}, {0xf5, 0x70, 0x01},
	{0xd5, 0xf6, 0x01}, {0x31, 0x6c, 0x01}, {0x66, 0x28, 0x02}, {0xde, 0x2a, 0x02}, {0xaa, 0x26, 0x02},
	{0xb8, 0x02, 0x00}, {0x28, 0x0d, 0x00}, {0x24, 0x16, 0x00}, {0xe4, 0x03, 0x00}, {0xcc, 0x0e, 0x00},
	{0x6d, 0x6d, 0x01},
}

var wolfReads = sync.OnceValue(func() []VendorRead {
	reads := make([]VendorRead, 0, len(wolfServiceRegisters))
	for _, id := range wolfServiceRegisters {
		reads = append(reads, VendorRead{Command: VendorCommand{0x50, 0x22}, Params: map[string]any{"id": id[:]}})
	}
	return reads
})

func wolfPassive(primary, secondary byte, name string, write bool) VendorMessage {
	return VendorMessage{Command: VendorCommand{primary, secondary}, Name: name, Level: "documented", Passive: true, Write: write,
		decode: func(data []byte) (any, error) { return wolfcat.DecodeFrame(primary, secondary, data) },
	}
}

func publishWolfFlow(observation VendorObservation, heatGenerator bool, publish func(semreg.DefinitionID, float64) error) error {
	field, ok := observation.Value.(wolfcat.Field)
	if !heatGenerator || observation.Command != (VendorCommand{0x50, 0x22}) || !ok ||
		field.Name != "temp_vorlauf_ist" || len(observation.Raw) != 2 {
		return nil
	}
	celsius, ok := field.Value.(float64)
	if !ok {
		return nil
	}
	return publish("thermal.measurement.heat_generator_flow_temperature", celsius+273.15)
}
