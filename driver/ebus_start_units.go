package driver

import (
	"context"
	"fmt"
	"sync"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

const (
	sourceAdmissionUnit     = "ebus.source-admission"
	startupScanUnit         = "ebus.startup-scan"
	passiveObserveFirstUnit = "ebus.passive-observe-first"
)

type startupUnits struct {
	mu        sync.Mutex
	begun     bool
	condition string
	failed    map[string]struct{}
	hook      func(string, error)
}

// Condition returns the first startup unit failure of the current instance, or an empty string.
func (f *Factory) Condition(key semdriver.InstanceKey) string {
	built, err := f.admissionInstance(key)
	if err != nil {
		return ""
	}
	units := &built.startupUnits
	units.mu.Lock()
	defer units.mu.Unlock()
	return units.condition
}

// AttachStartupUnitFailure registers a synchronous failure hook for the constructed instance before Start.
// The hook must return before Start or its joined startup work can finish.
func (f *Factory) AttachStartupUnitFailure(key semdriver.InstanceKey, hook func(name string, err error)) error {
	if hook == nil {
		return fmt.Errorf("nil startup unit failure hook for instance %q", key)
	}
	if f == nil {
		return fmt.Errorf("instance %q was not constructed by this factory", key)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	built := f.instances[key]
	if built == nil {
		return fmt.Errorf("instance %q was not constructed by this factory", key)
	}
	units := &built.startupUnits
	units.mu.Lock()
	defer units.mu.Unlock()
	if units.begun {
		return fmt.Errorf("instance %q already attempted to start", key)
	}
	if units.hook != nil {
		return fmt.Errorf("instance %q already has a startup unit failure hook", key)
	}
	units.hook = hook
	return nil
}

func (units *startupUnits) begin() {
	units.mu.Lock()
	units.begun = true
	units.mu.Unlock()
}

func (units *startupUnits) fail(name string, err error) func() {
	units.mu.Lock()
	defer units.mu.Unlock()
	if _, reported := units.failed[name]; reported {
		return nil
	}
	if units.failed == nil {
		units.failed = make(map[string]struct{})
		units.condition = "generation task " + name + " failed"
	}
	units.failed[name] = struct{}{}
	if units.hook == nil {
		return nil
	}
	hook := units.hook
	return func() { hook(name, err) }
}

func (i *instance) startInstancePassiveLane(ctx context.Context, cfg owner.Config, substrate owner.Substrate, acquired *owner.Acquisition) (*passiveLane, error) {
	lane, err := startPassiveLane(ctx, cfg, substrate, acquired, i.passiveRecoveryHysteresis)
	if err == nil && i.factory.ownedTransport {
		lane, err = startOwnedBroadcastRouting(ctx, cfg, substrate, lane)
	}
	if err == nil && lane == nil && substrate.PassiveTransport != nil {
		lane, err = startReportingSourceLane(ctx, cfg, substrate)
	}
	if lane != nil {
		lane.listenWarmup = i.listenWarmup
	}
	return lane, err
}
