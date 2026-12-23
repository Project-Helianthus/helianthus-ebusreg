package owner

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	b503 "github.com/Project-Helianthus/helianthus-ebusgo/protocol/vaillant/b503"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner/b503session"
)

func TestVaillantB503HistoryFlagsStock(t *testing.T) {
	dispatcher, bus, _ := newTestDispatcher(t)
	bus.setResp([2]byte{0x01, 0x01}, historyBody(0, 0x0010))
	bare, err := readErrorHistory(context.Background(), dispatcher, 0x08, nil)
	if err != nil {
		t.Fatal(err)
	}
	bareFrame, ok := bus.lastCall()
	if !ok || !reflect.DeepEqual(bareFrame.Data, b503.EncodeErrorHistory()) {
		t.Fatalf("bare request = %x", bareFrame.Data)
	}
	zero := uint8(0)
	explicit, err := readErrorHistory(context.Background(), dispatcher, 0x08, &zero)
	if err != nil {
		t.Fatal(err)
	}
	explicitFrame, _ := bus.lastCall()
	if reflect.DeepEqual(explicitFrame.Data, bareFrame.Data) {
		t.Fatal("explicit zero matched the bare selector; dropping the index byte would hide the mutation")
	}
	if !reflect.DeepEqual(explicitFrame.Data, append(append([]byte(nil), b503.EncodeErrorHistory()...), 0)) {
		t.Fatalf("explicit zero = %x", explicitFrame.Data)
	}
	if len(bare.Raw) != 11 || len(explicit.Raw) != 11 || bare.CategoryRecord || explicit.CategoryRecord {
		t.Fatalf("stock reads = %+v, %+v", bare, explicit)
	}
	if bare.ReturnedIndex == nil || *bare.ReturnedIndex != 0 || len(bare.Slots) != 5 || bare.Slots[0].Value != 0x0010 || bare.Slots[0].Empty {
		t.Fatalf("bare slots = %+v index %v", bare.Slots, bare.ReturnedIndex)
	}
	if !bare.Slots[1].Empty || bare.Slots[1].Value != b503.EmptySlot {
		t.Fatalf("empty slot = %+v", bare.Slots[1])
	}
	serviceBus := newB503DispatcherMockBus()
	serviceBus.setResp([2]byte{0x01, 0x02}, historyBody(0, 0x0020))
	service := historyDispatcher(t, serviceBus)
	read, err := readServiceHistory(context.Background(), service, 0x08, nil)
	if err != nil {
		t.Fatal(err)
	}
	frame, _ := serviceBus.lastCall()
	if !reflect.DeepEqual(frame.Data, b503.EncodeServiceHistory()) {
		t.Fatalf("service selector = %x", frame.Data)
	}
	indexed := uint8(0)
	if _, err := readServiceHistory(context.Background(), service, 0x08, &indexed); err != nil {
		t.Fatal(err)
	}
	indexedFrame, _ := serviceBus.lastCall()
	if reflect.DeepEqual(indexedFrame.Data, frame.Data) {
		t.Fatal("service index mutation was ignored")
	}
	if read.Kind != historyKindService || read.Slots[0].Value != 0x0020 {
		t.Fatalf("service read = %+v", read)
	}
}

func TestVaillantB503HistoryFlagsLists(t *testing.T) {
	bus := &recordingHistoryBus{respond: echoHistory}
	list, err := readErrorHistoryList(context.Background(), historyDispatcher(t, bus), 0x08, nil)
	if err != nil || list.Limit != historyListDefault || len(list.Items) != historyListDefault || list.Stop != nil {
		t.Fatalf("default list items=%d limit=%d err=%v stop=%+v", len(list.Items), list.Limit, err, list.Stop)
	}
	payloads := bus.payloads()
	if len(payloads) != historyListDefault {
		t.Fatalf("default calls = %d", len(payloads))
	}
	for index, payload := range payloads {
		want := append(append([]byte(nil), b503.EncodeErrorHistory()...), byte(index))
		if !reflect.DeepEqual(payload, want) {
			t.Fatalf("index %d payload = %x", index, payload)
		}
		if list.Items[index].CategoryRecord {
			t.Fatal("stock list item was read as a category record")
		}
	}
	bound := 1
	bus.calls = nil
	bounded, err := readErrorHistoryList(context.Background(), historyDispatcher(t, bus), 0x08, &bound)
	if err != nil || len(bounded.Items) != 1 || len(bus.payloads()) != 1 {
		t.Fatalf("bound list items=%d calls=%d err=%v", len(bounded.Items), len(bus.payloads()), err)
	}
	for _, limit := range []int{0, 17, -1} {
		before := len(bus.payloads())
		_, err := readErrorHistoryList(context.Background(), historyDispatcher(t, bus), 0x08, &limit)
		if !errors.Is(err, errHistoryLimit) || len(bus.payloads()) != before {
			t.Fatalf("limit %d err=%v calls changed", limit, err)
		}
	}
}

