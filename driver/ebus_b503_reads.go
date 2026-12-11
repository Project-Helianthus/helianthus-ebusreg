package driver

import (
	"context"

	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// ErrorsGet reads the target's current error slots on the running instance.
func (f *Factory) ErrorsGet(key string, ctx context.Context, target byte) (B503Current, *B503ReadError) {
	acquired, err := f.runningAcquisition(semdriver.InstanceKey(key))
	if err != nil {
		return B503Current{}, &B503ReadError{Message: err.Error()}
	}
	return acquired.ErrorsGet(ctx, target)
}

// ServiceCurrentGet reads the target's current service slots on the running instance.
func (f *Factory) ServiceCurrentGet(key string, ctx context.Context, target byte) (B503Current, *B503ReadError) {
	acquired, err := f.runningAcquisition(semdriver.InstanceKey(key))
	if err != nil {
		return B503Current{}, &B503ReadError{Message: err.Error()}
	}
	return acquired.ServiceCurrentGet(ctx, target)
}

// ErrorHistory reads the target's device-selected error history record.
func (f *Factory) ErrorHistory(key string, ctx context.Context, target byte) (B503HistoryRecord, *B503ReadError) {
	return f.ErrorHistoryAt(key, ctx, target, nil)
}

// ErrorHistoryAt reads the error history at index. A nil index lets the device select the record.
func (f *Factory) ErrorHistoryAt(key string, ctx context.Context, target byte, index *byte) (B503HistoryRecord, *B503ReadError) {
	acquired, err := f.runningAcquisition(semdriver.InstanceKey(key))
	if err != nil {
		return B503HistoryRecord{}, &B503ReadError{Message: err.Error()}
	}
	return acquired.ErrorHistoryAt(ctx, target, index)
}

// ServiceHistory reads the target's device-selected service history record.
func (f *Factory) ServiceHistory(key string, ctx context.Context, target byte) (B503HistoryRecord, *B503ReadError) {
	return f.ServiceHistoryAt(key, ctx, target, nil)
}

// ServiceHistoryAt reads the service history at index. A nil index lets the device select the record.
func (f *Factory) ServiceHistoryAt(key string, ctx context.Context, target byte, index *byte) (B503HistoryRecord, *B503ReadError) {
	acquired, err := f.runningAcquisition(semdriver.InstanceKey(key))
	if err != nil {
		return B503HistoryRecord{}, &B503ReadError{Message: err.Error()}
	}
	return acquired.ServiceHistoryAt(ctx, target, index)
}

// ErrorsHistoryList reads the target's default error history list.
func (f *Factory) ErrorsHistoryList(key string, ctx context.Context, target byte) (B503HistoryList, *B503ReadError) {
	return f.ErrorsHistoryListWithLimit(key, ctx, target, nil)
}

// ErrorsHistoryListWithLimit reads indexes in order, stopping at the first failure. A nil limit uses the default.
func (f *Factory) ErrorsHistoryListWithLimit(key string, ctx context.Context, target byte, limit *int) (B503HistoryList, *B503ReadError) {
	acquired, err := f.runningAcquisition(semdriver.InstanceKey(key))
	if err != nil {
		return B503HistoryList{}, &B503ReadError{Message: err.Error()}
	}
	return acquired.ErrorsHistoryListWithLimit(ctx, target, limit)
}
