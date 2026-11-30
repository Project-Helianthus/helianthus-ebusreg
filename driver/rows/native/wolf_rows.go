package native

import (
	"encoding/binary"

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
	return VendorProfile{Name: "wolf", plane: provider.CreatePlanes(info)[0], Messages: []VendorMessage{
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
	kelvin := float64(int(binary.LittleEndian.Uint16(observation.Raw))*10+27315) / 100
	return publish("thermal.measurement.heat_generator_flow_temperature", kelvin)
}
