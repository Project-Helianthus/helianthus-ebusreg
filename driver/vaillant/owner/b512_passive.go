package owner

import (
	"strings"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
)

func (p *vaillantSemanticPoller) retainPassiveVWZHydraulics(event engine.AdjudicatedPassiveEvent) {
	frame := event.Event
	if p.reg == nil || frame.Kind != engine.PassiveClassifiedEventTransaction ||
		frame.FrameType != protocol.FrameTypeInitiatorTarget || !frame.HasRequest || !frame.HasResponse {
		return
	}
	// B512 arrives as observability-only traffic under the shadow policy.
	// Retaining the observation does not apply it to the semantic shadow.
	if event.Disposition != engine.DedupDispositionObservabilityOnly &&
		event.Disposition != engine.DedupDispositionUnmatchedThirdParty {
		return
	}
	read, ok := native.VWZHydraulicsObservation(frame.Request, frame.Response.Data)
	if !ok {
		return
	}
	controller, ok := p.reg.LookupEntrySnapshot(frame.Request.Source)
	if !ok || !snapshotContainsAddress(controller, 0x15) ||
		!strings.EqualFold(controller.Manufacturer, "Vaillant") || normalizeDeviceID(controller.DeviceID) != "CTLV2" {
		return
	}
	target := frame.Request.Target
	station, ok := p.reg.LookupEntrySnapshot(target)
	if !ok || !strings.EqualFold(station.Manufacturer, "Vaillant") {
		return
	}
	switch normalizeDeviceID(station.DeviceID) {
	case "VWZ", "VWZIO":
		p.retainSweepSample(sweepKey{target, read.Selector}, p.nativeDeviceWitness(target),
			sweepSample{read: read, raw: frame.Response.Data, at: frame.ObservedAt, freshness: engine.WatchFreshnessProfileStateFast})
	}
}
