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
	if ctx == nil {
		ctx = context.Background()
	}
	if name == "drain_tasks" {
		return a.drainSteppedTasks(ctx)
	}
	// The idle pass takes the poll lock for each read, as under the scheduler.
	if name == "idle" {
		a.poller.runIdle(ctx)
		// A stepped host has no refrigerant task: its idle step reads the
		// refrigerant registers when their cycle is due.
		unlock, ok := a.poller.LockPollResumed(ctx)
		if !ok {
			return ctx.Err()
		}
		defer unlock()
		a.poller.refreshDueRefrigerant(ctx)
		return ctx.Err()
	}
	refresh, err := a.refreshStep(name)
	if err != nil {
		return err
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
	case "current_error":
		return p.refreshCurrentError, nil
	case "radio_devices":
		return p.refreshRadioDevices, nil
	case "function_module":
		return p.refreshFunctionModuleSemantic, nil
	case "legacy_controller":
		return p.refreshLegacyController, nil
	default:
		return nil, fmt.Errorf("unknown Vaillant refresh step %q", name)
	}
}

func (a *Acquisition) drainSteppedTasks(ctx context.Context) error {
	queue := a.poller.tasks
	for !queue.idleAvailable(ctx) {
		if err := ctx.Err(); err != nil {
			return err
		}
		task := queue.nextTask(ctx)
		if task == nil {
			return errors.New("stepped task queue stopped")
		}
		task.run(ctx)
		queue.taskDone(task)
	}
	return nil
}

func (state *retainedSemanticState) SteppedPublicViews() (map[string]any, map[string]any) {
	zones, dhw, circuits := state.Zones(), state.DHW(), state.Circuits()
	boiler, system, radio := state.BoilerStatus(), state.System(), state.RadioDevices()
	solar, cylinders, energy := state.Solar(), state.Cylinders(), state.EnergyTotals()
	schedules, interpretation := state.Schedules(), state.FunctionModuleInterpretation()
	mode, adapter := state.FunctionModuleSemanticMode(), state.AdapterHardwareInfo()
	cacheEpoch, liveEpoch := state.StartupEpochs()
	registry, err := state.SemanticRegistryState()
	var registryError any
	if err != nil {
		registryError = err.Error()
	}
	return map[string]any{
			"Zones": zones, "DHW": dhw, "Circuits": circuits, "BoilerStatus": boiler,
			"System": system, "RadioDevices": radio, "Solar": solar, "Cylinders": cylinders,
			"EnergyTotals": energy, "Schedules": schedules, "FM5Interpretation": interpretation,
			"FM5SemanticMode": mode, "AdapterHardwareInfo": adapter,
			"VaillantRegulatorCapability": state.VaillantRegulatorCapability(),
			"StartupPhase":                state.StartupPhase(),
			"StartupEpochs":               map[string]any{"CacheEpoch": cacheEpoch, "LiveEpoch": liveEpoch},
			"SemanticRegistryState":       map[string]any{"Snapshot": registry, "Error": registryError},
		}, map[string]any{
			"Zones": output.MCPZonesFromGraphQL(zones), "DHW": output.MCPDHWFromGraphQL(dhw),
			"Circuits": output.MCPCircuitsFromGraphQL(circuits), "BoilerStatus": output.MCPBoilerStatusFromGraphQL(boiler),
			"System": output.MCPSystemFromGraphQL(system), "RadioDevices": output.MCPRadioDevicesFromGraphQL(radio),
			"Solar": output.MCPSolarFromGraphQL(solar), "Cylinders": output.MCPCylindersFromGraphQL(cylinders),
			"EnergyTotals": output.MCPEnergyTotalsFromGraphQL(energy), "Schedules": output.MCPSchedulesFromGraphQL(schedules),
			"FM5Interpretation":       output.MCPFunctionModuleInterpretationFromGraphQL(interpretation),
			"FM5SemanticMode":         output.MCPFunctionModuleSemanticModeFromGraphQL(mode),
			"AdapterHardwareInfo":     output.MCPAdapterHardwareInfoFromGraphQL(adapter),
			"M8SemanticRegistryState": map[string]any{"State": registry, "Error": registryError},
		}
}
