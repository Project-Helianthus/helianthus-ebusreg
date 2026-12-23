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
		cp.ResourceID = resourceIDPtr(provider.publishedResourcesLocked().Boiler)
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

// boilerForCache is the detached boiler status a cache save persists. The record and its flow lifetime
// are read together under one read lock. A record that carries a flow lifetime was published by an
// admitted owned source, and a later start has no such admission, so its flow value is never persisted,
// even while that admission is still live. Every other field, and a record without a lifetime (untied,
// lent or loaded from a cache), is saved as it is. The operating view is not touched.
func (provider *retainedSemanticState) boilerForCache() *output.BoilerStatus {
	if provider == nil {
		return nil
	}
	provider.mu.RLock()
	defer provider.mu.RUnlock()
	cp := provider.boilerLocked()
	if cp != nil && provider.boilerFlowLife != nil {
		cp.State.FlowTemperatureC = nil
	}
	return cp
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

func (provider *retainedSemanticState) SetBoilerStatus(status *output.BoilerStatus) {
	provider.storeBoilerStatus(status, semanticDataSourceLive, "boiler_live_update", nil)
}

func (provider *retainedSemanticState) SetBoilerStatusFromCache(status *output.BoilerStatus) {
	provider.storeBoilerStatus(status, semanticDataSourceCache, "boiler_cache_update", nil)
}

// detachedBoilerStatus is a copy of status that shares nothing mutable with it.
func detachedBoilerStatus(status *output.BoilerStatus) *output.BoilerStatus {
	cp := *status
	cp.State = cloneBoilerState(cp.State)
	cp.Config = cloneBoilerConfig(cp.Config)
	cp.Diagnostics = cloneBoilerDiagnostics(cp.Diagnostics)
	return &cp
}

// boilerStatusAsPublished is the status every consumer of one store receives: the status itself while
// the lifetime of its flow value lives, otherwise a detached copy without the flow value and with every
// other field kept. The lifetime is read once, at the instant of the store, and the caller's status is
// never changed.
func boilerStatusAsPublished(status *output.BoilerStatus, life func() bool) *output.BoilerStatus {
	if status == nil || status.State.FlowTemperatureC == nil || life == nil || !life() {
		return status
	}
	masked := detachedBoilerStatus(status)
	masked.State.FlowTemperatureC = nil
	return masked
}

// storeBoilerStatus stores a whole boiler status together with the lifetime of its flow value, which the
// caller passes with the status: nothing is staged between calls. It hands the host sink the status as
// published and returns it, so the caller can evaluate the notification at the last point before it
// emits it (see boilerStatusAsPublished) and never presents a flow value whose admission ended in
// between. A store without a lifetime is an ordinary legacy update, has none and keeps nothing of an
// earlier one.
func (provider *retainedSemanticState) storeBoilerStatus(status *output.BoilerStatus, source semanticDataSource, reason string, life func() bool) *output.BoilerStatus {
	if provider == nil {
		return nil
	}
	var transition *phaseTransitionLog
	provider.mu.Lock()
	published := boilerStatusAsPublished(status, life)
	if sink := provider.hostSink.active(); sink != nil {
		if source == semanticDataSourceCache {
			sink.SetBoilerStatusFromCache(published)
		} else {
			sink.SetBoilerStatus(published)
		}
	}
	if status == nil {
		provider.boiler, provider.boilerFlowLife = nil, nil
		provider.mu.Unlock()
		return nil
	}
	provider.boiler, provider.boilerFlowLife = detachedBoilerStatus(status), life
	provider.boilerPublished = true
	if source == semanticDataSourceLive {
		provider.boilerLiveSeen = true
	}
	transition = provider.recordEpochUpdateLocked(source, semanticStreamBoiler, reason)
	provider.mu.Unlock()
	provider.logPhaseTransition(transition)
	return published
}

// withdrawBoilerFlow removes only the flow value and its lifetime from the boiler status that is stored
// now, in one step under the provider lock, with the same sink, phase and epoch semantics as a store of
// that status. Selectors, operations, every other field and the lifetime of nothing else are kept as
// they are, so a catalogue overlay that landed earlier survives and one that lands later merges into the
// withdrawn record. It returns a detached copy of the withdrawn status for the notification, or nil when
// no flow value is stored: nothing is changed and nothing is announced then. It takes no publication
// lock and calls no host function other than the sink under the lock, as the other stores do.
func (provider *retainedSemanticState) withdrawBoilerFlow() *output.BoilerStatus {
	if provider == nil {
		return nil
	}
	var transition *phaseTransitionLog
	provider.mu.Lock()
	if provider.boiler == nil || provider.boiler.State.FlowTemperatureC == nil {
		provider.mu.Unlock()
		return nil
	}
	withdrawn := detachedBoilerStatus(provider.boiler)
	withdrawn.State.FlowTemperatureC = nil
	if sink := provider.hostSink.active(); sink != nil {
		sink.SetBoilerStatus(detachedBoilerStatus(withdrawn))
	}
	provider.boiler, provider.boilerFlowLife = withdrawn, nil
	provider.boilerPublished = true
	provider.boilerLiveSeen = true
	transition = provider.recordEpochUpdateLocked(semanticDataSourceLive, semanticStreamBoiler, "boiler_live_update")
	removed := detachedBoilerStatus(withdrawn)
	provider.mu.Unlock()
	provider.logPhaseTransition(transition)
	return removed
}

// overlayBoilerCatalogue merges the selector and operation catalogue into the status that is stored now.
// The read, the merge and the store are one step under the provider lock, so only these two fields
// change: every other field and the lifetime of the stored flow value stay exactly as they are, and a
// status read earlier can never put a removed flow value back.
// It takes no publication lock, as it also runs inside one. Nothing is stored before a status exists.
func (provider *retainedSemanticState) overlayBoilerCatalogue(selectors []output.BoilerSelectorEvidence, operations []output.RawOperation) {
	if provider == nil {
		return
	}
	var transition *phaseTransitionLog
	provider.mu.Lock()
	if provider.boiler == nil {
		provider.mu.Unlock()
		return
	}
	merged := detachedBoilerStatus(provider.boiler)
	merged.SetSelectors(selectors)
	merged.SetOperations(operations)
	published := boilerStatusAsPublished(merged, provider.boilerFlowLife)
	if sink := provider.hostSink.active(); sink != nil {
		sink.SetBoilerStatus(published)
	}
	provider.boiler = merged
	provider.boilerPublished = true
	transition = provider.recordEpochUpdateLocked(semanticDataSourceLive, semanticStreamBoiler, "boiler_live_update")
	provider.mu.Unlock()
	provider.logPhaseTransition(transition)
}
