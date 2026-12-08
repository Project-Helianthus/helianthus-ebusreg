package driver

import (
	"log"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/productids"
)

func applyStaticSeedTable(reg *registry.DeviceRegistry) {
	seeds := productids.LoadSeedTable(true)
	if len(seeds) == 0 {
		return
	}
	now := time.Now()
	count := 0
	for _, seed := range seeds {
		for _, addr := range seed.Addresses {
			role := registry.SlotRoleUnknown
			switch addr.Role {
			case "initiator":
				role = registry.SlotRoleMaster
			case "target":
				role = registry.SlotRoleSlave
			}
			info := registry.DeviceInfo{
				Address:      addr.Addr,
				Manufacturer: seed.Manufacturer,
				DeviceID:     seed.DeviceID,
			}
			reg.RegisterStaticSeed(info, role, now)
			count++
		}
	}
	log.Printf("static seed table: planted %d address(es) across %d device(s) at startup (source=productids.LoadSeedTable, label=static_seed/candidate)", count, len(seeds))
}
