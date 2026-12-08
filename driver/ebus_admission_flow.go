package driver

import (
	"context"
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

func (i *instance) selectInstanceStartupSource(ctx context.Context, cfg owner.Config, passive engine.Config, lane *passiveLane, hooks startupSourceHooks, scan discoveryScanOptions) (StartupSourceSelection, error) {
	options := i.startupSource
	// A stepped caller supplies the source when it takes control of the scan.
	if i.stepped.enabled && !scan.explicit && !options.auto && options.override == nil && cfg.ScanSource != 0 {
		options.override = &cfg.ScanSource
	}
	decision, err := selectStartupSource(ctx, cfg, options, passive, lane, hooks.hint)
	if err != nil {
		return decision, err
	}
	return decision, ctx.Err()
}

func (i *instance) prepareStartupAdmission(acquired *owner.Acquisition, hooks startupSourceHooks, decision StartupSourceSelection) func() {
	i.awaitAdmission = decision.Method != ""
	switch decision.Method {
	case StartupSourceWarmup:
		i.admissionState = "pending"
		barrier := make(chan struct{})
		acquired.SetStartupScanBarrier(barrier)
		return func() {
			hooks.reportAdmission("pending", decision, "active_probe_pending")
			i.startAdmissionFollowUp(decision, barrier)
		}
	case "":
		i.admissionState = "degraded"
		return func() { hooks.reportAdmission("degraded", decision, "source_selection_failed") }
	default:
		acquired.Admit(decision.Source, decision.Companion)
		i.admissionState = "active"
		return func() { hooks.reportAdmission("active", decision, string(decision.Method)) }
	}
}

func (i *instance) startSelectedScan(ctx context.Context, cfg owner.Config, options discoveryScanOptions, substrate owner.Substrate, decision StartupSourceSelection) StartupScanSignals {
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

func (i *instance) resolveStartupAdmission(decision StartupSourceSelection, passed bool) {
	i.mu.Lock()
	if i.cancel == nil || i.admissionState != "pending" {
		i.mu.Unlock()
		return
	}
	hooks := i.sourceHooks
	if passed {
		i.acquired.Admit(decision.Source, decision.Companion)
		i.admissionState = "active"
		i.mu.Unlock()
		hooks.reportAdmission("active", decision, "active_probe_passed")
		return
	}
	err := i.acquired.WithdrawAdmission()
	i.admissionState = "degraded"
	i.mu.Unlock()
	if err != nil {
		log.Printf("startup source admission withdrawal: %v", err)
	}
	hooks.reportAdmission("degraded", decision, "active_probe_failed")
}

func (hooks startupSourceHooks) reportAdmission(state string, decision StartupSourceSelection, reason string) {
	if hooks.transition != nil {
		hooks.transition(state, decision.Source, decision.Companion, reason)
	}
	if state == "active" && hooks.admitted != nil {
		hooks.admitted(decision.Source, decision.Companion, string(decision.Method))
	}
}

func admissionReleasesBarrier(cfg engine.Config, decision StartupSourceSelection) bool {
	path, _ := engine.ResolveSourceSelectionPath(cfg.TransportConfig.Protocol)
	return path != engine.TransportSourceSelectionCapable || decision.Method != ""
}
