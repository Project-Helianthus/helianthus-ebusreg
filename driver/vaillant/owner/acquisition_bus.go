package owner

import (
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
)

// BusStartupSnapshot returns the fields of the retained startup status in one read.
func (a *Acquisition) BusStartupSnapshot() (phase, reason string, cacheEpoch, liveEpoch uint64, updatedAt time.Time) {
	state := publicationOwner(a.poller).state
	state.mu.RLock()
	defer state.mu.RUnlock()
	return string(state.phase), state.startupReason, state.cacheEpoch, state.liveEpoch, state.startupUpdatedAt
}

// BusViewAvailability reports which retained bus stores the substrate supplies.
func (a *Acquisition) BusViewAvailability() (observability, identification bool) {
	return a.substrate.Observability != nil, a.substrate.IdentificationEvidence != nil
}

// BusSnapshot returns the engine's bus observability snapshot.
func (a *Acquisition) BusSnapshot() engine.BusObservabilitySnapshot {
	return a.substrate.Observability.Snapshot()
}

// BusMessages returns all messages retained by the engine.
func (a *Acquisition) BusMessages() []engine.BusMessageRecord {
	return a.substrate.Observability.RecentMessages(0)
}

// BusPeriodicity returns the engine's periodicity entries.
func (a *Acquisition) BusPeriodicity() []engine.BusPeriodicityEntry {
	return a.substrate.Observability.PeriodicitySnapshot()
}

// BusProtocolSpecimens returns the engine's specimens for the requested family.
func (a *Acquisition) BusProtocolSpecimens(family string) []engine.ProtocolSpecimenExport {
	return a.substrate.Observability.ProtocolSpecimens(family)
}

// BusIdentificationEvidence returns the engine's retained identification exchanges.
func (a *Acquisition) BusIdentificationEvidence() engine.IdentificationEvidenceSnapshot {
	return a.substrate.IdentificationEvidence.Snapshot()
}

// BusMetrics returns the engine's Prometheus text.
func (a *Acquisition) BusMetrics() string {
	return a.substrate.Observability.RenderPrometheus()
}
