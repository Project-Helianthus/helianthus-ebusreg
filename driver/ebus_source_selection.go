package driver

import (
	"context"
	"fmt"
	"log"
	"slices"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// StartupSourceMethod is the runtime-state method for a startup source decision.
type StartupSourceMethod string

const (
	// StartupSourceWarmup is used for passive, default-policy and configured candidates.
	StartupSourceWarmup StartupSourceMethod = "source_selection_warmup"
	// StartupSourceExplicitValidateOnly is used for a synchronous explicit source.
	StartupSourceExplicitValidateOnly StartupSourceMethod = "explicit_validate_only"
	// StartupSourceEbusdTCPFallback is used when ebusd owns the bus source.
	StartupSourceEbusdTCPFallback StartupSourceMethod = "ebusd-tcp-fallback"
)

// StartupSourceSelection contains a candidate and the settings for the startup scan.
// An empty Method means there is no candidate even if ScanSource can be used to scan.
type StartupSourceSelection struct {
	Source       byte
	ScanSource   byte
	Companion    byte
	ProbeTargets []byte
	Method       StartupSourceMethod
}

type startupSourceOptions struct {
	auto             bool
	override         *byte
	validateOverride bool
	probeTargets     []byte
}

type startupSourceHooks struct {
	hint       func() (byte, bool)
	admitted   func(byte, byte, string)
	transition func(string, byte, byte, string)
	selection  *startupSelectionRegistration
}

// AttachStartupSourceHint registers the instance's historical hint supplier before Start.
func (f *Factory) AttachStartupSourceHint(key semdriver.InstanceKey, hint func() (byte, bool)) error {
	if hint == nil {
		return fmt.Errorf("nil startup source hint supplier for instance %q", key)
	}
	return f.attachStartupSourceHooks(key, startupSourceHooks{hint: hint})
}

// AttachAdmittedSourceNotifier registers the instance's admission callback before Start.
func (f *Factory) AttachAdmittedSourceNotifier(key semdriver.InstanceKey, notify func(source, companion byte, method string)) error {
	if notify == nil {
		return fmt.Errorf("nil admitted source notifier for instance %q", key)
	}
	return f.attachStartupSourceHooks(key, startupSourceHooks{admitted: notify})
}

func (f *Factory) attachStartupSourceHooks(key semdriver.InstanceKey, hooks startupSourceHooks) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.hostSinks[key].started {
		return fmt.Errorf("instance %q already started", key)
	}
	if hooks.selection != nil && f.startingKeys[key] > 0 {
		return fmt.Errorf("instance %q is starting", key)
	}
	current := f.sourceHooks[key]
	if hooks.hint != nil {
		if current.hint != nil {
			return fmt.Errorf("instance %q already has a startup source hint supplier", key)
		}
		current.hint = hooks.hint
	}
	if hooks.admitted != nil {
		if current.admitted != nil {
			return fmt.Errorf("instance %q already has an admitted source notifier", key)
		}
		current.admitted = hooks.admitted
	}
	if hooks.transition != nil {
		if current.transition != nil {
			return fmt.Errorf("instance %q already has an admission transition hook", key)
		}
		current.transition = hooks.transition
	}
	if hooks.selection != nil {
		if current.selection != nil {
			return fmt.Errorf("instance %q already has a startup selection observer", key)
		}
		current.selection = hooks.selection
	}
	f.sourceHooks[key] = current
	return nil
}

func (f *Factory) startupSourceHooksFor(key semdriver.InstanceKey) startupSourceHooks {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sourceHooks[key]
}

