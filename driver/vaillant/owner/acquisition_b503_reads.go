package owner

import (
	"context"
	"errors"
	"fmt"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol/vaillant/b503"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner/b503session"
)

// B503Current contains the current slots and the first occupied slot.
type B503Current struct {
	FirstActiveError *int
	Slots            []*int
	// Entry says what the current error entry holds. A current service read has none.
	Entry *native.B503Entry
}

// B503HistoryRecord contains the returned index, its decoded slots and what the entry holds.
// A record with a marker has no slots and no index echo: its index is the requested one.
type B503HistoryRecord struct {
	Index            int
	FirstActiveError *int
	Slots            []*int
	Entry            *native.B503Entry
}

// B503HistoryFailure describes where a history list stopped.
type B503HistoryFailure struct {
	Index   int
	Code    string
	Message string
}

// B503HistoryList contains the records read before the first failure, if any.
type B503HistoryList struct {
	Records []B503HistoryRecord
	Failure *B503HistoryFailure
}

// B503ReadError carries the operation's public error code and message.
type B503ReadError struct {
	Code    string
	Message string
}

// Error returns the public error message.
func (e *B503ReadError) Error() string { return e.Message }

// ErrorsGet reads the current error slots.
func (a *Acquisition) ErrorsGet(ctx context.Context, target byte) (B503Current, *B503ReadError) {
	payload := b503.EncodeCurrentError()
	current, err := a.readB503Current(ctx, target, payload, b503.DecodeCurrentError)
	if err == nil {
		entry := native.InterpretB503Slots(payload[1], current.FirstActiveError != nil)
		current.Entry = &entry
	}
	return current, err
}

// ServiceCurrentGet reads the current service slots.
func (a *Acquisition) ServiceCurrentGet(ctx context.Context, target byte) (B503Current, *B503ReadError) {
	return a.readB503Current(ctx, target, b503.EncodeCurrentService(), b503.DecodeCurrentService)
}

func (a *Acquisition) readB503Current(ctx context.Context, target byte, payload []byte, decode func([]byte) (b503.ErrorSlots, error)) (B503Current, *B503ReadError) {
	response, err := a.Invoke(ctx, target, payload)
	if err != nil {
		return B503Current{}, b503OperationError(err)
	}
	decoded, err := decode(response)
	if err != nil {
		return B503Current{}, b503ReadError("DECODE_FAILED", err)
	}
	slots := make([]*int, len(decoded.Slots))
	for index, value := range decoded.Slots {
		if value != b503.EmptySlot {
			slot := int(value)
			slots[index] = &slot
		}
	}
	first, present := decoded.FirstActive()
	result := B503Current{Slots: slots}
	if present {
		value := int(first)
		result.FirstActiveError = &value
	}
	return result, nil
}

// ErrorHistory reads the error history record selected by the device.
func (a *Acquisition) ErrorHistory(ctx context.Context, target byte) (B503HistoryRecord, *B503ReadError) {
	return a.ErrorHistoryAt(ctx, target, nil)
}

// ErrorHistoryAt reads a single error history record with an optional index.
func (a *Acquisition) ErrorHistoryAt(ctx context.Context, target byte, index *byte) (B503HistoryRecord, *B503ReadError) {
	read, err := readErrorHistory(ctx, a.dispatcher, target, index)
	return b503HistoryResult(read, err)
}

// ServiceHistory reads the service history record selected by the device.
func (a *Acquisition) ServiceHistory(ctx context.Context, target byte) (B503HistoryRecord, *B503ReadError) {
	return a.ServiceHistoryAt(ctx, target, nil)
}

// ServiceHistoryAt reads a single service history record with an optional index.
func (a *Acquisition) ServiceHistoryAt(ctx context.Context, target byte, index *byte) (B503HistoryRecord, *B503ReadError) {
	read, err := readServiceHistory(ctx, a.dispatcher, target, index)
	return b503HistoryResult(read, err)
}

