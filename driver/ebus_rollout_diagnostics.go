package driver

import "github.com/Project-Helianthus/helianthus-ebusgo/protocol"

// BusRolloutCounters contains the four cumulative rollout counters from the eBUS transport.
type BusRolloutCounters struct {
	Round9AbsorbEntered            uint64
	PayloadAaAutoSynAbsorbed       uint64
	PayloadAaAutoSynRecovered      uint64
	PayloadAaAutoSynDrainExhausted uint64
}

// BusRolloutTotals reads the owned bus counters for this factory and instance key.
// The totals include the current bus, including during startup and shutdown, and
// the final counts from retired buses, including buses retired after a failed start.
// With no owned bus the totals hold their last value. Lent buses contribute nothing.
// This read performs no I/O and is independent of the session-scoped bus view.
// Each field is read independently as the transport updates its counters.
func (d AdapterDiagnostics) BusRolloutTotals() BusRolloutCounters {
	f := d.factory
	if f == nil {
		return BusRolloutCounters{}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	totals := f.retiredRollout[d.key]
	if built := f.instances[d.key]; built != nil && built.run != nil {
		totals = totals.withBus(built.run.rolloutBus)
	}
	return totals
}

func (totals BusRolloutCounters) withBus(bus *protocol.Bus) BusRolloutCounters {
	if bus != nil {
		totals.Round9AbsorbEntered += bus.Round9AbsorbEntered()
		totals.PayloadAaAutoSynAbsorbed += bus.PayloadAaAutoSynAbsorbed()
		totals.PayloadAaAutoSynRecovered += bus.PayloadAaAutoSynRecovered()
		totals.PayloadAaAutoSynDrainExhausted += bus.PayloadAaAutoSynDrainExhausted()
	}
	return totals
}

// retireRolloutLocked moves the generation's final counts under the same lock used by readers.
func (i *instance) retireRolloutLocked(run *instanceRun) {
	if run.rolloutBus != nil {
		f := i.factory
		f.retiredRollout[i.key] = f.retiredRollout[i.key].withBus(run.rolloutBus)
		run.rolloutBus = nil
	}
}
