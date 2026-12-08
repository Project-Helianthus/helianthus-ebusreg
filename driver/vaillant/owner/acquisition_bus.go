package owner

import "github.com/Project-Helianthus/helianthus-ebusgo/engine"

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
