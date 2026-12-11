package owner

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner/b503session"
)

func TestAcquisitionB503ReadsUseFixedFramesAndPreserveSlots(t *testing.T) {
	dispatcher, bus, _ := newTestDispatcher(t)
	acquired := &Acquisition{dispatcher: dispatcher}
	ctx := context.Background()
	const target = 0x15
	bus.setResp([2]byte{0, 1}, []byte{0xff, 0xff, 0x34, 0x12, 0, 0, 0xff, 0xff, 7, 0})
	bus.setResp([2]byte{0, 2}, []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff})
	bus.setResp([2]byte{1, 1}, []byte{9, 0xff, 0xff, 0xcd, 0xab, 1, 0, 0xff, 0xff, 2, 0})
	bus.setResp([2]byte{1, 2}, []byte{3, 5, 0, 0xff, 0xff, 0xff, 0xff, 6, 0, 0xff, 0xff})
	bus.onSend = func(frame protocol.Frame, _ *b503DispatcherMockBus) {
		if frame.FrameType != protocol.FrameTypeInitiatorTarget {
			t.Errorf("frame type = %v, want initiator to target", frame.FrameType)
		}
	}

	current, readErr := acquired.ErrorsGet(ctx, target)
	assertB503Slots(t, current, readErr, []int{-1, 0x1234, 0, -1, 7}, 0x1234)
	current, readErr = acquired.ServiceCurrentGet(ctx, target)
	assertB503Slots(t, current, readErr, []int{-1, -1, -1, -1, -1}, -1)
	history, readErr := acquired.ErrorHistory(ctx, target)
	if history.Index != 9 {
		t.Errorf("error history index = %d, want 9", history.Index)
	}
	assertB503Slots(t, B503Current{Slots: history.Slots, FirstActiveError: history.FirstActiveError}, readErr, []int{-1, 0xabcd, 1, -1, 2}, 0xabcd)
	history, readErr = acquired.ServiceHistory(ctx, target)
	if history.Index != 3 {
		t.Errorf("service history index = %d, want 3", history.Index)
	}
	assertB503Slots(t, B503Current{Slots: history.Slots, FirstActiveError: history.FirstActiveError}, readErr, []int{5, -1, -1, 6, -1}, 5)

	want := []protocol.Frame{
		{Source: adapterSource, Target: target, Primary: 0xb5, Secondary: 3, Data: []byte{0, 1}},
		{Source: adapterSource, Target: target, Primary: 0xb5, Secondary: 3, Data: []byte{0, 2}},
		{Source: adapterSource, Target: target, Primary: 0xb5, Secondary: 3, Data: []byte{1, 1}},
		{Source: adapterSource, Target: target, Primary: 0xb5, Secondary: 3, Data: []byte{1, 2}},
	}
	if !reflect.DeepEqual(bus.calls, want) {
		t.Fatalf("frames = %+v, want %+v", bus.calls, want)
	}
}

func TestAcquisitionB503SingleHistoryReportsTheDecodedIndex(t *testing.T) {
	dispatcher, bus, _ := newTestDispatcher(t)
	acquired := &Acquisition{dispatcher: dispatcher}
	ctx := context.Background()
	index := byte(0)
	bus.setResp([2]byte{1, 1}, historyBody(9, 41))
	bus.setResp([2]byte{1, 2}, historyBody(3, 42))

	record, err := acquired.ErrorHistoryAt(ctx, 0x15, &index)
	if record.Index != 9 {
		t.Errorf("returned error history index = %d, want 9", record.Index)
	}
	assertB503Slots(t, B503Current{Slots: record.Slots, FirstActiveError: record.FirstActiveError}, err, []int{41, -1, -1, -1, -1}, 41)
	record, err = acquired.ServiceHistoryAt(ctx, 0x08, &index)
	if record.Index != 3 {
		t.Errorf("returned service history index = %d, want 3", record.Index)
	}
	assertB503Slots(t, B503Current{Slots: record.Slots, FirstActiveError: record.FirstActiveError}, err, []int{42, -1, -1, -1, -1}, 42)

	want := []protocol.Frame{
		{Source: adapterSource, Target: 0x15, Primary: 0xb5, Secondary: 3, Data: []byte{1, 1, 0}},
		{Source: adapterSource, Target: 0x08, Primary: 0xb5, Secondary: 3, Data: []byte{1, 2, 0}},
	}
	if !reflect.DeepEqual(bus.calls, want) {
		t.Fatalf("frames = %+v, want %+v", bus.calls, want)
	}
}

