package native

import (
	"math"
	"strings"
	"sync"

	weishauptcat "github.com/Project-Helianthus/helianthus-ebusreg/catalog/weishaupt"
	"github.com/Project-Helianthus/helianthus-ebusreg/providers/weishaupt"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

// protocols/weishaupt/kromschroeder-5000.md
func kromschroederProfile(info registry.DeviceInfo) (VendorProfile, bool) {
	switch strings.ToUpper(strings.TrimSpace(info.Manufacturer)) {
	case "KROMSCHROEDER", "0X50":
	default:
		return VendorProfile{}, false
	}
	return burnerMemoryProfile("kromschroeder", info), true
}

// burnerMemoryProfile holds the messages of the burner controller family the
// page shares between its two maker bytes.
func burnerMemoryProfile(name string, info registry.DeviceInfo) VendorProfile {
	provider := weishaupt.NewProvider()
	return VendorProfile{Name: name, plane: provider.CreatePlanes(info)[0], reads: memoryReads(), Messages: []VendorMessage{
		{Command: VendorCommand{0x50, 0x00}, Name: "memory_read", Level: "documented", Read: true},
		{Command: VendorCommand{0x50, 0x01}, Name: "memory_write", Level: "documented", Write: true},
		{Command: VendorCommand{0x09, 0x02}, Name: "sregr", Level: "declared_passive", Passive: true},
		{Command: VendorCommand{0x09, 0x03}, Name: "sregw", Level: "declared_passive", Passive: true},
	}}
}

// memoryReads is one read for each identifier the page shows; the page gives
// no rule that derives the identifier of another address.
var memoryReads = sync.OnceValue(func() []VendorRead {
	var reads []VendorRead
	for address := 0; address <= math.MaxUint16; address++ {
		if id, ok := weishauptcat.ObservedMemoryID(uint16(address)); ok {
			reads = append(reads, VendorRead{Command: VendorCommand{0x50, 0x00}, Params: map[string]any{"id": id[:]}})
		}
	}
	return reads
})
