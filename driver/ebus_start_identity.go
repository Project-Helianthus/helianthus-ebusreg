package driver

import (
	"context"
	"reflect"
	"strings"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

const (
	vaillantIdentityEnrichTimeout = 30 * time.Second
	delayedIdentityRetryDelay     = 75 * time.Second
	delayedIdentityAttempts       = 3
)

func (scan discoveryScan) rebuildAfterRegistryChange(state *discoveryScanState) {
	var current []registry.DeviceEntrySnapshot
	scan.registry.IterateSnapshots(func(device registry.DeviceEntrySnapshot) bool {
		for i := range device.Faces {
			device.Faces[i].DiscoverySource = 0
			device.Faces[i].VerificationState = 0
		}
		current = append(current, device)
		return true
	})
	if !reflect.DeepEqual(current, state.publishedRegistry) {
		state.publishedRegistry = current
		scan.rebuild()
	}
}

func (scan discoveryScan) enrich(ctx context.Context, cache []transport.EbusdScanResult, physicalAlreadyEnriched bool) {
	if !physicalAlreadyEnriched {
		scan.enrichVaillantIdentity(ctx)
	}
	enrichCachedScanSerials(scan.registry, cache)
	scan.enrichVaillantB524InterfaceIdentity(ctx)
}

func (scan discoveryScan) enrichVaillantB524InterfaceIdentity(ctx context.Context) {
	enrichCtx, cancel := context.WithTimeout(ctx, vaillantIdentityEnrichTimeout)
	defer cancel()
	owner.EnrichB524InterfaceIdentity(enrichCtx, scan.registry, &timeoutBus{bus: scan.bus, timeout: scan.cfg.ScanRequestTimeout},
		scan.cfg.ScanSource, scan.cfg.StartupCompanionTarget)
}

func (scan discoveryScan) enrichVaillantIdentity(ctx context.Context) {
	enrichCtx, cancel := context.WithTimeout(ctx, vaillantIdentityEnrichTimeout)
	defer cancel()
	bus := &timeoutBus{bus: scan.bus, timeout: scan.cfg.ScanRequestTimeout}
	scan.registry.IterateSnapshots(func(device registry.DeviceEntrySnapshot) bool {
		if enrichCtx.Err() != nil {
			return false
		}
		if device.SerialNumber != "" || !strings.EqualFold(device.Manufacturer, "Vaillant") {
			return true
		}
		address, ok := device.AddressByRole(registry.SlotRoleSlave)
		if !ok {
			address = device.PrimaryDisplayAddress()
		}
		serial, ok, err := registry.ReadVaillantScanID(enrichCtx, bus, scan.cfg.ScanSource, address)
		if err == nil && ok && serial != "" {
			registerScanSerial(scan.registry, device, address, serial)
		}
		return true
	})
}

func (scan discoveryScan) scheduleIdentityRetry(ctx context.Context, state *discoveryScanState, candidates []engine.TransportConfig) {
	if state.delayedIdentityScheduled || !scanHasMissingSerials(scan.registry) {
		return
	}
	state.delayedIdentityScheduled = true
	scan.delayed.Add(1)
	go func() {
		defer scan.delayed.Done()
		scan.retryIdentity(ctx, candidates, delayedIdentityRetryDelay)
	}()
}

func (scan discoveryScan) retryIdentity(ctx context.Context, candidates []engine.TransportConfig, delay time.Duration) {
	for attempt := 0; attempt < delayedIdentityAttempts; attempt++ {
		if !waitScanInterval(ctx, delay) || ctx.Err() != nil || !scanHasMissingSerials(scan.registry) {
			return
		}
		scan.enrichVaillantIdentity(ctx)
		var rows []transport.EbusdScanResult
		if len(candidates) != 0 {
			cached, err := scan.readCached(ctx, candidates[0])
			if err == nil {
				rows = cached
			}
		}
		scan.enrich(ctx, rows, true)
		if !scanHasMissingSerials(scan.registry) {
			scan.rebuild()
			return
		}
	}
}

func registerCachedScanRows(reg *registry.DeviceRegistry, rows []transport.EbusdScanResult) {
	for _, row := range rows {
		reg.Register(registry.DeviceInfo{
			Address: row.Address, Manufacturer: row.Manufacturer, DeviceID: row.DeviceID,
			SoftwareVersion: row.SoftwareVersion, HardwareVersion: row.HardwareVersion, SerialNumber: row.SerialNumber,
		})
	}
}

func scanHasMissingSerials(reg *registry.DeviceRegistry) bool {
	missing := false
	reg.IterateSnapshots(func(device registry.DeviceEntrySnapshot) bool {
		missing = strings.EqualFold(device.Manufacturer, "Vaillant") && strings.TrimSpace(device.SerialNumber) == ""
		return !missing
	})
	return missing
}

func enrichCachedScanSerials(reg *registry.DeviceRegistry, rows []transport.EbusdScanResult) {
	if len(rows) == 0 {
		return
	}
	byAddress := make(map[byte]transport.EbusdScanResult, len(rows))
	for _, row := range rows {
		if row.SerialNumber != "" {
			byAddress[row.Address] = row
		}
	}
	reg.IterateSnapshots(func(device registry.DeviceEntrySnapshot) bool {
		if device.SerialNumber != "" {
			return true
		}
		for _, address := range device.Addresses {
			row, ok := byAddress[address]
			if !ok {
				continue
			}
			if strings.EqualFold(device.Manufacturer, row.Manufacturer) &&
				(device.DeviceID == "" || row.DeviceID == "" || strings.EqualFold(device.DeviceID, row.DeviceID)) {
				registerScanSerial(reg, device, address, row.SerialNumber)
			}
			break
		}
		return true
	})
}

func registerScanSerial(reg *registry.DeviceRegistry, device registry.DeviceEntrySnapshot, address byte, serial string) {
	reg.Register(registry.DeviceInfo{
		Address: address, Manufacturer: device.Manufacturer, DeviceID: device.DeviceID,
		SoftwareVersion: device.SoftwareVersion, HardwareVersion: device.HardwareVersion, SerialNumber: serial,
	})
}
