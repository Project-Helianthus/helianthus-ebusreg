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

// SetZoneTimeProgram writes a weekday of the heating or cooling program of a zone
// on the running instance. kind is "heating" or "cooling". Both temperatures are
// written in tenths of a degree Celsius; that scale is confirmed for heating, and
// for cooling it is the one the driver reads with.
func (f *Factory) SetZoneTimeProgram(key semdriver.InstanceKey, ctx context.Context, kind string, zone, weekday int, slots []output.MCPTimeProgramSlot) (*output.MCPTimeProgramWriteResult, error) {
	acquired, dispatch, cancel, err := f.writeAcquisition(key, ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	return acquired.SetZoneTimeProgram(dispatch, kind, zone, weekday, slots)
}

// SetDhwTimeProgram writes a weekday of the hot-water program on the running instance.
func (f *Factory) SetDhwTimeProgram(key semdriver.InstanceKey, ctx context.Context, weekday int, slots []output.MCPTimeProgramSlot) (*output.MCPTimeProgramWriteResult, error) {
	return f.writeDayProgram(key, ctx, weekday, slots, (*owner.Acquisition).SetDhwTimeProgram)
}

// SetCirculationTimeProgram writes a weekday of the circulation pump program on the running instance.
func (f *Factory) SetCirculationTimeProgram(key semdriver.InstanceKey, ctx context.Context, weekday int, slots []output.MCPTimeProgramSlot) (*output.MCPTimeProgramWriteResult, error) {
	return f.writeDayProgram(key, ctx, weekday, slots, (*owner.Acquisition).SetCirculationTimeProgram)
}

// SetSilentTimeProgram writes a weekday of the silent mode program on the running instance.
func (f *Factory) SetSilentTimeProgram(key semdriver.InstanceKey, ctx context.Context, weekday int, slots []output.MCPTimeProgramSlot) (*output.MCPTimeProgramWriteResult, error) {
	return f.writeDayProgram(key, ctx, weekday, slots, (*owner.Acquisition).SetSilentTimeProgram)
}

// writeDayProgram runs the write of a program that belongs to no zone.
func (f *Factory) writeDayProgram(key semdriver.InstanceKey, ctx context.Context, weekday int, slots []output.MCPTimeProgramSlot,
	write func(*owner.Acquisition, context.Context, int, []output.MCPTimeProgramSlot) (*output.MCPTimeProgramWriteResult, error),
) (*output.MCPTimeProgramWriteResult, error) {
	acquired, dispatch, cancel, err := f.writeAcquisition(key, ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	return write(acquired, dispatch, weekday, slots)
}
