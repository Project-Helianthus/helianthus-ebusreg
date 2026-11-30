package native

import "github.com/Project-Helianthus/helianthus-ebusreg/vaillant/nativepoints"

var b524_02_05Rows = []registerRow{
	{point: nativepoints.Point{DeviceClass: "controller", Name: "solar_cylinder_bottom_temperature", NameStatus: "final", Primary: 0xb5, Secondary: 0x24, ValueClass: "numeric", ScaleDivisor: 1, Locations: []nativepoints.Location{{Opcode: 0x02, Group: 0x05, Register: 0x0004, InstanceRule: "unknown", Codec: "float32_le", ScaleDivisor: 1, NativeUnit: "°C"}}, Exportable: true}},
	{point: nativepoints.Point{DeviceClass: "controller", Name: "solar_cylinder_start_temperature_difference_limit", NameStatus: "final", Primary: 0xb5, Secondary: 0x24, ValueClass: "numeric", ScaleDivisor: 1, Locations: []nativepoints.Location{{Opcode: 0x02, Group: 0x05, Register: 0x0002, InstanceRule: "unknown", Codec: "float32_le", ScaleDivisor: 1, NativeUnit: "K"}}, Exportable: true}},
	{point: nativepoints.Point{DeviceClass: "controller", Name: "solar_cylinder_stop_temperature_difference_limit", NameStatus: "final", Primary: 0xb5, Secondary: 0x24, ValueClass: "numeric", ScaleDivisor: 1, Locations: []nativepoints.Location{{Opcode: 0x02, Group: 0x05, Register: 0x0003, InstanceRule: "unknown", Codec: "float32_le", ScaleDivisor: 1, NativeUnit: "K"}}, Exportable: true}},
	{point: nativepoints.Point{DeviceClass: "controller", Name: "solar_cylinder_temperature_limit_maximum", NameStatus: "final", Primary: 0xb5, Secondary: 0x24, ValueClass: "numeric", ScaleDivisor: 1, Locations: []nativepoints.Location{{Opcode: 0x02, Group: 0x05, Register: 0x0001, InstanceRule: "unknown", Codec: "float32_le", ScaleDivisor: 1, NativeUnit: "°C"}}, Exportable: true}},
}
