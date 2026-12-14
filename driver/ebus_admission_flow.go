package driver

import (
	"context"
	"errors"
	"fmt"
	"log"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// AttachAdmissionTransition registers the instance's transition hook before Start.
// The hook must return before Stop can join an admission follow-up.
func (f *Factory) AttachAdmissionTransition(key semdriver.InstanceKey, hook func(state string, source, companion byte, reason string)) error {
	if hook == nil {
		return fmt.Errorf("nil admission transition hook for instance %q", key)
	}
	return f.attachStartupSourceHooks(key, startupSourceHooks{transition: hook})
}

func (i *instance) sourceSelectionEngineConfig(cfg owner.Config, substrate owner.Substrate) engine.Config {
	passive := startupSourceEngineConfig(cfg, substrate)
	if !i.factory.ownedTransport && cfg.TransportConfig.Protocol == "" && cfg.TransportConfig.Address == "" {
		passive.TransportConfig.Protocol = ""
	}
	return passive
}

func (i *instance) selectInstanceStartupSource(ctx context.Context, cfg owner.Config, passive engine.Config, lane *passiveLane, hooks startupSourceHooks, scan discoveryScanOptions) (StartupSourceSelection, func(), error) {
	options := i.startupSource
	// A stepped caller supplies the source when it takes control of the scan.
	if i.stepped.enabled && !scan.explicit && !options.auto && options.override == nil && cfg.ScanSource != 0 {
		options.override = &cfg.ScanSource
	}
	rec := hooks.selection.begin(i.factory.startupClock)
	defer rec.close()
	decision, err := selectStartupSource(ctx, cfg, options, passive, lane, hooks.hint, rec)
	if err != nil {
		return decision, i.startupUnits.fail(sourceAdmissionUnit, err), err
	}
	// The context is read before the observer runs, so a callback cannot change the completed selection
	// result. Start checks its own context again at the handoff to startup, after the observer returned.
	ctxErr := ctx.Err()
	finishStartupSelection(rec, decision)
	if ctxErr != nil {
		return decision, nil, ctxErr
	}
	return decision, nil, nil
}

// selectStartupSourceForHandoff runs the startup selection and then checks the caller's start context
// once more, after the observer was delivered and before startup registers or admits anything. A
// caller that stopped, by cancellation or by deadline, gets its context error; the delivered selection
// result is not revised and a later cancellation does not affect a start that returned.
func (i *instance) selectStartupSourceForHandoff(ctx context.Context, cfg owner.Config, passive engine.Config, lane *passiveLane, hooks startupSourceHooks, scan discoveryScanOptions) (StartupSourceSelection, func(), error) {
	decision, report, err := i.selectInstanceStartupSource(ctx, cfg, passive, lane, hooks, scan)
	if err != nil {
		return decision, report, err
	}
	if err = ctx.Err(); err != nil {
		return decision, nil, err
	}
	// The no-candidate failure is booked only here, once the handoff is final, so a cancelled
	// handoff neither reports nor stores a failure that Start would discard.
	if !admissionReleasesBarrier(passive, decision) {
		report = i.startupUnits.fail(sourceAdmissionUnit, errors.New("startup source selection produced no candidate"))
	}
	return decision, report, nil
}

func (i *instance) prepareStartupAdmission(acquired *owner.Acquisition, hooks startupSourceHooks, decision StartupSourceSelection) (<-chan struct{}, func()) {
	i.awaitAdmission = decision.Method != ""
	switch decision.Method {
	case StartupSourceWarmup:
		transition := i.retainAdmissionTransition(acquired, "pending", decision, "active_probe_pending")
		barrier := make(chan struct{})
		return barrier, func() {
			hooks.reportAdmission(transition, decision.Method)
			i.startAdmissionFollowUp(decision, barrier)
		}
	case "":
		transition := i.retainAdmissionTransition(acquired, "degraded", decision, "source_selection_failed")
		return nil, func() { hooks.reportAdmission(transition, decision.Method) }
	default:
		acquired.Admit(decision.Source, decision.Companion)
		transition := i.retainAdmissionTransition(acquired, "active", decision, string(decision.Method))
		return nil, func() { hooks.reportAdmission(transition, decision.Method) }
	}
}

func (i *instance) startSelectedScan(ctx context.Context, cfg owner.Config, options discoveryScanOptions, substrate owner.Substrate, decision StartupSourceSelection) (StartupScanSignals, func()) {
	original := i.startupSource
	cfg.ScanSource, cfg.StartupCompanionTarget = decision.ScanSource, decision.Companion
	i.startupSource.probeTargets = decision.ProbeTargets
	if decision.Method == StartupSourceWarmup {
		i.startupSource.auto = false
	}
	defer func() { i.startupSource = original }()
	return i.startScan(ctx, cfg, options, substrate)
}

func (i *instance) startAdmissionFollowUp(decision StartupSourceSelection, barrier chan<- struct{}) {
	i.mu.Lock()
	if i.cancel == nil {
		i.mu.Unlock()
		return
	}
	ctx, signals := i.runCtx, i.scanSignals
	done := make(chan struct{})
	i.admissionDone = done
	i.mu.Unlock()
	go func() {
		defer close(done)
		defer close(barrier)
		select {
		case <-ctx.Done():
		case <-signals.ActiveProbePassed:
			i.resolveStartupAdmission(decision, true)
		case <-signals.AdmissionFailed:
			i.resolveStartupAdmission(decision, false)
		}
	}()
}

// resolveStartupAdmission completes the pending startup admission once its active probe finished. It
// runs under the admission serialization of Factory.Admit and Factory.Withdraw (admitMu before mu), and
// reads the pending state again once serialized: an explicit admission that completed first left the
// state active, and a probe that arrives late then touches neither the generation that admission bound
// nor its notification. Both locks are released before any failure report or hook runs; the fence does
// not take admitMu.
func (i *instance) resolveStartupAdmission(decision StartupSourceSelection, passed bool) {
	i.admitMu.Lock()
	i.mu.Lock()
	if i.cancel == nil || i.admissionState != "pending" {
		i.mu.Unlock()
		i.admitMu.Unlock()
		return
	}
	hooks := i.sourceHooks
	if passed {
		i.acquired.Admit(decision.Source, decision.Companion)
		transition := i.retainAdmissionTransition(i.acquired, "active", decision, "active_probe_passed")
		i.mu.Unlock()
		i.admitMu.Unlock()
		hooks.reportAdmission(transition, decision.Method)
		return
	}
	// The state leaves pending under the instance lock; the withdrawal, which calls the host's hub, runs
	// outside it and under the admission lock alone, as Factory.Withdraw does, so a fence never waits for it.
	acquired := i.acquired
	transition := i.retainAdmissionTransition(acquired, "degraded", decision, "active_probe_failed")
	reportFailure := i.startupUnits.fail(sourceAdmissionUnit, errors.New("startup source admission active probe failed"))
	i.mu.Unlock()
	err := acquired.WithdrawAdmission()
	i.admitMu.Unlock()
	if reportFailure != nil {
		reportFailure()
	}
	if err != nil {
		log.Printf("startup source admission withdrawal: %v", err)
	}
	hooks.reportAdmission(transition, decision.Method)
}

type busAdmissionTransition struct {
	state, reason     string
	source, companion byte
	generation        context.Context
}

func (i *instance) retainAdmissionTransition(acquired *owner.Acquisition, state string, decision StartupSourceSelection, reason string) busAdmissionTransition {
	transition := busAdmissionTransition{state: state, reason: reason, source: decision.Source, companion: decision.Companion}
	if state == "active" {
		transition.generation, _ = acquired.AdmissionContext(context.Background())
	}
	i.admissionState = state
	i.busAdmission = transition
	return transition
}

func (i *instance) busAdmissionSnapshot() busAdmissionTransition {
	i.mu.Lock()
	defer i.mu.Unlock()
	transition := i.busAdmission
	if i.cancel == nil || i.admissionState != transition.state {
		return busAdmissionTransition{}
	}
	if transition.state == "active" && (transition.generation == nil || transition.generation.Err() != nil) {
		return busAdmissionTransition{}
	}
	return transition
}

func (hooks startupSourceHooks) reportAdmission(transition busAdmissionTransition, method StartupSourceMethod) {
	if hooks.transition != nil {
		hooks.transition(transition.state, transition.source, transition.companion, transition.reason)
	}
	if transition.state == "active" && hooks.admitted != nil {
		hooks.admitted(transition.source, transition.companion, string(method))
	}
}

func admissionReleasesBarrier(cfg engine.Config, decision StartupSourceSelection) bool {
	path, _ := engine.ResolveSourceSelectionPath(cfg.TransportConfig.Protocol)
	return path != engine.TransportSourceSelectionCapable || decision.Method != ""
}
