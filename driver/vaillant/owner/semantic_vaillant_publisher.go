package owner

import (
	"log"
	"sync"

	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/productids"
)

// vaillantSemanticPublisher is the publication owner as the acquisition
// owner reaches it. Every method speaks native values: views, detached
// snapshots, the controller capability, native schedule programs and the
// native adapter info go in; readiness of the published planes comes back as
// counts and flags. The acquisition owner never holds a published value, a
// provider or a hub, and the publication owner holds no bus access.
type vaillantSemanticPublisher interface {
	vaillantEnergyLedger
	vaillantAdapterInfoSink

	// live reports whether the owner holds a provider to publish to.
	live() bool
	// boilerPublishLock returns the lock that orders boiler-status
	// publication against the thermal withdrawal.
	boilerPublishLock() sync.Locker

	publishZoneViews(views []vaillantZoneView, source semanticSnapshotSource) bool
	publishDhwView(view vaillantDhwView, source semanticSnapshotSource) bool
	publishCircuitsView(view vaillantCircuitsView, source semanticSnapshotSource) bool
	// publishBoilerStatusView stores and announces the detached snapshot. flowEnded is the end predicate
	// of the admission lifetime of the snapshot's flow value, produced together with it, or nil.
	publishBoilerStatusView(snapshot *vaillantBoilerSnapshot, source semanticSnapshotSource, flowEnded func() bool) bool
	withdrawBoilerFlowTemperature()
	publishRadioDeviceViews(views []*vaillantRadioDeviceSnapshot, source semanticSnapshotSource) bool
	publishSystemView(view vaillantSystemView, source semanticSnapshotSource) bool
	publishRegulatorCapability(capability productids.ControllerCapability)
	publishFunctionModuleView(view vaillantFunctionModuleView, source semanticSnapshotSource)
	functionModulePublishedAsGPIOOnly() bool
	publishStartupPlaneDefaults()
	publishStartupSchedulePlaceholder()
	publishSchedulePrograms(programs []vaillantScheduleProgram)
	publishScheduleDay(zone int, hc string, weekday int, day vaillantScheduleDay, slotsUsed []int)
	// persistsCache reports whether the owner holds a cache persister.
	persistsCache() bool
	persistCache(overlays map[byte]vaillantZoneCacheOverlay)

	// setNoSupportedHeatSourcePath sets or clears the startup reason for a
	// bus without a supported heat source path and returns the reason and
	// whether the published state changed.
	setNoSupportedHeatSourcePath(active bool) (reason string, changed bool)
	// publishHeatPumpRoot counts a published graph that a heat pump roots as
	// live data of the startup.
	publishHeatPumpRoot()
	// publishedPlanes reports which planes are published.
	publishedPlanes() vaillantPublishedPlanes
	// publishedZoneCount returns the number of published zones.
	publishedZoneCount() int
}

// vaillantPublishedPlanes is the native readiness of the published planes
// that startup priming waits for: whether each plane is published, and the
// number of published radio devices and cylinders.
type vaillantPublishedPlanes struct {
	zones            bool
	dhw              bool
	circuits         bool
	system           bool
	radioDeviceCount int
	solar            bool
	cylinders        bool
	cylinderCount    int
	boilerStatus     bool
}

// vaillantPublicationNoLock is the publish lock of a poller without a
// publication owner, such as the registry-only classifier built during the
// startup scan: it never publishes, so there is nothing to order.
type vaillantPublicationNoLock struct{}

func (vaillantPublicationNoLock) Lock()   {}
func (vaillantPublicationNoLock) Unlock() {}

// publishing reports whether the poller has a publication owner that holds a
// provider to publish to.
func (p *vaillantSemanticPoller) publishing() bool {
	return p != nil && p.publication != nil && p.publication.live()
}

// boilerPublishLock returns the owner's boiler publication lock, or a
// no-op lock when the poller has no publication owner.
func (p *vaillantSemanticPoller) boilerPublishLock() sync.Locker {
	if p == nil || p.publication == nil {
		return vaillantPublicationNoLock{}
	}
	return p.publication.boilerPublishLock()
}

