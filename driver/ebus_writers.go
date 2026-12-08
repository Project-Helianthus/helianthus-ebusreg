package driver

import (
	"context"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// SetBoilerConfig writes one boiler configuration field on the running instance.
func (f *Factory) SetBoilerConfig(key semdriver.InstanceKey, ctx context.Context, fieldName, rawValue string) (owner.ConfigWriteResult, error) {
	acquired, dispatch, cancel, err := f.admittedAcquisition(key, ctx)
	if err != nil {
		return owner.ConfigWriteResult{}, err
	}
	defer cancel()
	return acquired.SetBoilerConfig(dispatch, fieldName, rawValue), nil
}

// SetSystemConfig writes one system configuration field on the running instance.
func (f *Factory) SetSystemConfig(key semdriver.InstanceKey, ctx context.Context, fieldName, rawValue string) (owner.ConfigWriteResult, error) {
	acquired, dispatch, cancel, err := f.admittedAcquisition(key, ctx)
	if err != nil {
		return owner.ConfigWriteResult{}, err
	}
	defer cancel()
	return acquired.SetSystemConfig(dispatch, fieldName, rawValue), nil
}

// SetZoneTimeProgram writes a weekday of a zone heating program on the running instance.
func (f *Factory) SetZoneTimeProgram(key semdriver.InstanceKey, ctx context.Context, zone, weekday int, slots []output.MCPTimeProgramSlot) (*output.MCPTimeProgramWriteResult, error) {
	acquired, dispatch, cancel, err := f.admittedAcquisition(key, ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	return acquired.SetZoneTimeProgram(dispatch, zone, weekday, slots)
}

// SetDhwTimeProgram writes a weekday of the hot-water program on the running instance.
func (f *Factory) SetDhwTimeProgram(key semdriver.InstanceKey, ctx context.Context, weekday int, slots []output.MCPTimeProgramSlot) (*output.MCPTimeProgramWriteResult, error) {
	acquired, dispatch, cancel, err := f.admittedAcquisition(key, ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	return acquired.SetDhwTimeProgram(dispatch, weekday, slots)
}