// SelectStartupSource decides the startup addresses for a running instance.
// This query does not change the instance's admission.
func (f *Factory) SelectStartupSource(ctx context.Context, key semdriver.InstanceKey) (StartupSourceSelection, error) {
	built, err := f.admissionInstance(key)
	if err != nil {
		return StartupSourceSelection{}, err
	}
	built.mu.Lock()
	runCtx, cfg, opts, substrate, lane, hint := built.runCtx, built.cfg, built.startupSource, built.substrate, built.passive, built.sourceHooks.hint
	built.mu.Unlock()
	if runCtx == nil || runCtx.Err() != nil {
		return StartupSourceSelection{}, fmt.Errorf("instance %q is not running", key)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(runCtx, cancel)
	defer stop()
	decision, err := chooseStartupSource(ctx, cfg, opts, built.sourceSelectionEngineConfig(cfg, substrate), lane, hint, nil)
	if runCtx.Err() != nil {
		return StartupSourceSelection{}, runCtx.Err()
	}
	if ctx.Err() != nil {
		return StartupSourceSelection{}, ctx.Err()
	}
	return decision, err
}

func startupSourceEngineConfig(cfg owner.Config, substrate owner.Substrate) engine.Config {
	passive := engine.DefaultConfig()
	passive.TransportConfig = cfg.TransportConfig
	if normalized, err := engine.NormalizeTransportConfig(passive.TransportConfig); err == nil {
		passive.TransportConfig = normalized
	}
	passive.PassiveTransport = substrate.PassiveTransport
	passive.BroadcastListen = cfg.BroadcastListen
	passive.Collaborator = owner.EngineCollaborator{}
	return passive
}

func startStartupSourceLane(ctx context.Context, cfg owner.Config, substrate owner.Substrate) (*passiveLane, error) {
	passive := startupSourceEngineConfig(cfg, substrate)
	path, _ := engine.ResolveSourceSelectionPath(passive.TransportConfig.Protocol)
	if path != engine.TransportSourceSelectionCapable || !passive.BroadcastListen || !engine.PassiveTransportSupported(passive) {
		return nil, nil
	}
	laneCtx, cancel := context.WithCancel(ctx)
	reconstructor, err := engine.StartPassiveTransactionReconstructor(laneCtx, passive)
	if err != nil {
		cancel()
		return nil, err
	}
	return &passiveLane{cancel: cancel, reconstructor: reconstructor}, nil
}

// selectStartupSource decides the startup addresses the scan runs with. A non-nil recorder observes
// the selector run; the caller reports the finished decision with finishStartupSelection. The
// preview of SelectStartupSource is the unmodified chooseStartupSource result.
func selectStartupSource(ctx context.Context, cfg owner.Config, opts startupSourceOptions, passive engine.Config, lane *passiveLane, hint func() (byte, bool), rec *startupSelectionRecorder) (StartupSourceSelection, error) {
	decision, err := chooseStartupSource(ctx, cfg, opts, passive, lane, hint, rec)
	if err != nil {
		return decision, err
	}
	return withConfiguredProbeTargets(decision, opts, passive.TransportConfig.Protocol), nil
}

// withConfiguredProbeTargets bounds the directed probes of a configured direct source that supplied
// no targets, with the structural targets of the native selection. A supplied list is never replaced,
// including one that sanitizes to nothing, and no other selection path is changed.
func withConfiguredProbeTargets(decision StartupSourceSelection, opts startupSourceOptions, kind engine.TransportProtocol) StartupSourceSelection {
	path, _ := engine.ResolveSourceSelectionPath(kind)
	if path != engine.TransportSourceSelectionCapable || decision.Method != StartupSourceWarmup ||
		opts.auto || opts.override != nil || len(opts.probeTargets) != 0 || len(decision.ProbeTargets) != 0 {
		return decision
	}
	decision.ProbeTargets = startupProbeTargetsForSelection(protocol.SourceAddressSelection{
		Source: decision.Source, Companion: decision.Companion,
	})
	return decision
}

// finishStartupSelection reports the decision to the recorder. The startup scan sanitizes and
// deduplicates the decision's targets, so that count of the effective targets is reported.
func finishStartupSelection(rec *startupSelectionRecorder, decision StartupSourceSelection) {
	rec.finish(len(sanitizeStartupProbeTargets(decision.ProbeTargets, decision.ScanSource, decision.Companion)))
}

func chooseStartupSource(ctx context.Context, cfg owner.Config, opts startupSourceOptions, passive engine.Config, lane *passiveLane, hint func() (byte, bool), rec *startupSelectionRecorder) (StartupSourceSelection, error) {
	kind := passive.TransportConfig.Protocol
	path, adapterDirect := engine.ResolveSourceSelectionPath(kind)
	if adapterDirect {
		log.Printf("startup source selection: adapter-direct multiplexer detected; treating as source-selection-capable (underlying transport is always ENH/ENS)")
	}
	source, companion := cfg.ScanSource, cfg.StartupCompanionTarget
	if opts.auto && kind != engine.TransportEbusdTCP {
		source = 0
	}
	passiveSupported := engine.PassiveTransportSupported(passive)
	if path == engine.TransportSourceSelectionStaticFallback {
		if kind != engine.TransportEbusdTCP {
			log.Printf("startup source selection: classifier produced static-fallback for transport protocol=%q (unknown/empty)", kind)
		}
		rec.classify(StartupSelectionStaticFallback)
		return staticStartupSource(kind, source, companion, opts, passiveSupported), nil
	}

	observeFirst := cfg.BroadcastListen && passiveSupported && lane != nil
	if opts.override != nil {
		source = *opts.override
		log.Printf("startup source selection explicit_validate_only source=0x%02X confidence=low", source)
		rec.classify(StartupSelectionExplicitSource)
		if opts.validateOverride {
			rec.classify(StartupSelectionExplicitValidation)
			rec.setConflict(StartupConflictUnavailable)
		}
		if observeFirst && opts.validateOverride {
			preferred, ok, err := warmupStartupSource(ctx, lane, hint, rec)
			if err != nil {
				return StartupSourceSelection{}, err
			}
			if ok && preferred.Source != source {
				rec.setConflict(StartupConflictDiffers)
				log.Printf("WARN: startup source selection explicit_source_conflict_detected=1 explicit_source=0x%02X selector_preferred=0x%02X", source, preferred.Source)
			} else if ok {
				rec.setConflict(StartupConflictAgreement)
			}
		}
		return StartupSourceSelection{Source: source, ScanSource: source, Companion: companion,
			ProbeTargets: sanitizeStartupProbeTargets(opts.probeTargets, source, companion), Method: StartupSourceExplicitValidateOnly}, nil
	}

	if observeFirst {
		result, ok, err := warmupStartupSource(ctx, lane, hint, rec)
		if err != nil {
			return StartupSourceSelection{}, err
		}
		if ok {
			rec.classify(StartupSelectionAutomaticWarmup)
			log.Printf("startup source selection candidate source=0x%02X companion_target=0x%02X", result.Source, result.Companion)
			return selectedStartupSource(result, opts.probeTargets), nil
		}
		rec.classify(StartupSelectionDegraded)
	} else if opts.auto {
		rec.defaultPolicyStarted()
		result, err := engine.SelectDefaultStartupSourceAddress(ctx)
		rec.selectorReturned(err, ctx.Err() != nil)
		if err == nil {
			rec.classify(StartupSelectionDefaultPolicy)
			log.Printf("startup source selection candidate source=0x%02X companion_target=0x%02X provenance=source_selection_default_policy", result.Source, result.Companion)
			return selectedStartupSource(result, opts.probeTargets), nil
		}
		rec.classify(StartupSelectionDegraded)
		log.Printf("startup source selection degraded reason=source_selection_default_policy_failed err=%v", err)
	} else if source != 0 {
		rec.classify(StartupSelectionConfiguredSource)
		if companion == 0 {
			companion = protocol.CompanionAddressForSource(source)
		}
		log.Printf("startup source selection candidate source=0x%02X companion_target=0x%02X provenance=configured_source", source, companion)
		return StartupSourceSelection{Source: source, ScanSource: source, Companion: companion,
			ProbeTargets: slices.Clone(opts.probeTargets), Method: StartupSourceWarmup}, nil
	}

	rec.classifyUnset(StartupSelectionNoCandidate)
	source = resolveStartupScanSource(source, opts.auto, passiveSupported)
	return StartupSourceSelection{ScanSource: source, Companion: companion,
		ProbeTargets: sanitizeStartupProbeTargets(opts.probeTargets, source, companion)}, nil
}

func resolveStartupScanSource(source byte, auto, passiveSupported bool) byte {
	if auto && source == 0 && passiveSupported {
		return 0xF7
	}
	return source
}

func staticStartupSource(kind engine.TransportProtocol, source, companion byte, opts startupSourceOptions, passiveSupported bool) StartupSourceSelection {
	scanSource := resolveStartupScanSource(source, opts.auto, passiveSupported)
	decision := StartupSourceSelection{ScanSource: scanSource, Companion: companion,
		ProbeTargets: sanitizeStartupProbeTargets(opts.probeTargets, scanSource, companion)}
	switch {
	case kind == engine.TransportEbusdTCP && opts.auto && source == 0:
		decision.Source, decision.Method = 0xF0, StartupSourceEbusdTCPFallback
	case kind == engine.TransportEbusdTCP && !opts.auto && source != 0:
		decision.Source, decision.Method = source, StartupSourceEbusdTCPFallback
	case !opts.auto && source != 0:
		decision.Source, decision.Method = source, StartupSourceExplicitValidateOnly
	}
	return decision
}

func warmupStartupSource(ctx context.Context, lane *passiveLane, hint func() (byte, bool), rec *startupSelectionRecorder) (protocol.SourceAddressSelection, bool, error) {
	var reconstructor *engine.PassiveTransactionReconstructor
	if lane != nil {
		reconstructor = lane.reconstructor
	}
	bus, err := engine.NewSourceSelectionBusAdapter(reconstructor, "startup_source_selection_bus", false)
	if err != nil {
		return protocol.SourceAddressSelection{}, false, fmt.Errorf("m3: new source address selection bus: %w", err)
	}
	var candidate byte
	var available bool
	if hint != nil {
		candidate, available = hint()
	}
	if available {
		log.Printf("source address selection hint=0x%02X (cached from prior admission cycle; warmup validation still required)", candidate)
	}
	selection := engine.StartupSourceSelectionConfigWithHint(candidate, available)
	if lane != nil && lane.listenWarmup > 0 {
		selection.ListenWarmup = lane.listenWarmup
	}
	selector := protocol.NewSourceAddressSelector(bus, selection)
	log.Printf("source address selection warmup begin")
	// The observer runs before the selector budget and the selector clock start.
	rec.warmupStarted()
	warmupCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	result, err := selector.Select(warmupCtx)
	rec.selectorReturned(err, ctx.Err() != nil)
	if err != nil {
		log.Printf("startup source selection degraded reason=source_selection_failed err=%v", err)
		return protocol.SourceAddressSelection{}, false, nil
	}
	return result, true, nil
}

func selectedStartupSource(result protocol.SourceAddressSelection, configured []byte) StartupSourceSelection {
	source, companion := result.Source, result.Companion
	targets := sanitizeStartupProbeTargets(result.Metrics.ObservedProbableTargets, source, companion)
	if len(targets) == 0 {
		targets = []byte{0x08, 0x15, 0x26}
	}
	return StartupSourceSelection{
		Source: source, ScanSource: source, Companion: companion, Method: StartupSourceWarmup,
		ProbeTargets: sanitizeStartupProbeTargets(append(slices.Clone(configured), targets...), source, companion),
	}
}

func startupProbeTargetCapable(address byte) bool {
	return address >= 0x03 && address < 0xFE && address != 0xAA && address != 0xA9 && !protocol.IsInitiatorCapableAddress(address)
}

func sanitizeStartupProbeTargets(candidates []byte, source, companion byte) []byte {
	if len(candidates) == 0 {
		return nil
	}
	targets := make([]byte, 0, len(candidates))
	for _, target := range candidates {
		if target != source && target != companion && startupProbeTargetCapable(target) {
			targets = append(targets, target)
		}
	}
	slices.Sort(targets)
	return slices.Compact(targets)
}
