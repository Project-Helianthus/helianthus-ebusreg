package driver

import (
	"context"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// LiveMonitor operates the B503 monitor on the running instance.
func (f *Factory) LiveMonitor(key string, ctx context.Context, action, issuerToken string, target byte) (owner.B503LiveMonitor, *owner.B503ReadError) {
	acquired, err := f.runningAcquisition(semdriver.InstanceKey(key))
	if err != nil {
		return owner.B503LiveMonitor{}, &owner.B503ReadError{Message: err.Error()}
	}
	return acquired.LiveMonitor(ctx, action, issuerToken, target)
}

// LiveMonitorSession reports the running instance's shared B503 session.
func (f *Factory) LiveMonitorSession(key string, target byte) (owner.B503LiveMonitorSession, error) {
	acquired, err := f.runningAcquisition(semdriver.InstanceKey(key))
	if err != nil {
		return owner.B503LiveMonitorSession{}, err
	}
	return acquired.LiveMonitorSession(target), nil
}

// Availability returns the B503 capability reason at the configured monitor target.
func (f *Factory) Availability(key string, ctx context.Context) (string, error) {
	acquired, err := f.runningAcquisition(semdriver.InstanceKey(key))
	if err != nil {
		return "", err
	}
	return string(acquired.Availability(ctx)), nil
}

// AvailabilityAt returns the B503 capability reason at the selected target.
func (f *Factory) AvailabilityAt(key string, ctx context.Context, target byte) (string, error) {
	acquired, err := f.runningAcquisition(semdriver.InstanceKey(key))
	if err != nil {
		return "", err
	}
	return string(acquired.AvailabilityAt(ctx, target)), nil
}
