package driver

import (
	"context"
	"fmt"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// writeAcquisition binds a call to the instance's source admission and to its stopping signal. The signal
// closes before the admission is withdrawn; from then on the call begins no bus exchange. It is read before
// the admission, so an instance that is replaced in between refuses the call.
func (f *Factory) writeAcquisition(key semdriver.InstanceKey, ctx context.Context) (*owner.Acquisition, context.Context, context.CancelFunc, error) {
	built, err := f.admissionInstance(key)
	if err != nil {
		return nil, nil, nil, err
	}
	stopping := built.stopSignal()
	select {
	case <-stopping:
		return nil, nil, nil, fmt.Errorf("instance %q is not running", key)
	default:
	}
	acquired, dispatch, cancel, err := f.admittedAcquisition(key, ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	bound, release := acquired.BindStopping(dispatch, stopping)
	return acquired, bound, func() {
		release()
		cancel()
	}, nil
}

// stopSignal returns the channel that closes when the current start of the instance begins stopping.
func (i *instance) stopSignal() <-chan struct{} {
	i.factory.mu.Lock()
	defer i.factory.mu.Unlock()
	if i.run == nil {
		return nil
	}
	return i.run.stopping
}

// SetBoilerConfig writes one boiler configuration field on the running instance.
func (f *Factory) SetBoilerConfig(key semdriver.InstanceKey, ctx context.Context, fieldName, rawValue string) (owner.ConfigWriteResult, error) {
	acquired, dispatch, cancel, err := f.writeAcquisition(key, ctx)
	if err != nil {
		return owner.ConfigWriteResult{}, err
	}
	defer cancel()
	return acquired.SetBoilerConfig(dispatch, fieldName, rawValue), nil
}

// SetSystemConfig writes one system configuration field on the running instance.
func (f *Factory) SetSystemConfig(key semdriver.InstanceKey, ctx context.Context, fieldName, rawValue string) (owner.ConfigWriteResult, error) {
	acquired, dispatch, cancel, err := f.writeAcquisition(key, ctx)
	if err != nil {
		return owner.ConfigWriteResult{}, err
	}
	defer cancel()
	return acquired.SetSystemConfig(dispatch, fieldName, rawValue), nil
}

// SetZoneTimeProgram writes a weekday of a zone heating program on the running instance.
func (f *Factory) SetZoneTimeProgram(key semdriver.InstanceKey, ctx context.Context, zone, weekday int, slots []output.MCPTimeProgramSlot) (*output.MCPTimeProgramWriteResult, error) {
	acquired, dispatch, cancel, err := f.writeAcquisition(key, ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	return acquired.SetZoneTimeProgram(dispatch, zone, weekday, slots)
}

// SetDhwTimeProgram writes a weekday of the hot-water program on the running instance.
func (f *Factory) SetDhwTimeProgram(key semdriver.InstanceKey, ctx context.Context, weekday int, slots []output.MCPTimeProgramSlot) (*output.MCPTimeProgramWriteResult, error) {
	acquired, dispatch, cancel, err := f.writeAcquisition(key, ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	return acquired.SetDhwTimeProgram(dispatch, weekday, slots)
}
