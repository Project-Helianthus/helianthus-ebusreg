package driver

import (
	"fmt"

	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type instanceStartOptions struct {
	awaitAdmission bool
	holdPolling    bool
}

// AwaitAdmission selects suspended startup for a constructed instance.
func (f *Factory) AwaitAdmission(key semdriver.InstanceKey) error {
	built, err := f.admissionInstance(key)
	if err != nil {
		return err
	}
	built.mu.Lock()
	defer built.mu.Unlock()
	if built.started {
		return fmt.Errorf("instance %q already started", key)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.instances[key] != built {
		return fmt.Errorf("instance %q was replaced", key)
	}
	options := f.startOptions[key]
	options.awaitAdmission = true
	f.startOptions[key] = options
	built.awaitAdmission = true
	return nil
}

// Admit binds the addresses and resumes polling on an instance awaiting admission. The hub call that
// withdraws the earlier fact runs outside the instance lock, so a fence never waits for it; admissions
// and withdrawals are ordered by their own lock.
func (f *Factory) Admit(key semdriver.InstanceKey, source, companion byte) error {
	built, err := f.admissionInstance(key)
	if err != nil {
		return err
	}
	built.admitMu.Lock()
	defer built.admitMu.Unlock()
	built.mu.Lock()
	if err := built.checkAdmission(); err != nil {
		built.mu.Unlock()
		return err
	}
	if err := built.checkTransportLive(); err != nil {
		built.mu.Unlock()
		return err
	}
	acquired, unbound := built.acquired, !built.substrate.Lent
	built.mu.Unlock()
	if built.beforeAdmitBind != nil {
		built.beforeAdmitBind()
	}
	// An owning instance's every admission begins without a boiler flow binding.
	generation, err := acquired.AdmitGeneration(source, companion, unbound)
	if err != nil {
		return fmt.Errorf("instance %q admission: %w", built.key, err)
	}
	if built.afterAdmitBind != nil {
		built.afterAdmitBind()
	}
	built.mu.Lock()
	defer built.mu.Unlock()
	if built.cancel == nil {
		// A stop overlapped the admission; its own withdrawal ends the admission that was just bound.
		return fmt.Errorf("instance %q is not running", built.key)
	}
	// A fence that retired the connection after the first check and before this publication leaves a
	// generation that was bound on a transport that cannot carry an exchange. The rejected call ends that
	// generation itself, so it does not stay live until Stop; a generation another binder installed since
	// is left alone.
	if err := built.checkTransportLive(); err != nil {
		if generation != nil && acquired.BoilerThermalAdmission() == generation {
			acquired.Suspend()
		}
		return err
	}
	if generation != nil && generation.Err() != nil {
		// A fence ended the generation that was just bound, before this call could mark it active: it
		// is neither active nor a reason to start address or revalidation work for it, whether the
		// instance is lent or owns its bus. An admission bound after the fence is a different
		// generation and proceeds.
		return fmt.Errorf("instance %q admission was ended by a fence", built.key)
	}
	built.admissionState = "active"
	built.startAddressTableLocked(source, companion)
	if built.revalidationDone != nil || built.busAdmission.state == "active" {
		built.startRuntimeRevalidationLocked(source, companion, runtimeHostAdmission)
	}
	return nil
}

// Withdraw suspends polling at the next task boundary.
func (f *Factory) Withdraw(key semdriver.InstanceKey) error {
	built, err := f.admissionInstance(key)
	if err != nil {
		return err
	}
	built.admitMu.Lock()
	defer built.admitMu.Unlock()
	built.mu.Lock()
	if err := built.checkAdmission(); err != nil {
		built.mu.Unlock()
		return err
	}
	built.admissionState = ""
	acquired := built.acquired
	built.mu.Unlock()
	if built.afterWithdrawSuspend == nil {
		return acquired.WithdrawAdmission()
	}
	acquired.Suspend()
	built.afterWithdrawSuspend()
	return acquired.WithdrawBoilerThermal()
}

func (f *Factory) admissionInstance(key semdriver.InstanceKey) (*instance, error) {
	if f != nil {
		f.mu.Lock()
		built := f.instances[key]
		f.mu.Unlock()
		if built != nil {
			return built, nil
		}
	}
	return nil, fmt.Errorf("instance %q was not constructed by this factory", key)
}

// checkTransportLive refuses an admission on an owned ENH connection that a fence closed for good: it could
// only be reported active, and its next exchange would fail as a closed transport. Withdrawal does not use
// it, so a withdrawal and its retry still reach the hub. The caller holds i.mu.
func (i *instance) checkTransportLive() error {
	if i.enh.retired() {
		return fmt.Errorf("instance %q transport was closed by a fence; rebuild the instance to admit it again", i.key)
	}
	return nil
}

func (i *instance) checkAdmission() error {
	if i.cancel == nil {
		return fmt.Errorf("instance %q is not running", i.key)
	}
	if !i.awaitAdmission {
		return fmt.Errorf("instance %q did not opt into admission", i.key)
	}
	return nil
}
