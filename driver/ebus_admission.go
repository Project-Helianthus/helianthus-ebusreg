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

// Admit binds the addresses and resumes polling on an instance awaiting admission.
func (f *Factory) Admit(key semdriver.InstanceKey, source, companion byte) error {
	built, err := f.admissionInstance(key)
	if err != nil {
		return err
	}
	built.mu.Lock()
	defer built.mu.Unlock()
	if err := built.checkAdmission(); err != nil {
		return err
	}
	// An owning instance's every admission begins without a boiler flow binding.
	if err := built.acquired.AdmitChecked(source, companion, !built.substrate.Lent); err != nil {
		return fmt.Errorf("instance %q admission: %w", built.key, err)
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
	built.mu.Lock()
	defer built.mu.Unlock()
	if err := built.checkAdmission(); err != nil {
		return err
	}
	built.admissionState = ""
	return built.acquired.WithdrawAdmission()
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

func (i *instance) checkAdmission() error {
	if i.cancel == nil {
		return fmt.Errorf("instance %q is not running", i.key)
	}
	if !i.awaitAdmission {
		return fmt.Errorf("instance %q did not opt into admission", i.key)
	}
	return nil
}