// ErrorsHistoryList reads the default number of error history records in index order.
func (a *Acquisition) ErrorsHistoryList(ctx context.Context, target byte) (B503HistoryList, *B503ReadError) {
	return a.ErrorsHistoryListWithLimit(ctx, target, nil)
}

// ErrorsHistoryListWithLimit reads the requested number of error history records in index order.
func (a *Acquisition) ErrorsHistoryListWithLimit(ctx context.Context, target byte, limit *int) (B503HistoryList, *B503ReadError) {
	list, err := readErrorHistoryList(ctx, a.dispatcher, target, limit)
	if errors.Is(err, errHistoryLimit) {
		return B503HistoryList{}, b503ReadError("INVALID_ARGUMENT", fmt.Errorf("limit must be between %d and %d", historyListMinimum, historyListMaximum))
	}
	result := B503HistoryList{Records: make([]B503HistoryRecord, 0, len(list.Items))}
	for _, read := range list.Items {
		result.Records = append(result.Records, b503HistoryRecord(read))
	}
	if stop := list.Stop; stop != nil {
		failure := &B503HistoryFailure{Index: int(stop.Index), Message: stop.Detail}
		switch stop.Code {
		case historyCodeEcho:
			failure.Code = "DECODE_FAILED"
			failure.Message = fmt.Sprintf("requested history index %d, device echoed %d", stop.Index, *stop.ReturnedIndex)
		case historyCodeDecode:
			failure.Code = "DECODE_FAILED"
		default:
			failure.Code = b503OperationError(err).Code
		}
		result.Failure = failure
	}
	return result, nil
}

func b503HistoryResult(read output.HistoryRead, err error) (B503HistoryRecord, *B503ReadError) {
	if read.DecodeError != "" {
		return B503HistoryRecord{}, b503ReadError("DECODE_FAILED", err)
	}
	// A single record exposes the decoded index. An ordered list requires an exact echo.
	if err != nil && !errors.Is(err, errHistoryEcho) {
		return B503HistoryRecord{}, b503OperationError(err)
	}
	return b503HistoryRecord(read), nil
}

func b503HistoryRecord(read output.HistoryRead) B503HistoryRecord {
	// The second request byte is the category.
	category := historyRequest(read.Kind, nil)[1]
	if read.CategoryRecord {
		entry := native.InterpretB503HistoryRecord(category, read.Raw)
		return B503HistoryRecord{Index: int(*read.RequestedIndex), Entry: &entry}
	}
	record := B503HistoryRecord{Index: int(*read.ReturnedIndex), Slots: make([]*int, len(read.Slots))}
	for index, slot := range read.Slots {
		if !slot.Empty {
			value := int(slot.Value)
			record.Slots[index] = &value
			if record.FirstActiveError == nil {
				first := value
				record.FirstActiveError = &first
			}
		}
	}
	entry := native.InterpretB503Slots(category, record.FirstActiveError != nil)
	record.Entry = &entry
	return record
}

func b503OperationError(err error) *B503ReadError {
	switch {
	case errors.Is(err, b503session.ErrTransportDown):
		return b503ReadError("TRANSPORT_DOWN", nil)
	case errors.Is(err, b503session.ErrSessionBusy),
		errors.Is(err, b503session.ErrWrongToken),
		errors.Is(err, b503session.ErrTargetMismatch):
		return b503ReadError("SESSION_BUSY", nil)
	case errors.Is(err, b503session.ErrCleanupPending):
		return b503ReadError("UNKNOWN", nil)
	case errors.Is(err, b503session.ErrNotActive):
		return b503ReadError("SESSION_BUSY", nil)
	default:
		return b503ReadError("UPSTREAM_RPC_FAILED", err)
	}
}

func b503ReadError(code string, detail error) *B503ReadError {
	message := "b503mcp: " + code
	if detail != nil {
		message += ": " + detail.Error()
	}
	return &B503ReadError{Code: code, Message: message}
}
