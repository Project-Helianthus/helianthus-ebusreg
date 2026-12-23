package owner

import (
	"context"
	"errors"

	b503 "github.com/Project-Helianthus/helianthus-ebusgo/protocol/vaillant/b503"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
)

const (
	historyKindError     = "error"
	historyKindService   = "service"
	historyCodeDecode    = "decode"
	historyCodeTransport = "transport"
	historyCodeEcho      = "echo"
	historyListDefault   = 5
	historyListMinimum   = 1
	historyListMaximum   = 16
	// historyRecordLength is the length of the category-form record, which carries no index echo.
	historyRecordLength = 8
)

var (
	errHistoryLimit = errors.New("error history limit outside the closed range")
	errHistoryEcho  = errors.New("history returned index mismatch")
)

func readErrorHistory(ctx context.Context, dispatcher *RawFrameDispatcher, target byte, index *uint8) (output.HistoryRead, error) {
	return readStockHistory(ctx, dispatcher, target, historyKindError, index)
}

func readServiceHistory(ctx context.Context, dispatcher *RawFrameDispatcher, target byte, index *uint8) (output.HistoryRead, error) {
	return readStockHistory(ctx, dispatcher, target, historyKindService, index)
}

func readErrorHistoryList(ctx context.Context, dispatcher *RawFrameDispatcher, target byte, limit *int) (output.HistoryList, error) {
	count, err := historyLimit(limit)
	list := output.HistoryList{Kind: historyKindError, Limit: count}
	if err != nil {
		return output.HistoryList{}, err
	}
	for index := 0; index < count; index++ {
		requested := uint8(index)
		read, readErr := readErrorHistory(ctx, dispatcher, target, &requested)
		// A successful read echoes the requested index or is a record without an echo.
		if readErr != nil {
			list.Stop = historyStop(requested, read, readErr)
			return list, readErr
		}
		list.Items = append(list.Items, read)
	}
	return list, nil
}

func historyLimit(limit *int) (int, error) {
	if limit == nil {
		return historyListDefault, nil
	}
	if *limit < historyListMinimum || *limit > historyListMaximum {
		return 0, errHistoryLimit
	}
	return *limit, nil
}

func readStockHistory(ctx context.Context, dispatcher *RawFrameDispatcher, target byte, kind string, index *uint8) (output.HistoryRead, error) {
	read := output.HistoryRead{Kind: kind}
	if index != nil {
		requested := *index
		read.RequestedIndex = &requested
	}
	if ctx == nil {
		ctx = context.Background()
	}
	payload := historyRequest(kind, index)
	response, err := dispatcher.Invoke(ctx, target, payload)
	if err != nil {
		return read, err
	}
	read.Raw = append([]byte(nil), response...)
	// Only an indexed request has the category form (protocols/vaillant/ebus-vaillant-b503.md).
	if index != nil && len(response) == historyRecordLength {
		read.CategoryRecord = true
		return read, nil
	}
	record, decErr := decodeStockHistory(kind, response)
	if decErr != nil {
		read.DecodeError = decErr.Error()
		return read, decErr
	}
	returned := record.Index
	read.ReturnedIndex = &returned
	read.Slots = make([]output.HistorySlot, len(record.Slots))
	for slot := range record.Slots {
		value := record.Slots[slot]
		read.Slots[slot] = output.HistorySlot{Value: value, Empty: value == b503.EmptySlot}
	}
	if index != nil && returned != *index {
		return read, errHistoryEcho
	}
	return read, nil
}

func historyRequest(kind string, index *uint8) []byte {
	var payload []byte
	if kind == historyKindService {
		payload = append([]byte(nil), b503.EncodeServiceHistory()...)
	} else {
		payload = append([]byte(nil), b503.EncodeErrorHistory()...)
	}
	if index != nil {
		payload = append(payload, *index)
	}
	return payload
}

func decodeStockHistory(kind string, payload []byte) (b503.ErrorHistoryRecord, error) {
	if kind == historyKindService {
		return b503.DecodeServiceHistory(payload)
	}
	return b503.DecodeErrorHistory(payload)
}

func historyStop(index uint8, read output.HistoryRead, err error) *output.HistoryStop {
	stop := &output.HistoryStop{
		Index:         index,
		Raw:           append([]byte(nil), read.Raw...),
		ReturnedIndex: cloneHistoryIndex(read.ReturnedIndex),
		Slots:         append([]output.HistorySlot(nil), read.Slots...),
	}
	switch {
	case errors.Is(err, errHistoryEcho):
		stop.Code = historyCodeEcho
		stop.Detail = errHistoryEcho.Error()
		if len(read.Slots) > 0 {
			value := read.Slots[0].Value
			stop.DecodedSlot = &value
		}
	case read.DecodeError != "":
		stop.Code = historyCodeDecode
		stop.Detail = read.DecodeError
	default:
		stop.Code = historyCodeTransport
		stop.Detail = err.Error()
	}
	return stop
}

func cloneHistoryIndex(index *uint8) *uint8 {
	if index == nil {
		return nil
	}
	value := *index
	return &value
}