func TestAcquisitionB503HistoryListStopsAtFirstFailure(t *testing.T) {
	for _, tc := range []struct {
		name        string
		index       int
		reply       []byte
		busErr      error
		wantCode    string
		wantMessage string
	}{
		{name: "default count", index: 5},
		{name: "transport loss", index: 1, busErr: errors.New("ebus: transport closed"),
			wantCode: "TRANSPORT_DOWN", wantMessage: "b503dispatcher: transport down: ebus: transport closed\nb503session: transport currently disconnected"},
		{name: "negative acknowledgement", index: 2, busErr: ebuserrors.ErrNACK,
			wantCode: "UPSTREAM_RPC_FAILED", wantMessage: "b503dispatcher: upstream rpc failed: " + ebuserrors.ErrNACK.Error()},
		{name: "short reply", index: 1, reply: []byte{1},
			wantCode: "DECODE_FAILED", wantMessage: "b503: payload shorter than required for selector: Errorhistory wants 11 bytes, got 1"},
		{name: "wrong echo", index: 3, reply: historyBody(9, 70),
			wantCode: "DECODE_FAILED", wantMessage: "requested history index 3, device echoed 9"},
		{name: "first reply fails", index: 0, reply: []byte{0},
			wantCode: "DECODE_FAILED", wantMessage: "b503: payload shorter than required for selector: Errorhistory wants 11 bytes, got 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bus := &recordingHistoryBus{respond: func(payload []byte) ([]byte, error) {
				if len(payload) != 3 {
					t.Fatalf("indexed history payload = %x", payload)
				}
				if int(payload[2]) == tc.index {
					return tc.reply, tc.busErr
				}
				return historyBody(payload[2], uint16(payload[2])+30), nil
			}}
			acquired := &Acquisition{dispatcher: historyDispatcher(t, bus)}
			got, err := acquired.ErrorsHistoryList(context.Background(), 0x15)
			if err != nil || got.Records == nil || len(got.Records) != tc.index {
				t.Fatalf("records = %+v, error = %v, want %d records and no operation error", got, err, tc.index)
			}
			var wantFailure *B503HistoryFailure
			if tc.wantCode != "" {
				wantFailure = &B503HistoryFailure{Index: tc.index, Code: tc.wantCode, Message: tc.wantMessage}
			}
			if !reflect.DeepEqual(got.Failure, wantFailure) {
				t.Fatalf("failure = %+v, want %+v", got.Failure, wantFailure)
			}
			var wantPayloads [][]byte
			for index, record := range got.Records {
				if record.Index != index {
					t.Fatalf("record %d has index %d", index, record.Index)
				}
				assertB503Slots(t, B503Current{Slots: record.Slots, FirstActiveError: record.FirstActiveError}, nil, []int{30 + index, -1, -1, -1, -1}, 30+index)
				wantPayloads = append(wantPayloads, []byte{1, 1, byte(index)})
			}
			if wantFailure != nil {
				wantPayloads = append(wantPayloads, []byte{1, 1, byte(tc.index)})
			}
			if frames := bus.payloads(); !reflect.DeepEqual(frames, wantPayloads) {
				t.Fatalf("history requests = %x, want %x", frames, wantPayloads)
			}
		})
	}
}

