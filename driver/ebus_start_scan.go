package driver

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

const (
	defaultStartupScanTimeout  = 3 * time.Minute
	defaultStartupScanInterval = 30 * time.Second
	startupIdentityTimeout     = 30 * time.Second
	delayedIdentityRetryDelay  = 75 * time.Second
	delayedIdentityAttempts    = 3
)

// StartupScanSignals exposes the instance's first pass, bootstrap and admission decisions.
type StartupScanSignals struct {
	FirstPassDone          <-chan struct{}
	SemanticBootstrapReady <-chan struct{}
	ActiveProbePassed      <-chan struct{}
	AdmissionFailed        <-chan struct{}
	Done                   <-chan struct{}
}

type scanSignalSet struct {
	StartupScanSignals
	firstPass func()
	bootstrap func()
	passed    func()
	failed    func()
	done      func()
}

func newScanSignalSet() scanSignalSet {
	firstPass, bootstrap, passed, failed, done := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	return scanSignalSet{
		StartupScanSignals: StartupScanSignals{firstPass, bootstrap, passed, failed, done},
		firstPass:          sync.OnceFunc(func() { close(firstPass) }),
		bootstrap:          sync.OnceFunc(func() { close(bootstrap) }),
		passed:             func() { close(passed) },
		failed:             func() { close(failed) },
		done:               func() { close(done) },
	}
}

func (s scanSignalSet) resolveAdmission(passed bool) {
	if passed {
		s.passed()
	} else {
		s.failed()
	}
	s.bootstrap()
}

// AttachStartupScanRebuild installs the instance's rebuild callback before Start.
// The scan calls it synchronously after refreshing router planes. It must return before Stop can join the scan.
func (f *Factory) AttachStartupScanRebuild(key semdriver.InstanceKey, rebuild func() error) error {
	built, err := f.admissionInstance(key)
	if err != nil {
		return err
	}
	built.mu.Lock()
	defer built.mu.Unlock()
	if built.started {
		return fmt.Errorf("instance %q already started", key)
	}
	built.scanRebuild = rebuild
	return nil
}

// StartupScanSignals returns the running instance's startup scan signals.
func (f *Factory) StartupScanSignals(key semdriver.InstanceKey) (StartupScanSignals, error) {
	built, err := f.admissionInstance(key)
	if err != nil {
		return StartupScanSignals{}, err
	}
	built.mu.Lock()
	defer built.mu.Unlock()
	if !built.started {
		return StartupScanSignals{}, fmt.Errorf("instance %q has not started", key)
	}
	return built.scanSignals, nil
}

func (i *instance) startScan(ctx context.Context, cfg owner.Config, options discoveryScanOptions, substrate owner.Substrate) StartupScanSignals {
	passive := startupSourceEngineConfig(cfg, substrate)
	cfg.TransportConfig = passive.TransportConfig
	rebuild := i.scanRebuild
	classifier, _ := substrate.Transport.(activeTxnClassifier)
	scan := discoveryScan{
		cfg: cfg, options: options, source: i.startupSource, registry: substrate.Registry,
		classifier: classifier, delayed: &i.scanDelayed, readCached: engine.ReadEbusdScanResults,
		confirm: func(ctx context.Context, source, target byte) bool {
			return owner.ConfirmStartupB524Coherent(ctx, substrate.Bus, cfg.SemanticRequestTimeout, source, target)
		},
		rebuild: func() {
			if substrate.RefreshRouterPlanes != nil {
				substrate.RefreshRouterPlanes()
			}
			if rebuild != nil {
				if err := rebuild(); err != nil {
					log.Printf("startup scan: rebuild failed: %v", err)
				}
			}
		},
	}
	if substrate.Bus != nil {
		scan.bus = substrate.Bus
	}
	return scan.start(ctx, engine.PassiveTransportSupported(passive))
}

type discoveryScan struct {
	cfg        owner.Config
	options    discoveryScanOptions
	source     startupSourceOptions
	bus        registry.ScanBus
	registry   *registry.DeviceRegistry
	confirm    func(context.Context, byte, byte) bool
	discover   func(context.Context, registry.ScanBus, *registry.DeviceRegistry, byte, []byte, engine.TransportSourceSelectionPath, bool, bool) ([]registry.DeviceEntry, error)
	readCached func(context.Context, engine.TransportConfig) ([]transport.EbusdScanResult, error)
	rebuild    func()
	classifier activeTxnClassifier
	delayed    *sync.WaitGroup
}