// energyLedger returns the publication owner as the energy ledger of a
// register acquisition, or nil when the poller has no provider to hold the
// ledger.
func (p *vaillantSemanticPoller) energyLedger() vaillantEnergyLedger {
	if !p.publishing() {
		return nil
	}
	return p.publication
}

// publishZones hands the native zone views to the publication owner and
// persists the semantic cache after a publication.
func (p *vaillantSemanticPoller) publishZones(source semanticSnapshotSource) {
	if !p.publishing() {
		return
	}

	p.mu.Lock()
	views := p.zoneViewsLocked()
	p.mu.Unlock()

	if p.publication.publishZoneViews(views, source) {
		p.persistSemanticCache(source)
		p.refreshThermalGraph()
	}
}

// publishDHW applies stale expiry, hands the native hot water view to the
// publication owner and persists the semantic cache after a publication; an
// expiry persists the snapshot whatever its source.
func (p *vaillantSemanticPoller) publishDHW(source semanticSnapshotSource) {
	if !p.publishing() {
		return
	}

	p.mu.Lock()
	expired := p.expireDHWIfStaleLocked(source)
	view := p.dhwViewLocked(expired)
	p.mu.Unlock()

	if !p.publication.publishDhwView(view, source) {
		return
	}
	if view.snapshot == nil && view.expired {
		p.persistSemanticSnapshot()
	} else {
		p.persistSemanticCache(source)
	}
	p.refreshThermalGraph()
}

// publishCircuits hands the native circuits view to the publication owner
// and persists the semantic cache after a publication.
func (p *vaillantSemanticPoller) publishCircuits(source semanticSnapshotSource) {
	if !p.publishing() {
		return
	}

	p.mu.Lock()
	view := p.circuitsViewLocked()
	p.mu.Unlock()

	if p.publication.publishCircuitsView(view, source) {
		p.persistSemanticCache(source)
		p.refreshThermalGraph()
	}
}

// publishBoilerStatus merges the published thermal flow into the retained
// boiler snapshot, hands a detached copy to the publication owner and
// persists the semantic cache after a publication. It holds the owner's
// boiler publication lock across the merge, the copy and the publication.
func (p *vaillantSemanticPoller) publishBoilerStatus(source semanticSnapshotSource) {
	p.mergeAndPublishBoilerStatus(source, false)
}

// publishBoilerStatusOnFlowChange is publishBoilerStatus for a refresh that read nothing new: it
// publishes only when the merged qualified flow changed the native field. Its merge runs under the same
// boiler publication lock as every other producer's, so it is ordered against configuration readbacks.
func (p *vaillantSemanticPoller) publishBoilerStatusOnFlowChange(source semanticSnapshotSource) {
	p.mergeAndPublishBoilerStatus(source, true)
}

// mergeAndPublishBoilerStatus is the one locked merge-and-publish path of the boiler status. The flow
// and the end predicate of its admission lifetime come out of the merge as one result and travel as
// plain values through the detached snapshot, the store and the notification; no state outside this call
// carries them, so a competing poll cannot change what this publication stores.
func (p *vaillantSemanticPoller) mergeAndPublishBoilerStatus(source semanticSnapshotSource, onlyOnFlowChange bool) {
	if !onlyOnFlowChange && !p.publishing() {
		return
	}

	published := false
	func() {
		boilerPublish := p.boilerPublishLock()
		boilerPublish.Lock()
		defer boilerPublish.Unlock()

		changed, flowEnded := p.mergePublishedBoilerFlow()
		if onlyOnFlowChange && !changed || !p.publishing() {
			return
		}
		p.mu.Lock()
		snapshot := cloneBoilerSnapshot(p.boiler)
		p.mu.Unlock()

		if p.publication.publishBoilerStatusView(snapshot, source, flowEnded) {
			p.persistSemanticCache(source)
			published = true
		}
	}()
	p.mu.Lock()
	measuredFlow := p.boilerMeasuredFlow
	p.mu.Unlock()
	if published || onlyOnFlowChange && measuredFlow != nil && !measuredFlow.route.current(p) {
		p.refreshThermalGraph()
	}
}

