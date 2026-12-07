package driver

import (
	"context"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// ErrorsGet reads the target's current error slots on the running instance.
func (f *Factory) ErrorsGet(key string, ctx context.Context, target byte) (owner.B503Current, *owner.B503ReadError) {
	acquired, err := f.runningAcquisition(semdriver.InstanceKey(key))
	if err != nil {
		return owner.B503Current{}, &owner.B503ReadError{Message: err.Error()}
	}
	return acquired.ErrorsGet(ctx, target)
}

// ServiceCurrentGet reads the target's current service slots on the running instance.
func (f *Factory) ServiceCurrentGet(key string, ctx context.Context, target byte) (owner.B503Current, *owner.B503ReadError) {
	acquired, err := f.runningAcquisition(semdriver.InstanceKey(key))
	if err != nil {
		return owner.B503Current{}, &owner.B503ReadError{Message: err.Error()}
	}
	return acquired.ServiceCurrentGet(ctx, target)
}

// ErrorHistory reads the target's device-selected error history record.
func (f *Factory) ErrorHistory(key string, ctx context.Context, target byte) (owner.B503HistoryRecord, *owner.B503ReadError) {
	acquired, err := f.runningAcquisition(semdriver.InstanceKey(key))
	if err != nil {
		return owner.B503HistoryRecord{}, &owner.B503ReadError{Message: err.Error()}
	}
	return acquired.ErrorHistory(ctx, target)
}

// ServiceHistory reads the target's device-selected service history record.
func (f *Factory) ServiceHistory(key string, ctx context.Context, target byte) (owner.B503HistoryRecord, *owner.B503ReadError) {
	acquired, err := f.runningAcquisition(semdriver.InstanceKey(key))
	if err != nil {
		return owner.B503HistoryRecord{}, &owner.B503ReadError{Message: err.Error()}
	}
	return acquired.ServiceHistory(ctx, target)
}

// ErrorsHistoryList reads the target's default error history list.
func (f *Factory) ErrorsHistoryList(key string, ctx context.Context, target byte) (owner.B503HistoryList, *owner.B503ReadError) {
	acquired, err := f.runningAcquisition(semdriver.InstanceKey(key))
	if err != nil {
		return owner.B503HistoryList{}, &owner.B503ReadError{Message: err.Error()}
	}
	return acquired.ErrorsHistoryList(ctx, target)
}
