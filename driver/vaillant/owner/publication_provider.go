package owner

import (
	"sync"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
)

var (
	semanticStartupPhaseTransitionsTotal = metricMap("semantic_startup_phase_transitions_total")
	semanticStartupCurrentPhase          = metricString("semantic_startup_current_phase")
	semanticCacheEpoch                   = metricInt("semantic_cache_epoch")
	semanticLiveEpoch                    = metricInt("semantic_live_epoch")
)

type semanticStartupPhase string

const (
	semanticStartupPhaseBootInit         semanticStartupPhase = "BOOT_INIT"
	semanticStartupPhaseCacheLoadedStale semanticStartupPhase = "CACHE_LOADED_STALE"
	semanticStartupPhaseLiveWarmup       semanticStartupPhase = "LIVE_WARMUP"
	semanticStartupPhaseLiveReady        semanticStartupPhase = "LIVE_READY"
	semanticStartupPhaseDegraded         semanticStartupPhase = "DEGRADED"
)

// semanticStartupReasonNoSupportedHeatSourcePath is the startup reason set
// while the bus offers no data path the semantic poller supports.
const semanticStartupReasonNoSupportedHeatSourcePath = "no_supported_heat_source_path"

type semanticDataSource uint8

const (
	semanticDataSourceCache semanticDataSource = iota
	semanticDataSourceLive
)

type semanticStreamKind uint8

const (
	semanticStreamZones semanticStreamKind = iota
	semanticStreamDHW
	semanticStreamBoiler
	semanticStreamCircuits
	semanticStreamRadioDevices
	semanticStreamHeatPump
)

type phaseTransitionLog struct {
	previous   semanticStartupPhase
	next       semanticStartupPhase
	reason     string
	cacheEpoch uint64
	liveEpoch  uint64
}

// retainedSemanticState holds the published records of one owner.
type retainedSemanticState struct {
	mu                    sync.RWMutex
	hostSink              *hostSinkDelivery
	zones                 []output.Zone
	dhw                   *output.DhwStatus
	circuits              []output.CircuitStatus
	radio                 []output.RadioDevice
	functionModuleMode    output.FunctionModuleSemanticMode
	functionModuleVerdict output.FunctionModuleInterpretation
	solar                 *output.SolarStatus
	cylinders             []output.CylinderStatus
	energy                *output.EnergyTotals
	boiler                *output.BoilerStatus
	// boilerFlowLife ties the stored boiler flow value to the admission lifetime that published it: once it
	// reports an end, reads no longer present the flow. It is nil for a flow without such a lifetime.
	// Every store carries its own lifetime together with its status; nothing is staged between calls.
	boilerFlowLife              func() bool
	system                      *output.SystemStatus
	schedules                   *output.ScheduleStatus
	adapter                     *output.AdapterHardwareInfo
	vaillantRegulatorCapability output.VaillantRegulatorCapability
	// legacyController holds the replies of a controller without extended registers, and
	// legacyIdentity the device they came from.
	legacyController *output.LegacyPlaneRecord
	legacyIdentity   legacyIdentity
	// publishedResources reads the resources of the last committed thermal
	// publication. It is nil before the first one.
	publishedResources func() heat.PublishedResources

	energyMerge                *energyMergeStore
	catalogues                 *instanceCatalogues
	energyRevision             uint64
	energyClock                func() time.Time
	energyPassiveState         string
	energyPassiveStateProvider func() string

	phase            semanticStartupPhase
	startupReason    string
	startupUpdatedAt time.Time
	cacheEpoch       uint64
	liveEpoch        uint64
	zonePublished    bool
	dhwPublished     bool
	boilerPublished  bool
	circuitPublished bool
	radioPublished   bool
	zoneLiveSeen     bool
	dhwLiveSeen      bool
	boilerLiveSeen   bool
	circuitLiveSeen  bool
	radioLiveSeen    bool
	heatPumpLiveSeen bool
	phaseLogger      func(string, ...any)
}

func newRetainedSemanticState() *retainedSemanticState {
	semanticStartupCurrentPhase.Set(string(semanticStartupPhaseBootInit))
	semanticCacheEpoch.Set(0)
	semanticLiveEpoch.Set(0)

	return &retainedSemanticState{
		phase:                       semanticStartupPhaseBootInit,
		startupUpdatedAt:            time.Now().UTC(),
		functionModuleMode:          output.FunctionModuleSemanticModeAbsent,
		vaillantRegulatorCapability: output.VaillantRegulatorCapabilityUnknown,
		energyMerge:                 newEnergyMergeStore(),
	}
}