func TestVaillantB503HistoryFlagsFailure(t *testing.T) {
	bus := &recordingHistoryBus{respond: func(payload []byte) ([]byte, error) {
		if len(payload) >= 3 && payload[2] == 2 {
			return nil, errors.New("history transport down")
		}
		return historyBody(payload[2], 0x0010), nil
	}}
	list, err := readErrorHistoryList(context.Background(), historyDispatcher(t, bus), 0x08, nil)
	if err == nil || len(list.Items) != 2 || list.Stop == nil || list.Stop.Index != 2 || list.Stop.Code != historyCodeTransport {
		t.Fatalf("failure list items=%d stop=%+v err=%v", len(list.Items), list.Stop, err)
	}
	short := &recordingHistoryBus{respond: func(payload []byte) ([]byte, error) {
		if len(payload) >= 3 && payload[2] == 1 {
			return []byte{0x01}, nil
		}
		return historyBody(payload[2], 0x0011), nil
	}}
	stopped, err := readErrorHistoryList(context.Background(), historyDispatcher(t, short), 0x08, nil)
	if !errors.Is(err, b503.ErrShortPayload) || len(stopped.Items) != 1 || stopped.Stop == nil || stopped.Stop.Code != historyCodeDecode || len(stopped.Stop.Raw) != 1 {
		t.Fatalf("short stop = %+v err=%v", stopped.Stop, err)
	}
	echo := &recordingHistoryBus{respond: func([]byte) ([]byte, error) {
		return historyBody(0, 0x0012), nil
	}}
	mismatched, err := readErrorHistoryList(context.Background(), historyDispatcher(t, echo), 0x08, nil)
	if !errors.Is(err, errHistoryEcho) || len(mismatched.Items) != 1 || mismatched.Stop == nil || mismatched.Stop.Code != historyCodeEcho || mismatched.Stop.Index != 1 {
		t.Fatalf("echo stop = %+v items=%d err=%v", mismatched.Stop, len(mismatched.Items), err)
	}
	if mismatched.Stop.DecodedSlot == nil || *mismatched.Stop.DecodedSlot != 0x0012 || len(mismatched.Stop.Slots) != 5 {
		t.Fatalf("echo evidence = %+v", mismatched.Stop)
	}
}

func TestVaillantB503HistoryFlagsMalformed(t *testing.T) {
	dispatcher, bus, _ := newTestDispatcher(t)
	long := make([]byte, 12)
	bus.setResp([2]byte{0x01, 0x01}, long)
	read, err := readErrorHistory(context.Background(), dispatcher, 0x08, nil)
	if !errors.Is(err, b503.ErrWrongPayloadLen) || !reflect.DeepEqual(read.Raw, long) || len(read.Slots) != 0 || read.CategoryRecord {
		t.Fatalf("long read err=%v read=%+v", err, read)
	}
}

