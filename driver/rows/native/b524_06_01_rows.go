package native

import "github.com/Project-Helianthus/helianthus-ebusreg/vaillant/nativepoints"

var b524_06_01Rows = []registerRow{
	{point: nativepoints.Point{DeviceClass: "controller", Name: "device_class_address", NameStatus: "ambiguous", Primary: 0xb5, Secondary: 0x24, ValueClass: "enumeration", ScaleDivisor: 1, Locations: []nativepoints.Location{{Opcode: 0x06, Group: 0x01, Register: 0x0002, InstanceRule: "indexed", InstanceMin: 1, InstanceMax: 8, ScaleDivisor: 1}}, Withheld: "name_not_final"}},
	{point: nativepoints.Point{DeviceClass: "controller", Name: "device_connected", NameStatus: "ambiguous", Primary: 0xb5, Secondary: 0x24, ValueClass: "boolean", ScaleDivisor: 1, Locations: []nativepoints.Location{{Opcode: 0x06, Group: 0x01, Register: 0x0001, InstanceRule: "indexed", InstanceMin: 1, InstanceMax: 8, ScaleDivisor: 1}}, Withheld: "name_not_final"}},
	{point: nativepoints.Point{DeviceClass: "controller", Name: "device_error_code", NameStatus: "ambiguous", Primary: 0xb5, Secondary: 0x24, ValueClass: "code", ScaleDivisor: 1, Locations: []nativepoints.Location{{Opcode: 0x06, Group: 0x01, Register: 0x0003, InstanceRule: "indexed", InstanceMin: 1, InstanceMax: 8, ScaleDivisor: 1}}, Withheld: "name_not_final"}},
	{point: nativepoints.Point{DeviceClass: "controller", Name: "device_firmware_version", NameStatus: "ambiguous", Primary: 0xb5, Secondary: 0x24, ValueClass: "version", ScaleDivisor: 1, Locations: []nativepoints.Location{{Opcode: 0x06, Group: 0x01, Register: 0x0004, InstanceRule: "indexed", InstanceMin: 1, InstanceMax: 8, ScaleDivisor: 1}}, Withheld: "name_not_final"}},
	{point: nativepoints.Point{DeviceClass: "controller", Name: "heat_generator_error", NameStatus: "provisional", Primary: 0xb5, Secondary: 0x24, ValueClass: "unknown", ScaleDivisor: 1, Locations: []nativepoints.Location{{Opcode: 0x06, Group: 0x01, Register: 0x0012, InstanceRule: "indexed", InstanceMin: 1, InstanceMax: 8, ScaleDivisor: 1}}, Withheld: "name_not_final"}},
	{point: nativepoints.Point{DeviceClass: "controller", Name: "heat_generator_status", NameStatus: "provisional", Primary: 0xb5, Secondary: 0x24, ValueClass: "enumeration", ScaleDivisor: 1, Locations: []nativepoints.Location{{Opcode: 0x06, Group: 0x01, Register: 0x0015, InstanceRule: "indexed", InstanceMin: 1, InstanceMax: 8, ScaleDivisor: 1}}, Withheld: "name_not_final"}},
}
