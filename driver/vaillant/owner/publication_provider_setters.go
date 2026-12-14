package owner

import (
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
)

func (provider *retainedSemanticState) SetZones(zones []output.Zone) {
	provider.setZonesWithSource(zones, semanticDataSourceLive, "zones_live_update")
}

func (provider *retainedSemanticState) SetZonesFromCache(zones []output.Zone) {
	provider.setZonesWithSource(zones, semanticDataSourceCache, "zones_cache_update")
}

func (provider *retainedSemanticState) setZonesWithSource(zones []output.Zone, source semanticDataSource, reason string) {
	if provider == nil {
		return
	}
	receivedZones := zones != nil
	zonesCopy := make([]output.Zone, len(zones))
	for i, z := range zones {
		zonesCopy[i] = cloneZone(z)
	}
	published := receivedZones && (source == semanticDataSourceLive || len(zonesCopy) > 0)
	var transition *phaseTransitionLog
	provider.mu.Lock()
	if sink := provider.hostSink.active(); sink != nil {
		if source == semanticDataSourceCache {
			sink.SetZonesFromCache(zones)
		} else {
			sink.SetZones(zones)
		}
	}
	provider.zones = zonesCopy
	if published {
		provider.zonePublished = true
	}
	if published {
		if source == semanticDataSourceLive {
			provider.zoneLiveSeen = true
		}
		transition = provider.recordEpochUpdateLocked(source, semanticStreamZones, reason)
	}
	provider.mu.Unlock()
	provider.logPhaseTransition(transition)
}

func (provider *retainedSemanticState) SetDHW(status *output.DhwStatus) {
	provider.setDHWWithSource(status, semanticDataSourceLive, "dhw_live_update")
}

func (provider *retainedSemanticState) SetDHWFromCache(status *output.DhwStatus) {
	provider.setDHWWithSource(status, semanticDataSourceCache, "dhw_cache_update")
}

func (provider *retainedSemanticState) setDHWWithSource(status *output.DhwStatus, source semanticDataSource, reason string) {
	if provider == nil {
		return
	}
	var transition *phaseTransitionLog
	provider.mu.Lock()
	if sink := provider.hostSink.active(); sink != nil {
		if source == semanticDataSourceCache {
			sink.SetDHWFromCache(status)
		} else {
			sink.SetDHW(status)
		}
	}
	if status == nil {
		provider.dhw = nil
		provider.mu.Unlock()
		return
	}
	cp := cloneDhwStatus(status)
	provider.dhw = cp
	provider.dhwPublished = true
	if source == semanticDataSourceLive {
		provider.dhwLiveSeen = true
	}
	transition = provider.recordEpochUpdateLocked(source, semanticStreamDHW, reason)
	provider.mu.Unlock()
	provider.logPhaseTransition(transition)
}

func (provider *retainedSemanticState) SetCircuits(circuits []output.CircuitStatus) {
	provider.setCircuitsWithSource(circuits, semanticDataSourceLive, "circuits_live_update")
}

func (provider *retainedSemanticState) SetCircuitsFromCache(circuits []output.CircuitStatus) {
	provider.setCircuitsWithSource(circuits, semanticDataSourceCache, "circuits_cache_update")
}

func (provider *retainedSemanticState) setCircuitsWithSource(circuits []output.CircuitStatus, source semanticDataSource, reason string) {
	if provider == nil {
		return
	}

	receivedCircuits := circuits != nil
	circuitsCopy := make([]output.CircuitStatus, len(circuits))
	for i, status := range circuits {
		circuitsCopy[i] = cloneCircuitStatus(status)
	}
	published := receivedCircuits && (source == semanticDataSourceLive || len(circuitsCopy) > 0)

	var transition *phaseTransitionLog
	provider.mu.Lock()
	if sink := provider.hostSink.active(); sink != nil {
		if source == semanticDataSourceCache {
			sink.SetCircuitsFromCache(circuits)
		} else {
			sink.SetCircuits(circuits)
		}
	}
	if output.CircuitsEqual(provider.circuits, circuitsCopy) && (!published || provider.circuitPublished) {
		if source == semanticDataSourceLive && published {
			provider.circuitLiveSeen = true
		}
		provider.mu.Unlock()
		return
	}
	provider.circuits = circuitsCopy
	if published {
		provider.circuitPublished = true
		if source == semanticDataSourceLive {
			provider.circuitLiveSeen = true
		}
		transition = provider.recordEpochUpdateLocked(source, semanticStreamCircuits, reason)
	}
	provider.mu.Unlock()
	provider.logPhaseTransition(transition)
}

func (provider *retainedSemanticState) SetRadioDevices(devices []output.RadioDevice) {
	provider.setRadioDevicesWithSource(devices, semanticDataSourceLive, "radio_devices_live_update")
}

func (provider *retainedSemanticState) SetRadioDevicesFromCache(devices []output.RadioDevice) {
	provider.setRadioDevicesWithSource(devices, semanticDataSourceCache, "radio_devices_cache_update")
}