// publishRadioDevices hands the native radio device views to the publication
// owner and persists the semantic cache after a publication.
func (p *vaillantSemanticPoller) publishRadioDevices(source semanticSnapshotSource) {
	if !p.publishing() {
		return
	}

	p.mu.Lock()
	views := p.radioDeviceViewsLocked()
	p.mu.Unlock()

	if p.publication.publishRadioDeviceViews(views, source) {
		p.persistSemanticCache(source)
		p.refreshThermalGraph()
	}
}

// publishSystem hands the native system view, with the hot water bivalence
// bound resolved for the discovered controller, to the publication owner;
// after a publication it persists the semantic cache and republishes the
// circuits.
func (p *vaillantSemanticPoller) publishSystem(source semanticSnapshotSource) {
	if !p.publishing() {
		return
	}

	p.mu.Lock()
	view := vaillantSystemView{snapshot: cloneSystemSnapshot(p.system)}
	p.mu.Unlock()
	if view.snapshot != nil {
		view.dhwBivalenceBound = p.controllerConfigBound()
	}

	if !p.publication.publishSystemView(view, source) {
		return
	}
	p.persistSemanticCache(source)
	p.publishCircuits(source)
}

// publishFM5Semantic hands the native FM5 view to the publication owner and
// then republishes the circuits, whose managing device follows the FM5 mode.
func (p *vaillantSemanticPoller) publishFunctionModuleSemantic(source semanticSnapshotSource) {
	if !p.publishing() {
		return
	}

	p.mu.Lock()
	view := vaillantFunctionModuleView{
		verdict:   p.functionModuleInterpretation,
		solar:     cloneSolarSnapshot(p.solar),
		cylinders: cloneCylinderSnapshotsMap(p.solarCylinders),
	}
	p.mu.Unlock()

	p.publication.publishFunctionModuleView(view, source)
	p.publishCircuits(source)
}

func (p *vaillantSemanticPoller) refreshThermalGraph() {
	if _, err := p.publishThermalGraph(); err != nil {
		log.Printf("semantic_thermal_graph_refresh_failed err=%v", err)
	}
}

func (p *vaillantSemanticPoller) persistSemanticCache(source semanticSnapshotSource) {
	if p == nil || source != semanticSnapshotSourceLive {
		return
	}
	p.persistSemanticSnapshot()
}

// persistSemanticSnapshot hands the retained native zone values to the
// publication owner, which saves the published planes with them.
func (p *vaillantSemanticPoller) persistSemanticSnapshot() {
	if !p.publishing() || !p.publication.persistsCache() {
		return
	}
	p.mu.Lock()
	overlays := p.zoneCacheOverlaysLocked()
	p.mu.Unlock()
	p.publication.persistCache(overlays)
}

// zoneCacheOverlaysLocked returns a detached copy of the retained zone values
// that the persisted cache takes over the published zones, keyed by instance.
// The caller holds p.mu.
func (p *vaillantSemanticPoller) zoneCacheOverlaysLocked() map[byte]vaillantZoneCacheOverlay {
	overlays := make(map[byte]vaillantZoneCacheOverlay, len(p.zones))
	for instance, entry := range p.zones {
		if entry == nil {
			continue
		}
		overlays[instance] = vaillantZoneCacheOverlay{
			currentTempC:         cloneFloat64Ptr(entry.CurrentTempC),
			humidityPct:          cloneFloat64Ptr(entry.HumidityPct),
			roomMappingRaw:       cloneUint16Ptr(entry.ConfigurationRoomTemperatureZoneMappingRaw),
			associatedCircuitRaw: cloneUint16Ptr(entry.ConfigurationAssociatedCircuitRaw),
		}
	}
	return overlays
}
