package owner

import "github.com/Project-Helianthus/helianthus-ebusgo/engine"

// WatchSummary returns a snapshot of the acquisition's shadow cache.
func (a *Acquisition) WatchSummary() engine.WatchSummary {
	return a.poller.shadow.WatchSummary()
}
