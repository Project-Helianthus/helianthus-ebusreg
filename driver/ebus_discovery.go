package driver

import (
	"context"
	"fmt"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// ConfirmB524Coherent checks the target using the running instance's fixed capability probes.
func (f *Factory) ConfirmB524Coherent(key semdriver.InstanceKey, ctx context.Context, target byte) (bool, error) {
	acquired, dispatch, cancel, err := f.admittedAcquisition(key, ctx)
	if err != nil {
		return false, err
	}
	defer cancel()
	return acquired.ConfirmB524Coherent(dispatch, target), nil
}

// EnqueueDiscoveryRefresh schedules discovery on the running instance.
func (f *Factory) EnqueueDiscoveryRefresh(key semdriver.InstanceKey) error {
	acquired, admission, _, err := f.admittedAcquisition(key, nil)
	if err != nil {
		return err
	}
	acquired.EnqueueAdmittedDiscoveryRefresh(admission)
	return nil
}

// EnqueueAddressIdentityProbe schedules identity discovery on the running instance.
func (f *Factory) EnqueueAddressIdentityProbe(key semdriver.InstanceKey, addr byte) error {
	acquired, admission, _, err := f.admittedAcquisition(key, nil)
	if err != nil {
		return err
	}
	acquired.EnqueueAdmittedAddressIdentityProbe(admission, addr)
	return nil
}

func (f *Factory) admittedAcquisition(key semdriver.InstanceKey, ctx context.Context) (*owner.Acquisition, context.Context, context.CancelFunc, error) {
	built, err := f.admissionInstance(key)
	if err != nil {
		return nil, nil, nil, err
	}
	built.mu.Lock()
	defer built.mu.Unlock()
	if built.cancel != nil {
		dispatch, cancel := built.acquired.AdmissionContext(ctx)
		if dispatch != nil {
			return built.acquired, dispatch, cancel, nil
		}
	}
	return nil, nil, nil, fmt.Errorf("instance %q is not running", key)
}

func (f *Factory) runningAcquisition(key semdriver.InstanceKey) (*owner.Acquisition, error) {
	built, err := f.admissionInstance(key)
	if err != nil {
		return nil, err
	}
	built.mu.Lock()
	defer built.mu.Unlock()
	if built.cancel == nil {
		return nil, fmt.Errorf("instance %q is not running", key)
	}
	return built.acquired, nil
}
