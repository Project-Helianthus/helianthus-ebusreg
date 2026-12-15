package driver

import (
	"context"
	"log"
	"reflect"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"

	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

const (
	backgroundScanInitialDelay = 5 * time.Minute
	backgroundScanInterval     = 2 * time.Hour
	backgroundScanThrottle     = 200 * time.Millisecond
)

type throttledScanBus struct {
	bus   registry.ScanBus
	delay time.Duration
}

func (b throttledScanBus) Send(ctx context.Context, frame protocol.Frame) (*protocol.Frame, error) {
	if b.delay > 0 && !waitScanInterval(ctx, b.delay) {
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return b.bus.Send(ctx, frame)
}

func (scan discoveryScan) rememberIdentityRetry(state *discoveryScanState, candidates []engine.TransportConfig) {
	if state.identityRetryCandidates == nil && scanHasMissingSerials(scan.registry) {
		state.identityRetryCandidates = append([]engine.TransportConfig{}, candidates...)
	}
}

func (scan discoveryScan) startPostBootstrapWork(ctx context.Context, admissionFailed <-chan struct{}, state *discoveryScanState, path engine.TransportSourceSelectionPath) {
	if ctx.Err() != nil {
		return
	}
	if path == engine.TransportSourceSelectionCapable {
		select {
		case <-admissionFailed:
			return
		default:
		}
	}
	if state.identityRetryCandidates != nil {
		scan.scheduleIdentityRetry(ctx, state, state.identityRetryCandidates)
	}
	scan.startBackgroundScan(ctx, path, backgroundScanInitialDelay, backgroundScanInterval)
}

func (scan discoveryScan) startBackgroundScan(ctx context.Context, path engine.TransportSourceSelectionPath, initialDelay, interval time.Duration) {
	scan.delayed.Add(1)
	go func() {
		defer scan.delayed.Done()
		runOwnedTeardownTask(ctx)
		scan.runBackgroundScanLoop(ctx, path, initialDelay, interval)
	}()
}

func (scan discoveryScan) runBackgroundScanLoop(ctx context.Context, path engine.TransportSourceSelectionPath, initialDelay, interval time.Duration) {
	if !waitScanInterval(ctx, initialDelay) {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		scan.runBackgroundFullScan(ctx, path)
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}

func (scan discoveryScan) runBackgroundFullScan(ctx context.Context, path engine.TransportSourceSelectionPath) {
	targets := startupProbeTargets(scan.cfg, scan.source.probeTargets)
	if path == engine.TransportSourceSelectionCapable && len(targets) == 0 {
		log.Printf("background scan skipped: source selection requires explicit bounded targets")
		return
	}
	bus := throttledScanBus{
		bus:   &timeoutBus{bus: scan.bus, timeout: scan.cfg.ScanRequestTimeout},
		delay: backgroundScanThrottle,
	}
	before := backgroundRegistrySnapshot(scan.registry)
	devices, err := scan.discover(ctx, bus, scan.registry, scan.cfg.ScanSource, targets, path, scan.options.diagnosticFullRangeRetry, false)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		log.Printf("background scan error: %v", err)
	}
	aliasCanonicalCompanionsForDevices(scan.registry, devices)
	after := countRegistryDevices(scan.registry)
	if after > len(before) {
		scan.enrichVaillantIdentity(ctx)
	}
	scan.enrichVaillantB524InterfaceIdentity(ctx)
	if ctx.Err() == nil && !reflect.DeepEqual(before, backgroundRegistrySnapshot(scan.registry)) {
		scan.rebuild()
	}
	log.Printf("background scan: found=%d before=%d after=%d", len(devices), len(before), after)
}

func backgroundRegistrySnapshot(reg *registry.DeviceRegistry) []registry.DeviceEntrySnapshot {
	var snapshots []registry.DeviceEntrySnapshot
	reg.IterateSnapshots(func(device registry.DeviceEntrySnapshot) bool {
		// Startup publication also ignores discovery and verification labels.
		for i := range device.Faces {
			device.Faces[i].DiscoverySource = 0
			device.Faces[i].VerificationState = 0
		}
		snapshots = append(snapshots, device)
		return true
	})
	return snapshots
}
