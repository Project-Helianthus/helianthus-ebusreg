package native

import (
	"encoding/binary"
	"fmt"
	"strings"

	weishauptcat "github.com/Project-Helianthus/helianthus-ebusreg/catalog/weishaupt"
	"github.com/Project-Helianthus/helianthus-ebusreg/providers/weishaupt"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

// protocols/weishaupt/weishaupt-wrsol.md
func weishauptProfile(info registry.DeviceInfo) (VendorProfile, bool) {
	switch strings.ToUpper(strings.TrimSpace(info.Manufacturer)) {
	case "WEISHAUPT", "0X10", "0XC5":
	default:
		return VendorProfile{}, false
	}
	provider := weishaupt.NewProvider()
	return VendorProfile{Name: "weishaupt", plane: provider.CreatePlanes(info)[0], Messages: []VendorMessage{
		{Command: VendorCommand{0x07, 0x00}, Name: "date_time", Level: "documented", Passive: true, Write: true, decode: decodeWeishauptDateTime},
		{Command: VendorCommand{0x07, 0x04}, Name: "identification", Level: "documented", Read: true},
		{Command: VendorCommand{0x09, 0x00}, Name: "ram", Level: "documented", Read: true},
	}}, true
}

func decodeWeishauptDateTime(data []byte) (any, error) {
	if len(data) != 9 {
		return nil, fmt.Errorf("weishaupt: date/time payload has %d bytes, want 9", len(data))
	}
	t := weishauptcat.DateTime{}
	fields := []*int{&t.Seconds, &t.Minutes, &t.Hours, &t.Day, &t.Month, &t.Weekday, &t.Year}
	for i, field := range fields {
		raw := data[i+2]
		if raw>>4 > 9 || raw&15 > 9 {
			return nil, fmt.Errorf("weishaupt: invalid BCD date/time byte %02x", raw)
		}
		*field = 10*int(raw>>4) + int(raw&15)
	}
	return struct {
		OutdoorC float64
		Time     weishauptcat.DateTime
	}{float64(int16(binary.LittleEndian.Uint16(data))) / 256, t}, nil
}