type discoveryScanState struct {
	previousTotal                    int
	forceFullRange                   bool
	confirmationPending              bool
	fullRangeRecoveryAttempted       bool
	restrictedConfirmationAfterRetry bool
	delayedIdentityScheduled         bool
	directConfirmationRetries        int
	unconfirmedPasses                int
}

func (scan discoveryScan) start(ctx context.Context, passiveSupported bool) StartupScanSignals {
	signals := newScanSignalSet()
	path, adapterDirect := engine.ResolveSourceSelectionPath(scan.cfg.TransportConfig.Protocol)
	override := path == engine.TransportSourceSelectionCapable && scan.source.override != nil
	if !scan.options.enabled || scan.bus == nil || scan.registry == nil {
		signals.firstPass()
		signals.resolveAdmission(path != engine.TransportSourceSelectionCapable || override)
		signals.done()
		return signals.StartupScanSignals
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if scan.discover == nil {
		scan.discover = startupScanWithFullRangeGuard
	}
	originalSource := scan.cfg.ScanSource
	scan.cfg.ScanSource = resolveStartupScanSource(originalSource, scan.source.auto, passiveSupported)
	if override {
		scan.cfg.ScanSource = *scan.source.override
	}
	sourceMode := startupScanSourceMode(originalSource, scan.source.auto, scan.cfg.ScanSource)
	if adapterDirect {
		log.Printf("startup scan: adapter-direct multiplexer uses source-selection admission")
	}
	candidateAdmission := path == engine.TransportSourceSelectionCapable && !override && scan.cfg.StartupCompanionTarget != 0
	interval := scan.options.interval
	if interval <= 0 {
		interval = defaultStartupScanInterval
	}
	go func() {
		defer signals.done()
		defer signals.bootstrap()
		defer signals.firstPass()
		var state discoveryScanState
		for ctx.Err() == nil {
			if scan.runPass(ctx, &state, signals, path, sourceMode, candidateAdmission, override) || !waitScanInterval(ctx, interval) {
				return
			}
		}
	}()
	return signals.StartupScanSignals
}

type discoveryScanPass struct {
	stats       *statsBus
	targets     []byte
	cache       []transport.EbusdScanResult
	cacheConfig []engine.TransportConfig
	cacheErr    error
	fullRange   bool
}

func (scan discoveryScan) confirmTarget(ctx context.Context, target byte) bool {
	return scan.confirm(ctx, scan.cfg.ScanSource, target)
}

func (scan discoveryScan) preparePass(ctx context.Context, fullRange bool) discoveryScanPass {
	pass := discoveryScanPass{
		stats: &statsBus{
			bus:    &timeoutBus{bus: scan.bus, timeout: scan.cfg.ScanRequestTimeout},
			source: scan.cfg.ScanSource, classifier: scan.classifier,
		},
		fullRange: fullRange,
	}
	if !fullRange {
		pass.targets = startupProbeTargets(scan.cfg, scan.source.probeTargets)
	}
	if candidates := ebusdScanTargetCandidates(scan.cfg.TransportConfig); len(candidates) != 0 {
		pass.cache, pass.cacheErr = scan.readCached(ctx, candidates[0])
		if fullRange || len(pass.cache) > 0 {
			pass.cacheConfig = candidates
		}
	}
	if fullRange {
		log.Printf("startup scan: retrying with full target range after partial ebusd inventory")
	} else if len(pass.targets) == 0 {
		for _, row := range pass.cache {
			pass.targets = append(pass.targets, row.Address)
		}
	}
	return pass
}

type preloadResult int

const (
	scanAfterPreload preloadResult = iota
	retryAfterPreload
	stopAfterPreload
)

func (scan discoveryScan) preload(ctx context.Context, pass discoveryScanPass, state *discoveryScanState, signals scanSignalSet, candidateAdmission bool) preloadResult {
	if pass.fullRange {
		return scanAfterPreload
	}
	if pass.cacheErr != nil {
		log.Printf("startup scan preload error: %v", pass.cacheErr)
		return scanAfterPreload
	}
	if len(pass.cache) == 0 {
		return scanAfterPreload
	}
	before := countRegistryDevices(scan.registry)
	registerCachedScanRows(scan.registry, pass.cache)
	total := countRegistryDevices(scan.registry)
	imported := max(0, total-before)
	log.Printf("startup scan preload: imported=%d total=%d (ebusd-tcp)", imported, total)
	scan.enrich(ctx, pass.cache, false)
	scan.scheduleIdentityRetry(ctx, state, pass.cacheConfig)
	scan.rebuildAfterCountChange(state, total)
	if ctx.Err() != nil {
		return stopAfterPreload
	}
	confirmed := scan.updateConfirmation(ctx, state, total, imported, false)
	if scan.queueFullRange(ctx, pass, state, confirmed) {
		return retryAfterPreload
	}
	if shouldStopSourceAdmissionScan(candidateAdmission, false, total, state.confirmationPending, confirmed, false) {
		signals.resolveAdmission(sourceAdmissionProbeSatisfied(candidateAdmission, false, confirmed))
		signals.firstPass()
		return stopAfterPreload
	}
	if state.confirmationPending && len(pass.targets) > 0 && !confirmed {
		return scanAfterPreload
	}
	signals.firstPass()
	return retryAfterPreload
}

func (scan discoveryScan) runPass(ctx context.Context, state *discoveryScanState, signals scanSignalSet, path engine.TransportSourceSelectionPath, sourceMode string, candidateAdmission, override bool) bool {
	passCtx, cancel := ctx, func() {}
	if scan.options.timeout > 0 {
		passCtx, cancel = context.WithTimeout(ctx, scan.options.timeout)
	}
	defer cancel()
	pass := scan.preparePass(passCtx, state.forceFullRange)
	state.forceFullRange = false
	if ctx.Err() != nil {
		return true
	}
	switch scan.preload(ctx, pass, state, signals, candidateAdmission) {
	case retryAfterPreload:
		return false
	case stopAfterPreload:
		return true
	}

	devices, err := scan.discover(passCtx, pass.stats, scan.registry, scan.cfg.ScanSource,
		pass.targets, path, scan.options.diagnosticFullRangeRetry, false)
	if ctx.Err() != nil {
		return true
	}
	if err != nil {
		log.Printf("startup scan error: %v", err)
		if path == engine.TransportSourceSelectionCapable && isBoundedTargetsRequiredError(err) {
			signals.failed()
			return true
		}
	}
	aliasCanonicalCompanionsForDevices(scan.registry, devices)
	total := countRegistryDevices(scan.registry)
	imported := 0
	stats := pass.stats.stats
	if total == 0 && len(devices) == 0 && len(pass.cacheConfig) > 0 &&
		stats.ok == 0 && (stats.timeouts > 0 || stats.collisions > 0) {
		registerCachedScanRows(scan.registry, pass.cache)
		imported = len(pass.cache)
		total = countRegistryDevices(scan.registry)
	}
	if imported > 0 {
		log.Printf("startup scan fallback: imported %d device(s) from ebusd scan result", imported)
		scan.enrichPhysicalIdentity(ctx)
	}
	log.Printf("startup scan: pass=%d device(s), total=%d", len(devices), total)
	pass.stats.logStats()
	pass.stats.logPassDiagnostics(sourceMode, len(pass.targets), scan.options.timeout)
	cancel()
	signals.firstPass()
	if total > 0 {
		scan.enrich(ctx, pass.cache, imported > 0)
		scan.scheduleIdentityRetry(ctx, state, pass.cacheConfig)
	}
	scan.rebuildAfterCountChange(state, total)
	if ctx.Err() != nil {
		return true
	}

	active := len(devices) > 0 || stats.ok > 0
	confirmed := scan.updateConfirmation(ctx, state, total, imported, active)
	exhausted := state.updateRetryCounts(pass, path, total, confirmed)
	log.Printf("startup scan: confirmation pending=%v satisfied=%v exhausted=%v restricted=%v total=%d",
		state.confirmationPending, confirmed, exhausted, len(pass.targets) > 0, total)
	rootWaived := override && !confirmed && startupScanInventoryHasNoRegulatorIdentity(scan.registry)
	if rootWaived {
		log.Printf("startup scan: root confirmation not required: inventory has no regulator identity; active confirmation=%v", active)
	}
	if (candidateAdmission || rootWaived) && active {
		signals.resolveAdmission(true)
		return true
	}
	if scan.queueFullRange(ctx, pass, state, confirmed) {
		return false
	}
	if shouldStopSourceAdmissionScan(candidateAdmission, active, total, state.confirmationPending, confirmed, exhausted) {
		signals.resolveAdmission(sourceAdmissionProbeSatisfied(candidateAdmission, active, confirmed))
		return true
	}
	return false
}

func (scan discoveryScan) updateConfirmation(ctx context.Context, state *discoveryScanState, total, imported int, active bool) bool {
	confirmed := startupScanConfirmationSatisfied(ctx, scan.cfg, scan.registry, scan.confirmTarget, total, active)
	state.confirmationPending, state.fullRangeRecoveryAttempted = updateStartupScanConfirmationState(
		total, imported, state.confirmationPending, state.fullRangeRecoveryAttempted, confirmed, startupScanHasVaillantInventory(scan.registry),
	)
	return confirmed
}

func (scan discoveryScan) queueFullRange(ctx context.Context, pass discoveryScanPass, state *discoveryScanState, confirmed bool) bool {
	if confirmed || !state.confirmationPending || state.fullRangeRecoveryAttempted ||
		!shouldRetryDiscoveryWithFullRange(ctx, scan.cfg, scan.registry, scan.confirmTarget, len(pass.targets) > 0, pass.fullRange) {
		return false
	}
	state.forceFullRange = true
	state.fullRangeRecoveryAttempted = true
	state.restrictedConfirmationAfterRetry = true
	return true
}

func (state *discoveryScanState) updateRetryCounts(pass discoveryScanPass, path engine.TransportSourceSelectionPath, total int, confirmed bool) bool {
	restricted := len(pass.targets) > 0
	exhausted := state.confirmationPending && !confirmed && restricted && !pass.fullRange && state.restrictedConfirmationAfterRetry
	if state.confirmationPending && !confirmed && total > 0 && (!restricted || path == engine.TransportSourceSelectionCapable) {
		state.directConfirmationRetries++
		if state.directConfirmationRetries >= 2 {
			exhausted = true
			log.Printf("startup scan: direct-scan confirmation exhausted after %d retries", state.directConfirmationRetries)
		}
	}
	if total > 0 && !confirmed {
		state.unconfirmedPasses++
	} else {
		state.unconfirmedPasses = 0
	}
	if state.unconfirmedPasses >= startupScanMaxUnconfirmedPasses && !exhausted {
		exhausted = true
		log.Printf("startup scan: unconfirmed passes=%d reached safety limit", state.unconfirmedPasses)
	}
	if confirmed || exhausted {
		state.restrictedConfirmationAfterRetry = false
		state.directConfirmationRetries = 0
	}
	return exhausted
}

func (scan discoveryScan) rebuildAfterCountChange(state *discoveryScanState, total int) {
	if total > 0 && total != state.previousTotal {
		state.previousTotal = total
		scan.rebuild()
	}
}

func (scan discoveryScan) enrich(ctx context.Context, cache []transport.EbusdScanResult, physicalAlreadyEnriched bool) {
	if !physicalAlreadyEnriched {
		scan.enrichPhysicalIdentity(ctx)
	}
	enrichCachedScanSerials(scan.registry, cache)
	enrichCtx, cancel := context.WithTimeout(ctx, startupIdentityTimeout)
	defer cancel()
	owner.EnrichB524InterfaceIdentity(enrichCtx, scan.registry, &timeoutBus{bus: scan.bus, timeout: scan.cfg.ScanRequestTimeout},
		scan.cfg.ScanSource, scan.cfg.StartupCompanionTarget)
}

func (scan discoveryScan) enrichPhysicalIdentity(ctx context.Context) {
	enrichCtx, cancel := context.WithTimeout(ctx, startupIdentityTimeout)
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
		scan.enrichPhysicalIdentity(ctx)
		var rows []transport.EbusdScanResult
		if len(candidates) != 0 {
			rows, _ = scan.readCached(ctx, candidates[0])
		}
		scan.enrich(ctx, rows, true)
		if !scanHasMissingSerials(scan.registry) {
			scan.rebuild()
			return
		}
	}
}

func waitScanInterval(ctx context.Context, interval time.Duration) bool {
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func countRegistryDevices(reg *registry.DeviceRegistry) int {
	count := 0
	reg.Iterate(func(registry.DeviceEntry) bool {
		count++
		return true
	})
	return count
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