// Each case is one synthetic eight-byte record of the category form.
func TestVaillantB503HistoryRecordEntries(t *testing.T) {
	cell := func(raw byte, state string, value int) native.B503DatePart {
		part := native.B503DatePart{Raw: raw, State: state}
		if value >= 0 {
			decoded := uint64(value)
			part.Value = &decoded
		}
		return part
	}
	code := func(value uint64) *uint64 { return &value }
	replaced := cell(0xff, "replacement", -1)
	for _, tc := range []struct {
		name   string
		record []byte
		state  string
		code   *uint64
		date   *native.B503Date
	}{
		{"absent entry", []byte{0, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, "no_item", nil, nil},
		{"absent marker with another tail", []byte{0, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0}, "", nil, nil},
		{"code only", []byte{1, 0xff, 0xff, 0xff, 0xff, 0xff, 0x34, 0x12}, "code_only", code(0x1234), nil},
		{"code only ignores the time cells", []byte{1, 0x59, 0x23, 0x31, 0x12, 0x99, 0x19, 0x01}, "code_only", code(281), nil},
		{"code with date", []byte{2, 0x59, 0x23, 0x31, 0x12, 0x99, 0x34, 0x12}, "calendar_components", code(0x1234), &native.B503Date{
			Minute: cell(0x59, "candidate", 59), Hour: cell(0x23, "candidate", 23), Day: cell(0x31, "candidate", 31),
			Month: cell(0x12, "candidate", 12), Year: cell(0x99, "candidate", 99),
		}},
		{"out of domain and replaced cells", []byte{2, 0x60, 0x24, 0x00, 0x13, 0xff, 1, 0}, "calendar_components", code(1), &native.B503Date{
			Minute: cell(0x60, "out-of-domain", -1), Hour: cell(0x24, "out-of-domain", -1), Day: cell(0, "out-of-domain", -1),
			Month: cell(0x13, "out-of-domain", -1), Year: replaced,
		}},
		{"unreadable cell", []byte{2, 0x5a, 0x23, 0x31, 0x12, 0x26, 2, 0}, "", code(2), &native.B503Date{
			Minute: cell(0x5a, "missing", -1), Hour: cell(0x23, "candidate", 23), Day: cell(0x31, "candidate", 31),
			Month: cell(0x12, "candidate", 12), Year: cell(0x26, "candidate", 26),
		}},
		{"unnamed marker", []byte{3, 0x59, 0x23, 0x31, 0x12, 0x99, 0x34, 0x12}, "", nil, nil},
	} {
		for _, kind := range []struct {
			name     string
			selector byte
			category native.B503Category
			read     func(*Acquisition, context.Context, byte, *byte) (B503HistoryRecord, *B503ReadError)
		}{
			{"error", 1, native.B503Category{Raw: 1, Grade: "Hypothesis"}, (*Acquisition).ErrorHistoryAt},
			{"service", 2, native.B503Category{Raw: 2, Grade: "Hypothesis", Label: maintenanceLabel()}, (*Acquisition).ServiceHistoryAt},
		} {
			t.Run(tc.name+"/"+kind.name, func(t *testing.T) {
				bus := &recordingHistoryBus{respond: func([]byte) ([]byte, error) { return tc.record, nil }}
				acquired := &Acquisition{dispatcher: historyDispatcher(t, bus)}
				index := byte(7)
				got, readErr := kind.read(acquired, context.Background(), 0x08, &index)
				if readErr != nil {
					t.Fatal(readErr)
				}
				marker := tc.record[0]
				want := B503HistoryRecord{Index: 7, Entry: &native.B503Entry{
					State: tc.state, Category: kind.category, Marker: &marker, Grade: "Hypothesis",
					Code: tc.code, Date: tc.date, RawHex: hex.EncodeToString(tc.record),
				}}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("record = %+v entry %+v, want entry %+v", got, got.Entry, want.Entry)
				}
				if payloads := bus.payloads(); !reflect.DeepEqual(payloads, [][]byte{{1, kind.selector, 7}}) {
					t.Fatalf("requests = %x", payloads)
				}
			})
		}
	}
}