func (provider *retainedSemanticState) setRadioDevicesWithSource(devices []output.RadioDevice, source semanticDataSource, reason string) {
	if provider == nil {
		return
	}

	var devicesCopy []output.RadioDevice
	if devices != nil {
		devicesCopy = make([]output.RadioDevice, len(devices))
		for i, device := range devices {
			devicesCopy[i] = cloneRadioDevice(device)
		}
	}

	var transition *phaseTransitionLog
	provider.mu.Lock()
	if sink := provider.hostSink.active(); sink != nil {
		if source == semanticDataSourceCache {
			sink.SetRadioDevicesFromCache(devices)
		} else {
			sink.SetRadioDevices(devices)
		}
	}
	samePublishedShape := (provider.radio == nil) == (devicesCopy == nil)
	if samePublishedShape && output.RadioDevicesEqual(provider.radio, devicesCopy) {
		if source == semanticDataSourceLive && len(devicesCopy) > 0 {
			provider.radioLiveSeen = true
		}
		provider.mu.Unlock()
		return
	}
	provider.radio = devicesCopy
	if len(devicesCopy) > 0 {
		provider.radioPublished = true
		if source == semanticDataSourceLive {
			provider.radioLiveSeen = true
		}
		transition = provider.recordEpochUpdateLocked(source, semanticStreamRadioDevices, reason)
	} else if source == semanticDataSourceLive {
		provider.radioLiveSeen = true
	}
	provider.mu.Unlock()
	provider.logPhaseTransition(transition)
}

func (provider *retainedSemanticState) BoilerStatus() *output.BoilerStatus {
	if provider == nil {
		return nil
	}
	provider.mu.RLock()
	defer provider.mu.RUnlock()
	cp := provider.boilerLocked()
	if cp != nil {
		provider.maskEndedBoilerFlowLocked(&cp.State)
	}
	return cp
}

// boilerStatusStored is the stored boiler status exactly as published, whatever the lifetime of its flow
// value. Publication bookkeeping uses it, never a reader.
func (provider *retainedSemanticState) boilerStatusStored() *output.BoilerStatus {
	if provider == nil {
		return nil
	}
	provider.mu.RLock()
	defer provider.mu.RUnlock()
	return provider.boilerLocked()
}

func (provider *retainedSemanticState) boilerLocked() *output.BoilerStatus {
	if provider.boiler == nil {
		return nil
	}
	cp := *provider.boiler
	cp.State = cloneBoilerState(cp.State)
	cp.Config = cloneBoilerConfig(cp.Config)
	cp.Diagnostics = cloneBoilerDiagnostics(cp.Diagnostics)
	return &cp
}

// maskEndedBoilerFlowLocked drops the flow value of a state whose admission lifetime ended. It reads the
// lifetime only and takes no lock, so it holds in the instant the admission is canceled, before any cleanup.
func (provider *retainedSemanticState) maskEndedBoilerFlowLocked(state *output.BoilerState) {
	if life := provider.boilerFlowLife; life != nil && life() {
		state.FlowTemperatureC = nil
	}
}

// stageBoilerFlowLife names the admission lifetime of the flow value of the next stored boiler status.
func (provider *retainedSemanticState) stageBoilerFlowLife(ended func() bool) {
	if provider == nil {
		return
	}
	provider.mu.Lock()
	provider.stagedFlowLife = ended
	provider.mu.Unlock()
}

func (provider *retainedSemanticState) SetBoilerStatus(status *output.BoilerStatus) {
	provider.setBoilerStatusWithSource(status, semanticDataSourceLive, "boiler_live_update")
}

func (provider *retainedSemanticState) SetBoilerStatusFromCache(status *output.BoilerStatus) {
	provider.setBoilerStatusWithSource(status, semanticDataSourceCache, "boiler_cache_update")
}

func (provider *retainedSemanticState) setBoilerStatusWithSource(status *output.BoilerStatus, source semanticDataSource, reason string) {
	if provider == nil {
		return
	}
	var transition *phaseTransitionLog
	provider.mu.Lock()
	life := provider.stagedFlowLife
	provider.stagedFlowLife = nil
	if sink := provider.hostSink.active(); sink != nil {
		if source == semanticDataSourceCache {
			sink.SetBoilerStatusFromCache(status)
		} else {
			sink.SetBoilerStatus(status)
		}
	}
	if status == nil {
		provider.boiler, provider.boilerFlowLife = nil, nil
		provider.mu.Unlock()
		return
	}
	cp := *status
	cp.State = cloneBoilerState(cp.State)
	cp.Config = cloneBoilerConfig(cp.Config)
	cp.Diagnostics = cloneBoilerDiagnostics(cp.Diagnostics)
	if life == nil && provider.boiler != nil && cp.State.FlowTemperatureC != nil && provider.boiler.State.FlowTemperatureC != nil &&
		*cp.State.FlowTemperatureC == *provider.boiler.State.FlowTemperatureC {
		// A re-store of the very flow value already held, such as the catalogue overlay of a read
		// status, is still that value and keeps its lifetime.
		life = provider.boilerFlowLife
	}
	provider.boiler, provider.boilerFlowLife = &cp, life
	provider.boilerPublished = true
	if source == semanticDataSourceLive {
		provider.boilerLiveSeen = true
	}
	transition = provider.recordEpochUpdateLocked(source, semanticStreamBoiler, reason)
	provider.mu.Unlock()
	provider.logPhaseTransition(transition)
}
