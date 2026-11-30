package native

import (
	"strconv"
	"strings"
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/catalog/brink"
	"github.com/Project-Helianthus/helianthus-ebusreg/catalog/weishaupt"
	"github.com/Project-Helianthus/helianthus-ebusreg/catalog/wolf"
)

// The command and field keys are the public selectors from the QQ02 scope.
const scopeVendors = `wolf 0503 status stellgrad kesseltemp
wolf 0504 stellgradist stellgradmax
wolf 0507 status kesselsolltemp solldruck
wolf 0800 kesselsolltemp leistungszwang status
weishaupt 0700 outdoor_temperature date_time
weishaupt 0704 manufacturer device_id software_version hardware_version
weishaupt 0900 F484 F488 F48A F48C F492 F494 F496 F4C8 F4F2 F4F4 F4F6 F4F8 F4FC F504 F506 F508 F51C F530 F532 F536 F53A F53C F53E F540 F544 F558 F55A F55E F562 F564 F566 F568 F56C F56E F570 F572 F58A F58C F4CA F4CC F5B4 FC00 F430
kromschroeder 5000 0004 0005 0006 0007 0023 0026 0055 0056 005C 005D 005E 005F 0068 006A 006E 006F 0060 0061 0070 0071 0072 0074 0081 0082 0083 0084 0085 0087 008B 008D 0094 009B 009D
brink 4022 00 4E 4F 50 51 52 53 54 01 02 03 04 05 06 0B 0C 0D 12 13 27 28 40 41 07 08 09 0A 11 42 43 14 15 0E 0F 10 16 17 18 19 1A 1B 1C 1D 1E 1F 57 58 20 21 22 23 24 25 26 29 2A 2B 2C 2D 2E 2F 30 31 32 33 34 35 36 37 38 39 3A 3B 3C 3D 3E 3F 44 45 46 47 48 49 4A 4B 4C 4D 55 56
brink 4050 01 02 03 04 05 06 07 08 09 0A 0B 0C 0D 0E 0F 10 11 12 13 14 15 16 17 18 19 1A 1B 1C 1D 1E 1F 20 21 22 23 24 25 26 27 28 29 2A 2B 2C 2D 2E 2F 30 31 32 33 34 35 36 37 38 39 3A 3B 3C 3D 3E 3F 40 41 42 43 44 45 46 47 48 49 4A 4B 4C 4D 4E 4F D0 D1 D2 D3
brink 40FF factory_reset
brink 4091 reset_notifications
brink 4090 error_history`

func assertVendorScope(t *testing.T) {
	t.Helper()
	manufacturers := map[string]string{"wolf": "0x19", "weishaupt": "0x10", "kromschroeder": "0x50", "brink": "Brink"}
	var inventory []string
	for _, line := range strings.Split(scopeVendors, "\n") {
		parts := strings.Fields(line)
		vendor, command := parts[0], parts[1]
		profile := requireVendor(t, manufacturers[vendor], vendor)
		id, err := strconv.ParseUint(command, 16, 16)
		if err != nil {
			t.Fatal(err)
		}
		cmd := VendorCommand{byte(id >> 8), byte(id)}
		for _, field := range parts[2:] {
			key := vendor + " " + command + " " + field
			inventory = append(inventory, key)
			if !vendorScopeContains(profile, cmd, field) {
				t.Errorf("missing vendor row %s", key)
			}
		}
	}
	assertScopeInventory(t, inventory, 268, "0e2a8eb018e329c0627ea392786e2f73cf7be97ee064c6ba584bbe47a88092c1")
}

func vendorScopeContains(profile VendorProfile, cmd VendorCommand, field string) bool {
	for _, message := range profile.Messages {
		if message.Command == cmd && message.Level != "" {
			return vendorScopeField(profile, cmd, field)
		}
	}
	return false
}

func vendorScopeField(profile VendorProfile, cmd VendorCommand, field string) bool {
	id, _ := strconv.ParseUint(field, 16, 16)
	switch cmd {
	case VendorCommand{0x09, 0x00}:
		_, ok := weishaupt.RAMByAddress(uint16(id))
		return ok
	case VendorCommand{0x50, 0x00}:
		_, ok := weishaupt.MemoryRegisterByAddress(uint16(id))
		return ok
	case VendorCommand{0x40, 0x22}:
		_, ok := brink.SensorRegister(byte(id))
		return ok
	case VendorCommand{0x40, 0x50}:
		_, ok := brink.ParameterByID(byte(id))
		return ok
	}
	return vendorScopeMessageField(profile, cmd, field)
}

func vendorScopeMessageField(profile VendorProfile, cmd VendorCommand, field string) bool {
	switch profile.Name {
	case "wolf":
		vector := map[VendorCommand][]byte{
			{5, 3}: {1, 1, 10, 20}, {5, 4}: {10, 20}, {5, 7}: {1, 15, 20}, {8, 0}: {16, 0, 10, 20},
		}[cmd]
		names := map[VendorCommand]map[string]string{
			{5, 3}: {"status": "burner_state", "stellgrad": "modulation_raw", "kesseltemp": "kessel_temperature_raw"},
			{5, 4}: {"stellgradist": "modulation_actual", "stellgradmax": "modulation_max"},
			{5, 7}: {"status": "heat_request_state", "kesselsolltemp": "boiler_setpoint_raw", "solldruck": "target_pressure_raw"},
			{8, 0}: {"kesselsolltemp": "boiler_setpoint", "leistungszwang": "forced_output_raw", "status": "status_raw"},
		}
		obs, matched, err := profile.Observe(protocol.Frame{Primary: cmd.Primary, Secondary: cmd.Secondary, Data: vector})
		message, ok := obs.Value.(wolf.Message)
		if err == nil && matched && ok {
			for _, value := range message.Fields {
				if value.Name == names[cmd][field] && value.Value != nil {
					return true
				}
			}
		}
		return false
	case "weishaupt":
		return weishauptScopeField(profile, cmd, field)
	default:
		for _, message := range profile.Messages {
			if message.Command == cmd && message.Name == field {
				return true
			}
		}
		return false
	}
}

func weishauptScopeField(profile VendorProfile, cmd VendorCommand, field string) bool {
	if cmd.Secondary == 0 {
		observation, matched, err := profile.Observe(vendorFrame(cmd, []byte{0, 10, 0x59, 0, 0x23, 1, 1, 1, 0x25}))
		value, ok := observation.Value.(struct {
			OutdoorC float64
			Time     weishaupt.DateTime
		})
		return matched && err == nil && ok && ((field == "outdoor_temperature" && value.OutdoorC == 10) ||
			(field == "date_time" && value.Time.Seconds == 59))
	}
	observation, err := profile.RetainReply(cmd, vendorFrame(cmd, []byte{0x10, 'T', 'E', 'S', 'T', ' ', 0x12, 0, 0x34, 0}), nil)
	value, ok := observation.Value.(weishaupt.Identification)
	return err == nil && ok && ((field == "manufacturer" && value.Manufacturer == 0x10) ||
		(field == "device_id" && value.DeviceID == "TEST") ||
		(field == "software_version" && value.SoftwareVersion == 12) ||
		(field == "hardware_version" && value.HardwareVersion == 34))
}