func TestVaillantB503HistoryRecordList(t *testing.T) {
	bus := &recordingHistoryBus{respond: func(payload []byte) ([]byte, error) {
		if payload[2] == 0 {
			return []byte{1, 0xff, 0xff, 0xff, 0xff, 0xff, 0x2a, 0}, nil
		}
		return []byte{0, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, nil
	}}
	acquired := &Acquisition{dispatcher: historyDispatcher(t, bus)}
	limit := 3
	list, readErr := acquired.ErrorsHistoryListWithLimit(context.Background(), 0x08, &limit)
	if readErr != nil || list.Failure != nil || len(list.Records) != limit || len(bus.payloads()) != limit {
		t.Fatalf("list = %+v, error = %v, requests = %x", list, readErr, bus.payloads())
	}
	for index, state := range []string{"code_only", "no_item", "no_item"} {
		if record := list.Records[index]; record.Index != index || record.Entry.State != state || record.Slots != nil {
			t.Fatalf("record %d = %+v entry %+v", index, record, record.Entry)
		}
	}
}

// The category form needs an index, and whether a reply carries an operation echo is not
// established: neither a bare reply of eight bytes nor one of nine bytes is a record.
func TestVaillantB503HistoryRecordNeedsItsRequestAndLength(t *testing.T) {
	index := byte(0)
	for _, tc := range []struct {
		name  string
		index *byte
		reply []byte
	}{
		{"bare request", nil, []byte{0, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}},
		{"nine bytes", &index, []byte{1, 0, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}},
		{"seven bytes", &index, []byte{0, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bus := &recordingHistoryBus{respond: func([]byte) ([]byte, error) { return tc.reply, nil }}
			acquired := &Acquisition{dispatcher: historyDispatcher(t, bus)}
			record, readErr := acquired.ErrorHistoryAt(context.Background(), 0x08, tc.index)
			if readErr == nil || readErr.Code != "DECODE_FAILED" || record.Entry != nil {
				t.Fatalf("record = %+v, error = %v", record, readErr)
			}
		})
	}
}

func TestVaillantB503SlotEntries(t *testing.T) {
	empty := []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	occupied := []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0, 0}
	for _, tc := range []struct {
		name  string
		slots []byte
		state string
	}{{"empty", empty, "no_item"}, {"last slot occupied by code zero", occupied, "code_only"}} {
		t.Run(tc.name, func(t *testing.T) {
			bus := &recordingHistoryBus{respond: func(payload []byte) ([]byte, error) {
				if payload[0] == 0 {
					return tc.slots, nil
				}
				return append([]byte{payload[2]}, tc.slots...), nil
			}}
			acquired := &Acquisition{dispatcher: historyDispatcher(t, bus)}
			index := byte(4)
			failures := native.B503Category{Raw: 1, Grade: "Hypothesis"}
			maintenance := native.B503Category{Raw: 2, Grade: "Hypothesis", Label: maintenanceLabel()}

			current, readErr := acquired.ErrorsGet(context.Background(), 0x08)
			if want := (&native.B503Entry{State: tc.state, Category: failures}); readErr != nil || !reflect.DeepEqual(current.Entry, want) {
				t.Fatalf("current entry = %+v, error = %v", current.Entry, readErr)
			}
			history, readErr := acquired.ErrorHistoryAt(context.Background(), 0x08, &index)
			if want := (&native.B503Entry{State: tc.state, Category: failures}); readErr != nil || !reflect.DeepEqual(history.Entry, want) {
				t.Fatalf("history entry = %+v, error = %v", history.Entry, readErr)
			}
			history, readErr = acquired.ServiceHistoryAt(context.Background(), 0x08, &index)
			if want := (&native.B503Entry{State: tc.state, Category: maintenance}); readErr != nil || !reflect.DeepEqual(history.Entry, want) {
				t.Fatalf("service entry = %+v, error = %v", history.Entry, readErr)
			}
			service, readErr := acquired.ServiceCurrentGet(context.Background(), 0x08)
			if readErr != nil || service.Entry != nil {
				t.Fatalf("current service entry = %+v, error = %v", service.Entry, readErr)
			}
		})
	}
}

func maintenanceLabel() *string {
	label := "predictive maintenance"
	return &label
}

func historyBody(index byte, first uint16) []byte {
	body := []byte{index, byte(first), byte(first >> 8)}
	for slot := 0; slot < 4; slot++ {
		body = append(body, 0xFF, 0xFF)
	}
	return body
}

func echoHistory(payload []byte) ([]byte, error) {
	index := byte(0)
	if len(payload) >= 3 {
		index = payload[2]
	}
	return historyBody(index, 0x0010), nil
}

func historyDispatcher(t *testing.T, bus b503Bus) *RawFrameDispatcher {
	t.Helper()
	manager := b503session.New(
		b503session.TransportKey{AdapterInstanceID: "test", TransportEpoch: 1},
		30*time.Second,
		func(context.Context) (b503session.TransportKey, error) {
			return b503session.TransportKey{}, b503session.ErrTransportDown
		},
	)
	var readMu sync.Mutex
	return NewRawFrameDispatcher(bus, adapterSource, &readMu, manager, time.Second)
}

type recordingHistoryBus struct {
	mu      sync.Mutex
	calls   [][]byte
	respond func([]byte) ([]byte, error)
}

func (b *recordingHistoryBus) Send(ctx context.Context, frame protocol.Frame) (*protocol.Frame, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b.mu.Lock()
	b.calls = append(b.calls, append([]byte(nil), frame.Data...))
	respond := b.respond
	b.mu.Unlock()
	if respond == nil {
		return &protocol.Frame{}, nil
	}
	data, err := respond(frame.Data)
	if err != nil {
		return nil, err
	}
	return &protocol.Frame{Data: data}, nil
}

func (b *recordingHistoryBus) payloads() [][]byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([][]byte, len(b.calls))
	for i, call := range b.calls {
		out[i] = append([]byte(nil), call...)
	}
	return out
}

func cloneJSON[T any](t *testing.T, value T) T {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func mutateOptionalOctet(current *uint8) *uint8 {
	if current == nil {
		value := uint8(0)
		return &value
	}
	value := *current + 1
	return &value
}

func mutateOptionalWide(current *uint16) *uint16 {
	if current == nil {
		value := uint16(0)
		return &value
	}
	value := *current + 1
	return &value
}

func mutateString(current *string) *string {
	value := "absent"
	if current != nil && *current == value {
		value = "other-absent"
	}
	return &value
}
