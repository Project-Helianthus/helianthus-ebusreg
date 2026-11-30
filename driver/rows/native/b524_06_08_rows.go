package native

import "github.com/Project-Helianthus/helianthus-ebusreg/vaillant/nativepoints"

var b524_06_08Rows = []registerRow{
	{point: nativepoints.Point{DeviceClass: "controller", Name: "device_class_address", NameStatus: "ambiguous", Primary: 0xb5, Secondary: 0x24, ValueClass: "enumeration", ScaleDivisor: 1, Locations: []nativepoints.Location{{Opcode: 0x06, Group: 0x08, Register: 0x0002, InstanceRule: "indexed", InstanceMin: 1, InstanceMax: 8, Codec: "uint8", ScaleDivisor: 1}}, Withheld: "name_not_final"}},
	{point: nativepoints.Point{DeviceClass: "controller", Name: "device_connected", NameStatus: "ambiguous", Primary: 0xb5, Secondary: 0x24, ValueClass: "boolean", ScaleDivisor: 1, Locations: []nativepoints.Location{{Opcode: 0x06, Group: 0x08, Register: 0x0001, InstanceRule: "indexed", InstanceMin: 1, InstanceMax: 8, Codec: "uint8", ScaleDivisor: 1}}, Withheld: "name_not_final"}},
	{point: nativepoints.Point{DeviceClass: "controller", Name: "device_error_code", NameStatus: "ambiguous", Primary: 0xb5, Secondary: 0x24, ValueClass: "code", ScaleDivisor: 1, Locations: []nativepoints.Location{{Opcode: 0x06, Group: 0x08, Register: 0x0003, InstanceRule: "indexed", InstanceMin: 1, InstanceMax: 8, Codec: "float32_le", ScaleDivisor: 1}}, Withheld: "name_not_final"}},
	{point: nativepoints.Point{DeviceClass: "controller", Name: "device_firmware_version", NameStatus: "ambiguous", Primary: 0xb5, Secondary: 0x24, ValueClass: "version", ScaleDivisor: 1, Locations: []nativepoints.Location{{Opcode: 0x06, Group: 0x08, Register: 0x0004, InstanceRule: "indexed", InstanceMin: 1, InstanceMax: 8, Codec: "float32_le", ScaleDivisor: 1}}, Withheld: "name_not_final"}},
}