func TestAcquisitionB503ReadClassifiesDispatcherOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		wireErr  error
		stale    bool
		canceled bool
		want     string
	}{
		{name: "cold boot", wireErr: errors.New("no reply"), want: "UPSTREAM_RPC_FAILED"},
		{name: "disconnected", wireErr: errors.New("ebus: transport closed"), want: "TRANSPORT_DOWN"},
		{name: "canceled", canceled: true, want: "UPSTREAM_RPC_FAILED"},
		{name: "negative acknowledgement", wireErr: ebuserrors.ErrNACK, want: "UPSTREAM_RPC_FAILED"},
		{name: "CRC failure", wireErr: ebuserrors.ErrCRCMismatch, want: "UPSTREAM_RPC_FAILED"},
		{name: "stale reply", stale: true, want: "UPSTREAM_RPC_FAILED"},
		{name: "malformed reply", want: "DECODE_FAILED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dispatcher, bus, manager := newTestDispatcher(t)
			acquired := &Acquisition{dispatcher: dispatcher}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.canceled {
				cancel()
			}
			if tc.stale {
				bus.onSend = func(protocol.Frame, *b503DispatcherMockBus) {
					manager.OnEpochAdvance(ctx, manager.DispatchEpoch()+1)
				}
			}
			for _, selector := range [][2]byte{{0, 1}, {0, 2}, {1, 1}, {1, 2}} {
				bus.setResp(selector, []byte{1})
				if tc.stale {
					bus.setResp(selector, make([]byte, 10+int(selector[0])))
				}
				if tc.wireErr != nil {
					bus.setErr(selector, tc.wireErr)
				}
			}
			_, currentErr := acquired.ErrorsGet(ctx, 0x15)
			_, serviceErr := acquired.ServiceCurrentGet(ctx, 0x15)
			_, historyErr := acquired.ErrorHistory(ctx, 0x15)
			_, serviceHistoryErr := acquired.ServiceHistory(ctx, 0x15)
			decoders := []string{"Currenterror wants 10", "Currentservice wants 10", "Errorhistory wants 11", "Servicehistory wants 11"}
			for index, got := range []*B503ReadError{currentErr, serviceErr, historyErr, serviceHistoryErr} {
				if got == nil || got.Code != tc.want {
					t.Errorf("read %d error = %+v, want %s", index, got, tc.want)
				} else if tc.want == "DECODE_FAILED" {
					want := "b503mcp: DECODE_FAILED: b503: payload shorter than required for selector: " + decoders[index] + " bytes, got 1"
					if got.Error() != want {
						t.Errorf("read %d error message = %q, want %q", index, got.Error(), want)
					}
				}
			}
			wantCalls := 4
			if tc.canceled {
				wantCalls = 0
			}
			if calls := bus.callCount(); calls != wantCalls {
				t.Fatalf("bus calls = %d, want %d", calls, wantCalls)
			}
		})
	}
}

func TestB503OperationErrorNormalizesSessionErrors(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code string
	}{
		{b503session.ErrTransportDown, "TRANSPORT_DOWN"},
		{b503session.ErrCleanupPending, "UNKNOWN"},
		{b503session.ErrSessionBusy, "SESSION_BUSY"},
		{b503session.ErrWrongToken, "SESSION_BUSY"},
		{b503session.ErrTargetMismatch, "SESSION_BUSY"},
		{b503session.ErrNotActive, "SESSION_BUSY"},
		{errors.Join(b503session.ErrCleanupPending, b503session.ErrNotActive), "UNKNOWN"},
	} {
		if got := b503OperationError(fmt.Errorf("dispatch: %w", tc.err)); got.Code != tc.code || got.Error() != "b503mcp: "+tc.code {
			t.Errorf("%v classified as %+v, want %s", tc.err, got, tc.code)
		}
	}
}

func assertB503Slots(t *testing.T, got B503Current, err *B503ReadError, wantSlots []int, wantFirst int) {
	t.Helper()
	if err != nil || len(got.Slots) != len(wantSlots) {
		t.Fatalf("current = %+v, error = %v, want %d slots", got, err, len(wantSlots))
	}
	for index, slot := range got.Slots {
		if b503TestSlot(slot) != wantSlots[index] {
			t.Errorf("slot %d = %d, want %d", index, b503TestSlot(slot), wantSlots[index])
		}
	}
	if b503TestSlot(got.FirstActiveError) != wantFirst {
		t.Errorf("first active = %d, want %d", b503TestSlot(got.FirstActiveError), wantFirst)
	}
}

func b503TestSlot(value *int) int {
	if value == nil {
		return -1
	}
	return *value
}
