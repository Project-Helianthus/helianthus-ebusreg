package driver

import (
	"context"
	"fmt"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// ConfirmB524Coherent checks the target using the running instance's fixed capability probes.
func (f *Factory) ConfirmB524Coherent(key semdriver.InstanceKey, ctx context.Context, target byte) (bool, error) {
	acquired, err := f.runningAcquisition(key)
	if err != nil {
		return false, err
	}
	return acquired.ConfirmB524Coherent(ctx, target), nil
}

// EnqueueDiscoveryRefresh schedules discovery on the running instance.
func (f *Factory) EnqueueDiscoveryRefresh(key semdriver.InstanceKey) error {
	acquired, err := f.runningAcquisition(key)
	if err != nil {
		return err
	}
	acquired.EnqueueDiscoveryRefresh()
	return nil
}

// EnqueueAddressIdentityProbe schedules identity discovery on the running instance.
func (f *Factory) EnqueueAddressIdentityProbe(key semdriver.InstanceKey, addr byte) error {
	acquired, err := f.runningAcquisition(key)
	if err != nil {
		return err
	}
	acquired.EnqueueAddressIdentityProbe(addr)
	return nil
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
