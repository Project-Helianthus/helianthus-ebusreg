package owner

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
)

type steppedPassObserver interface {
	ObservePublication(kind string, payload any)
	output.SemanticCachePersister
}

// PrepareSteppedPass binds the installation, clock and pause before any refresh runs.
func (a *Acquisition) PrepareSteppedPass(ctx context.Context, now func() time.Time, pause func(context.Context, time.Duration) bool) {
	p := a.poller
	p.setInstallationContext(ctx)
	p.pauseFn = pause
	if now == nil {
		return
	}
	p.nowFn = now
	p.tasks.now = now
	p.scheduler.SetClock(now)
	p.shadow = newPollShadowCache(p.shadow.FeatureFlags(), now)
	p.scheduler.SetShadowCache(p.shadow)
	publicationOwner(p).state.SetEnergyClock(now)
}

// CacheHydrationFromSnapshot converts a cache snapshot to the acquisition's retained values.
func CacheHydrationFromSnapshot(snapshot output.SemanticCacheSnapshot) VaillantCacheHydration {
	return cacheHydrationFromSnapshot(snapshot)
}

// HydrateFromCache seeds the poller's retained snapshots before the first refresh.
func (a *Acquisition) HydrateFromCache(hydration VaillantCacheHydration) {
	a.poller.HydrateFromCache(hydration)
}

// RunRefreshStep runs one named refresh under the poll lock and waits for it to finish.
func (a *Acquisition) RunRefreshStep(ctx context.Context, name string) error {
	refresh, err := a.refreshStep(name)
	if err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	unlock, ok := a.poller.LockPollResumed(ctx)
	if !ok {
		return ctx.Err()
	}
	defer unlock()
	refresh(ctx)
	return nil
}

func (a *Acquisition) refreshStep(name string) (func(context.Context), error) {
	p := a.poller
	if p == nil {
		return nil, errors.New("no Vaillant poller")
	}
	switch name {
	case "regulator_capability":
		return p.refreshRegulatorCapability, nil
	case "discovery":
		return p.refreshDiscovery, nil
	case "state":
		return p.refreshState, nil
	case "config":
		return p.refreshConfig, nil
	case "circuits":
		return p.refreshCircuits, nil
	case "system":
		return p.refreshSystem, nil
	case "energy":
		return p.refreshEnergy, nil
	case "schedules":
		return p.refreshSchedules, nil
	case "boiler_fast":
		return p.boilerStatusTierTask(boilerStatusTierFast), nil
	case "boiler_medium":
		return p.boilerStatusTierTask(boilerStatusTierMedium), nil
	case "boiler_slow":
		return p.boilerStatusTierTask(boilerStatusTierSlow), nil
	case "radio_devices":
		return p.refreshRadioDevices, nil
	case "function_module":
		return p.refreshFunctionModuleSemantic, nil
	default:
		return nil, fmt.Errorf("unknown Vaillant refresh step %q", name)
	}
}