func (provider *retainedSemanticState) StartupPhase() semanticStartupPhase {
	if provider == nil {
		return semanticStartupPhaseBootInit
	}
	provider.mu.RLock()
	defer provider.mu.RUnlock()
	return provider.phase
}

// StartupReason returns the reason shown next to the startup phase, or "" when
// none applies.
func (provider *retainedSemanticState) StartupReason() string {
	if provider == nil {
		return ""
	}
	provider.mu.RLock()
	defer provider.mu.RUnlock()
	return provider.startupReason
}

// SetNoSupportedHeatSourcePath sets or clears the startup reason
// semanticStartupReasonNoSupportedHeatSourcePath and reports whether it
// changed. It changes neither the phase nor the epochs.
func (provider *retainedSemanticState) SetNoSupportedHeatSourcePath(active bool) bool {
	if provider == nil {
		return false
	}
	next := ""
	if active {
		next = semanticStartupReasonNoSupportedHeatSourcePath
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if sink := provider.hostSink.active(); sink != nil {
		sink.SetNoSupportedHeatSourcePath(active)
	}
	if provider.startupReason == next {
		return false
	}
	provider.startupReason = next
	provider.touchStartupUpdatedAtLocked()
	return true
}

func (provider *retainedSemanticState) StartupEpochs() (cacheEpoch uint64, liveEpoch uint64) {
	if provider == nil {
		return 0, 0
	}
	provider.mu.RLock()
	defer provider.mu.RUnlock()
	return provider.cacheEpoch, provider.liveEpoch
}

func (provider *retainedSemanticState) StartupUpdatedAt() time.Time {
	if provider == nil {
		return time.Time{}
	}
	provider.mu.RLock()
	defer provider.mu.RUnlock()
	return provider.startupUpdatedAt
}

func (provider *retainedSemanticState) Zones() []output.Zone {
	if provider == nil {
		return nil
	}
	provider.mu.RLock()
	defer provider.mu.RUnlock()
	if len(provider.zones) == 0 {
		if provider.zonePublished {
			return []output.Zone{}
		}
		return nil
	}
	published := provider.publishedResourcesLocked()
	zones := make([]output.Zone, len(provider.zones))
	for i, z := range provider.zones {
		zones[i] = cloneZone(z)
		zones[i].ResourceID = zoneResourceID(published.Zones, z.ID)
	}
	return zones
}

func (provider *retainedSemanticState) DHW() *output.DhwStatus {
	if provider == nil {
		return nil
	}
	provider.mu.RLock()
	defer provider.mu.RUnlock()
	if provider.dhw == nil {
		return nil
	}
	cp := cloneDhwStatus(provider.dhw)
	cp.ResourceID = resourceIDPtr(provider.publishedResourcesLocked().HotWater)
	return cp
}

func (provider *retainedSemanticState) Circuits() []output.CircuitStatus {
	if provider == nil {
		return nil
	}
	provider.mu.RLock()
	defer provider.mu.RUnlock()
	if len(provider.circuits) == 0 {
		if provider.circuitPublished {
			return []output.CircuitStatus{}
		}
		return nil
	}
	published := provider.publishedResourcesLocked()
	out := make([]output.CircuitStatus, len(provider.circuits))
	for i, status := range provider.circuits {
		out[i] = cloneCircuitStatus(status)
		out[i].ResourceID = instanceResourceID(published.Circuits, status.Index)
	}
	return out
}

func (provider *retainedSemanticState) RadioDevices() []output.RadioDevice {
	if provider == nil {
		return nil
	}
	provider.mu.RLock()
	defer provider.mu.RUnlock()
	if provider.radio == nil {
		return nil
	}
	out := make([]output.RadioDevice, len(provider.radio))
	for i, device := range provider.radio {
		out[i] = cloneRadioDevice(device)
	}
	return out
}

func (provider *retainedSemanticState) FunctionModuleSemanticMode() output.FunctionModuleSemanticMode {
	if provider == nil {
		return output.FunctionModuleSemanticModeAbsent
	}
	provider.mu.RLock()
	defer provider.mu.RUnlock()
	if provider.functionModuleMode == "" {
		return output.FunctionModuleSemanticModeAbsent
	}
	return provider.functionModuleMode
}

func (provider *retainedSemanticState) FunctionModuleInterpretation() output.FunctionModuleInterpretation {
	if provider == nil {
		return output.FunctionModuleInterpretation{}
	}
	provider.mu.RLock()
	defer provider.mu.RUnlock()
	return provider.functionModuleVerdict
}

func (provider *retainedSemanticState) VaillantRegulatorCapability() output.VaillantRegulatorCapability {
	if provider == nil {
		return output.VaillantRegulatorCapabilityUnknown
	}
	provider.mu.RLock()
	defer provider.mu.RUnlock()
	return output.NormalizeVaillantRegulatorCapability(provider.vaillantRegulatorCapability)
}

func (provider *retainedSemanticState) SetVaillantRegulatorCapability(capability output.VaillantRegulatorCapability) {
	if provider == nil {
		return
	}
	provider.mu.Lock()
	if sink := provider.hostSink.active(); sink != nil {
		sink.SetVaillantRegulatorCapability(capability)
	}
	provider.vaillantRegulatorCapability = output.NormalizeVaillantRegulatorCapability(capability)
	provider.mu.Unlock()
}

func (provider *retainedSemanticState) Solar() *output.SolarStatus {
	if provider == nil {
		return nil
	}
	provider.mu.RLock()
	defer provider.mu.RUnlock()
	return cloneSolarStatus(provider.solar)
}

func (provider *retainedSemanticState) Cylinders() []output.CylinderStatus {
	if provider == nil {
		return nil
	}
	provider.mu.RLock()
	defer provider.mu.RUnlock()
	if provider.cylinders == nil {
		return nil
	}
	published := provider.publishedResourcesLocked()
	cylinders := cloneCylinderStatuses(provider.cylinders)
	for i := range cylinders {
		cylinders[i].ResourceID = instanceResourceID(published.Cylinders, cylinders[i].Index)
	}
	return cylinders
}

func (provider *retainedSemanticState) SetFunctionModuleInterpretation(verdict output.FunctionModuleInterpretation) {
	provider.setFunctionModuleInterpretationWithSource(verdict, semanticDataSourceLive)
}

func (provider *retainedSemanticState) SetFunctionModuleInterpretationFromCache(verdict output.FunctionModuleInterpretation) {
	provider.setFunctionModuleInterpretationWithSource(verdict, semanticDataSourceCache)
}

func (provider *retainedSemanticState) setFunctionModuleInterpretationWithSource(verdict output.FunctionModuleInterpretation, source semanticDataSource) {
	if provider == nil {
		return
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if sink := provider.hostSink.active(); sink != nil {
		if source == semanticDataSourceCache {
			sink.SetFunctionModuleInterpretationFromCache(verdict)
		} else {
			sink.SetFunctionModuleInterpretation(verdict)
		}
	}
	if err := verdict.Validate(); err != nil {
		return
	}
	provider.functionModuleMode = verdict.Mode
	provider.functionModuleVerdict = verdict
}

func (provider *retainedSemanticState) SetSolar(status *output.SolarStatus) {
	provider.setSolarWithSource(status, semanticDataSourceLive)
}

func (provider *retainedSemanticState) SetSolarFromCache(status *output.SolarStatus) {
	provider.setSolarWithSource(status, semanticDataSourceCache)
}

func (provider *retainedSemanticState) setSolarWithSource(status *output.SolarStatus, source semanticDataSource) {
	if provider == nil {
		return
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if sink := provider.hostSink.active(); sink != nil {
		if source == semanticDataSourceCache {
			sink.SetSolarFromCache(status)
		} else {
			sink.SetSolar(status)
		}
	}
	provider.solar = cloneSolarStatus(status)
}

func (provider *retainedSemanticState) SetCylinders(cylinders []output.CylinderStatus) {
	provider.setCylindersWithSource(cylinders, semanticDataSourceLive)
}

func (provider *retainedSemanticState) SetCylindersFromCache(cylinders []output.CylinderStatus) {
	provider.setCylindersWithSource(cylinders, semanticDataSourceCache)
}

func (provider *retainedSemanticState) setCylindersWithSource(cylinders []output.CylinderStatus, source semanticDataSource) {
	if provider == nil {
		return
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if sink := provider.hostSink.active(); sink != nil {
		if source == semanticDataSourceCache {
			sink.SetCylindersFromCache(cylinders)
		} else {
			sink.SetCylinders(cylinders)
		}
	}
	if cylinders == nil {
		provider.cylinders = nil
		return
	}
	provider.cylinders = cloneCylinderStatuses(cylinders)
}
