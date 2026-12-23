package native

import (
	"encoding/binary"
	"fmt"
	"math"
	"strings"
	"sync"

	weishauptcat "github.com/Project-Helianthus/helianthus-ebusreg/catalog/weishaupt"
	"github.com/Project-Helianthus/helianthus-ebusreg/providers/weishaupt"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

// protocols/weishaupt/weishaupt-wrsol.md
func weishauptProfile(info registry.DeviceInfo) (VendorProfile, bool) {
	switch strings.ToUpper(strings.TrimSpace(info.Manufacturer)) {
	case "0XC5":
		// protocols/weishaupt/kromschroeder-5000.md documents the burner
		// controllers of this maker byte, not the solar controller.
		return burnerMemoryProfile("weishaupt", info), true
	case "WEISHAUPT", "0X10":
	default:
		return VendorProfile{}, false
	}
	provider := weishaupt.NewProvider()
	return VendorProfile{Name: "weishaupt", plane: provider.CreatePlanes(info)[0], reads: wrsolReads(), Messages: []VendorMessage{
		{Command: VendorCommand{0x07, 0x00}, Name: "date_time", Level: "documented", Passive: true, Write: true, Received: true, decode: decodeWeishauptDateTime},
		{Command: VendorCommand{0x07, 0x04}, Name: "identification", Level: "documented", Read: true},
		{Command: VendorCommand{0x09, 0x00}, Name: "ram", Level: "documented", Read: true},
	}}, true
}

// wrsolReads is the identification and one RAM read for each row of the page's
// address map.
var wrsolReads = sync.OnceValue(func() []VendorRead {
	reads := []VendorRead{{Command: VendorCommand{0x07, 0x04}, Params: map[string]any{}}}
	for address := 0; address <= math.MaxUint16; address++ {
		if _, ok := weishauptcat.RAMByAddress(uint16(address)); ok {
			reads = append(reads, VendorRead{Command: VendorCommand{0x09, 0x00}, Params: map[string]any{"address": uint16(address)}})
		}
	}
	return reads
})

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
