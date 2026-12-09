package driver

import (
	"context"
	"errors"
	"fmt"
	"log"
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

func (i *instance) startScan(ctx context.Context, cfg owner.Config, options discoveryScanOptions, substrate owner.Substrate) (StartupScanSignals, func()) {
	passive := startupSourceEngineConfig(cfg, substrate)
	cfg.TransportConfig = passive.TransportConfig
	rebuild := i.scanRebuild
	var rebuildMu sync.Mutex
	classifier, _ := substrate.Transport.(activeTxnClassifier)
	scan := discoveryScan{
		cfg: cfg, options: options, source: i.startupSource, registry: substrate.Registry,
		classifier: classifier, delayed: &i.scanDelayed, readCached: engine.ReadEbusdScanResults,
		fail: func(err error) {
			if report := i.startupUnits.fail(startupScanUnit, err); report != nil {
				report()
			}
		},
		confirm: func(ctx context.Context, source, target byte) bool {
			return owner.ConfirmStartupB524Coherent(ctx, substrate.Bus, cfg.SemanticRequestTimeout, source, target)
		},
		rebuild: func() {
			rebuildMu.Lock()
			defer rebuildMu.Unlock()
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
	var reportFailure func()
	if options.enabled && !scan.hasPrerequisites() {
		reportFailure = i.startupUnits.fail(startupScanUnit, errors.New("startup scan requires a bus and device registry"))
	}
	return scan.start(ctx, engine.PassiveTransportSupported(passive)), reportFailure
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
	fail       func(error)
	classifier activeTxnClassifier
	delayed    *sync.WaitGroup
}

type discoveryScanState struct {
	publishedRegistry                []registry.DeviceEntrySnapshot
	forceFullRange                   bool
	confirmationPending              bool
	fullRangeRecoveryAttempted       bool
	restrictedConfirmationAfterRetry bool
	delayedIdentityScheduled         bool
	identityRetryCandidates          []engine.TransportConfig
	directConfirmationRetries        int
	unconfirmedPasses                int
}

func (scan discoveryScan) hasPrerequisites() bool {
	return scan.bus != nil && scan.registry != nil
}

func (scan discoveryScan) start(ctx context.Context, passiveSupported bool) StartupScanSignals {
	signals := newScanSignalSet()
	path, adapterDirect := engine.ResolveSourceSelectionPath(scan.cfg.TransportConfig.Protocol)
	override := path == engine.TransportSourceSelectionCapable && scan.source.override != nil
	if !scan.options.enabled || !scan.hasPrerequisites() {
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
		var state discoveryScanState
		for ctx.Err() == nil {
			if scan.runPass(ctx, &state, signals, path, sourceMode, candidateAdmission, override) || !waitScanInterval(ctx, interval) {
				break
			}
		}
		signals.firstPass()
		signals.bootstrap()
		scan.startPostBootstrapWork(ctx, signals.AdmissionFailed, &state, path)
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
	scan.rememberIdentityRetry(state, pass.cacheConfig)
	scan.rebuildAfterRegistryChange(state)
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
			if scan.fail != nil {
				scan.fail(err)
			}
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
		scan.enrichVaillantIdentity(ctx)
	}
	log.Printf("startup scan: pass=%d device(s), total=%d", len(devices), total)
	pass.stats.logStats()
	pass.stats.logPassDiagnostics(sourceMode, len(pass.targets), scan.options.timeout)
	cancel()
	signals.firstPass()
	if total > 0 {
		var rows []transport.EbusdScanResult
		if pass.cacheErr == nil {
			rows = pass.cache
		}
		scan.enrich(ctx, rows, imported > 0)
		scan.rememberIdentityRetry(state, pass.cacheConfig)
	}
	scan.rebuildAfterRegistryChange(state)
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
