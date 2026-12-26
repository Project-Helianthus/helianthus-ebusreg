package owner

import (
	"context"
	"strings"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
)

// SetEnergyClock injects the reference clock used to ingest broadcasts and to
func (provider *retainedSemanticState) SetEnergyClock(clock func() time.Time) {
	if provider == nil {
		return
	}
	provider.mu.Lock()
	if sink := provider.hostSink.active(); sink != nil {
		sink.SetEnergyClock(clock)
	}
	provider.energyClock = clock
	provider.mu.Unlock()
}

func (provider *retainedSemanticState) energyNow() time.Time {
	provider.mu.RLock()
	clock := provider.energyClock
	provider.mu.RUnlock()
	if clock == nil {
		return time.Now()
	}
	return clock()
}

// EnergyWindowKey resolves a relative register window ("current"/"previous"
// for year and month periods; the reference day for "day") to the dated merge
// key against the provider's reference clock.
func (provider *retainedSemanticState) EnergyWindowKey(channel, usage, period, label string) energyMergeKey {
	return energyWindowKey(channel, usage, period, label, provider.energyNow())
}

// EnergyReferenceTime returns the provider's current reference instant. A
// register acquisition captures it once and derives every key from it.
func (provider *retainedSemanticState) EnergyReferenceTime() time.Time {
	return provider.energyNow()
}

// EnergyWindowKeyAt is EnergyWindowKey against an explicit reference instant.
func (provider *retainedSemanticState) EnergyWindowKeyAt(channel, usage, period, label string, ref time.Time) energyMergeKey {
	return energyWindowKey(channel, usage, period, label, ref)
}

// EnergyLifetimeKey is the undated key of a lifetime (all-time) total. It is
// never keyed by a reference year; the public series maps it to the current
// yearly slot with the previous slot and today held at zero.
func (provider *retainedSemanticState) EnergyLifetimeKey(channel, usage string) energyMergeKey {
	return energyLifetimeKey(channel, usage)
}

func (provider *retainedSemanticState) EnergyTotals() *output.EnergyTotals {
	if provider == nil || provider.energyMerge == nil {
		return nil
	}
	return provider.energyTotalsAt(provider.energyNow())
}

// EnergyTotalsForRead projects retained energy at the host reference for this read, if supplied.
func (provider *retainedSemanticState) EnergyTotalsForRead(ctx context.Context) *output.EnergyTotals {
	if provider == nil || provider.energyMerge == nil {
		return nil
	}
	if reference := provider.hostSink.energyReadReference(ctx); !reference.IsZero() {
		return provider.energyTotalsAt(reference)
	}
	return provider.EnergyTotals()
}

func (provider *retainedSemanticState) energyTotalsAt(reference time.Time) *output.EnergyTotals {
	snapshot := provider.energyMerge.SnapshotWithContext(reference, provider.currentEnergyPassiveState())
	// The catalogued directions are served also before a channel total exists.
	var copy output.EnergyTotals
	if snapshot != nil {
		copy = *snapshot
		copy.Gas = cloneEnergyChannel(copy.Gas)
		copy.Electric = cloneEnergyChannel(copy.Electric)
		copy.Solar = cloneEnergyChannel(copy.Solar)
	}
	if !overlayEnergyCatalogue(provider, &copy) && snapshot == nil {
		return nil
	}
	if snapshot == nil {
		// Catalogue rows alone have no channel observations.
		fillEnergyMetadata(&copy, nil, reference, "")
	}
	return &copy
}

func (provider *retainedSemanticState) SetEnergyPassiveState(state string) {
	if provider == nil {
		return
	}
	provider.mu.Lock()
	provider.energyPassiveState = strings.TrimSpace(state)
	provider.mu.Unlock()
}

func (provider *retainedSemanticState) SetEnergyPassiveStateProvider(providerFn func() string) {
	if provider == nil {
		return
	}
	provider.mu.Lock()
	provider.energyPassiveStateProvider = providerFn
	provider.mu.Unlock()
}

func (provider *retainedSemanticState) RefreshEnergyFreshnessMetrics(now time.Time, passiveState string) {
	if provider == nil || provider.energyMerge == nil {
		return
	}
	state := strings.TrimSpace(passiveState)
	if state == "" {
		state = provider.currentEnergyPassiveState()
	}
	provider.energyMerge.RefreshFreshnessMetricsWithContext(now, state)
}

func (provider *retainedSemanticState) currentEnergyPassiveState() string {
	if provider == nil {
		return ""
	}
	provider.mu.RLock()
	providerFn := provider.energyPassiveStateProvider
	fallback := provider.energyPassiveState
	provider.mu.RUnlock()
	if providerFn == nil {
		return fallback
	}
	if value := strings.TrimSpace(providerFn()); value != "" {
		return value
	}
	return fallback
}

// ApplyEnergyFromRegister updates semantic energy snapshots from register reads.
// Returns true when the merge store accepted the value.
func (provider *retainedSemanticState) ApplyEnergyFromRegister(key energyMergeKey, kwh float64) bool {
	return provider.applyEnergyFromRegister(key, kwh, nil)
}

func (provider *retainedSemanticState) applyEnergyFromRegister(key energyMergeKey, kwh float64, forward func(HostSink, time.Time)) bool {
	return provider.applyEnergyFromRegisterAt(key, kwh, time.Time{}, forward)
}

func (provider *retainedSemanticState) applyEnergyFromRegisterAt(key energyMergeKey, kwh float64, observedAt time.Time, forward func(HostSink, time.Time)) bool {
	if provider == nil || provider.energyMerge == nil {
		return false
	}
	if observedAt.IsZero() {
		observedAt = provider.energyNow()
	}
	provider.mu.Lock()
	if observedAt.IsZero() {
		observedAt = time.Now()
	}
	if sink := provider.hostSink.active(); sink != nil && forward != nil {
		forward(sink, observedAt)
	}
	accepted := provider.energyMerge.Apply(key, kwh, energySourceRegister, observedAt)
	provider.mu.Unlock()
	if !accepted {
		return false
	}
	provider.retainEnergySnapshot(observedAt)
	return true
}

func (provider *retainedSemanticState) retainEnergySnapshot(now time.Time) {
	rev := provider.energyMerge.Revision()
	snapshot := provider.energyMerge.SnapshotWithContext(now, provider.currentEnergyPassiveState())
	provider.mu.Lock()
	if rev >= provider.energyRevision {
		provider.energy = snapshot
		provider.energyRevision = rev
	}
	provider.mu.Unlock()
}
