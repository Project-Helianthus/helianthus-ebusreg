package owner

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
)

type explorerRecorder struct {
	mu     sync.Mutex
	frames []protocol.Frame
	reply  func(protocol.Frame) (*protocol.Frame, error)
}

func (r *explorerRecorder) send(_ context.Context, frame protocol.Frame) (*protocol.Frame, error) {
	frame.Data = append([]byte{}, frame.Data...)
	r.mu.Lock()
	r.frames = append(r.frames, frame)
	reply := r.reply
	r.mu.Unlock()
	if reply == nil {
		return &protocol.Frame{Data: []byte{0xAA}}, nil
	}
	return reply(frame)
}

func (r *explorerRecorder) sent() []protocol.Frame {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]protocol.Frame(nil), r.frames...)
}

func newExplorerAcquisition(t *testing.T, source, companion byte) (*Acquisition, *explorerRecorder) {
	t.Helper()
	acquired := NewAcquisition(Config{}, Substrate{})
	acquired.Admit(source, companion)
	recorder := &explorerRecorder{}
	acquired.poller.sendFrameFn = recorder.send
	return acquired, recorder
}

func admittedDispatch(t *testing.T, acquired *Acquisition, caller context.Context) context.Context {
	t.Helper()
	dispatch, cancel := acquired.AdmissionContext(caller)
	if dispatch == nil {
		t.Fatal("no admission")
	}
	t.Cleanup(cancel)
	return dispatch
}

type explorerCall struct {
	kind                                    string
	source, target, opcode, group, instance byte
	addr                                    uint16
}

func (c explorerCall) run(a *Acquisition, ctx context.Context) ([]byte, error) {
	switch c.kind {
	case "group":
		return a.ExplorerB524GroupDescriptor(ctx, c.source, c.target, c.opcode, c.group)
	case "instance":
		return a.ExplorerB524Instance(ctx, c.source, c.target, c.opcode, c.group, c.instance)
	case "register":
		return a.ExplorerB524Register(ctx, c.source, c.target, c.opcode, c.group, c.instance, c.addr)
	default:
		return a.ExplorerB509Register(ctx, c.source, c.target, c.opcode, c.addr)
	}
}

func TestExplorerReadsSendTheExistingRequestRepresentations(t *testing.T) {
	for _, tc := range []struct {
		name string
		call explorerCall
		want protocol.Frame
	}{
		{"group descriptor", explorerCall{kind: "group", target: 0x15, opcode: 0x02, group: 0x0B},
			protocol.Frame{FrameType: protocol.FrameTypeInitiatorTarget, Source: 0x31, Target: 0x15, Primary: 0xB5, Secondary: 0x24, Data: []byte{0x02, 0x00, 0x0B, 0x00, 0x00, 0x00}}},
		{"group descriptor remote profile", explorerCall{kind: "group", source: 0x31, target: 0x08, opcode: 0x06, group: 0x01},
			protocol.Frame{FrameType: protocol.FrameTypeInitiatorTarget, Source: 0x31, Target: 0x08, Primary: 0xB5, Secondary: 0x24, Data: []byte{0x06, 0x00, 0x01, 0x00, 0x00, 0x00}}},
		{"instance", explorerCall{kind: "instance", target: 0x15, opcode: 0x06, group: 0x0C, instance: 0x07},
			protocol.Frame{FrameType: protocol.FrameTypeInitiatorTarget, Source: 0x31, Target: 0x15, Primary: 0xB5, Secondary: 0x24, Data: []byte{0x06, 0x00, 0x0C, 0x07, 0x00, 0x00}}},
		{"register", explorerCall{kind: "register", target: 0x15, opcode: 0x02, group: 0x09, instance: 0x04, addr: 0x1234},
			protocol.Frame{FrameType: protocol.FrameTypeInitiatorTarget, Source: 0x31, Target: 0x15, Primary: 0xB5, Secondary: 0x24, Data: []byte{0x02, 0x00, 0x09, 0x04, 0x34, 0x12}}},
		{"register to an initiator-capable target", explorerCall{kind: "register", target: 0x10, opcode: 0x02, group: 0x09, instance: 0x04, addr: 0x1234},
			protocol.Frame{FrameType: protocol.FrameTypeInitiatorInitiator, Source: 0x31, Target: 0x10, Primary: 0xB5, Secondary: 0x24, Data: []byte{0x02, 0x00, 0x09, 0x04, 0x34, 0x12}}},
		{"b509 read", explorerCall{kind: "b509", target: 0x15, opcode: 0x0D, addr: 0x1234},
			protocol.Frame{FrameType: protocol.FrameTypeInitiatorTarget, Source: 0x31, Target: 0x15, Primary: 0xB5, Secondary: 0x09, Data: []byte{0x0D, 0x12, 0x34}}},
		{"b509 passive profile", explorerCall{kind: "b509", source: 0x31, target: 0x08, opcode: 0x29, addr: 0x00A5},
			protocol.Frame{FrameType: protocol.FrameTypeInitiatorTarget, Source: 0x31, Target: 0x08, Primary: 0xB5, Secondary: 0x09, Data: []byte{0x29, 0x00, 0xA5}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acquired, recorder := newExplorerAcquisition(t, 0x31, 0x36)
			recorder.reply = func(protocol.Frame) (*protocol.Frame, error) {
				return &protocol.Frame{Data: []byte{0x01, 0x02, 0x03}}, nil
			}
			got, err := tc.call.run(acquired, admittedDispatch(t, acquired, context.Background()))
			if err != nil || !bytes.Equal(got, []byte{0x01, 0x02, 0x03}) {
				t.Fatalf("response = %x, error = %v", got, err)
			}
			if frames := recorder.sent(); !reflect.DeepEqual(frames, []protocol.Frame{tc.want}) {
				t.Fatalf("frames = %+v, want %+v", frames, []protocol.Frame{tc.want})
			}
		})
	}
}

func TestExplorerIdentificationChunksAreSeparateFromRegisterReads(t *testing.T) {
	acquired, recorder := newExplorerAcquisition(t, 0x31, 0x36)
	ctx := admittedDispatch(t, acquired, context.Background())
	for chunk := byte(0x24); chunk <= 0x27; chunk++ {
		reply := bytes.Repeat([]byte{chunk}, 9)
		recorder.reply = func(protocol.Frame) (*protocol.Frame, error) { return &protocol.Frame{Data: reply}, nil }
		got, err := acquired.ExplorerIdentificationChunk(ctx, 0, 0x15, chunk)
		if err != nil || !bytes.Equal(got, reply) {
			t.Fatalf("chunk 0x%02x = %x, error = %v", chunk, got, err)
		}
	}
	want := []protocol.Frame{
		{FrameType: protocol.FrameTypeInitiatorTarget, Source: 0x31, Target: 0x15, Primary: 0xB5, Secondary: 0x09, Data: []byte{0x24}},
		{FrameType: protocol.FrameTypeInitiatorTarget, Source: 0x31, Target: 0x15, Primary: 0xB5, Secondary: 0x09, Data: []byte{0x25}},
		{FrameType: protocol.FrameTypeInitiatorTarget, Source: 0x31, Target: 0x15, Primary: 0xB5, Secondary: 0x09, Data: []byte{0x26}},
		{FrameType: protocol.FrameTypeInitiatorTarget, Source: 0x31, Target: 0x15, Primary: 0xB5, Secondary: 0x09, Data: []byte{0x27}},
	}
	if frames := recorder.sent(); !reflect.DeepEqual(frames, want) {
		t.Fatalf("frames = %+v, want %+v", frames, want)
	}
	for _, chunk := range []byte{0x00, 0x23, 0x28, 0x0D, 0xFF} {
		if _, err := acquired.ExplorerIdentificationChunk(ctx, 0, 0x15, chunk); !errors.Is(err, ErrExplorerReadProfile) || ExplorerSourceUnavailable(err) {
			t.Errorf("chunk 0x%02x error = %v, want a read profile error", chunk, err)
		}
	}
	if len(recorder.sent()) != len(want) {
		t.Fatalf("rejected chunks sent frames: %+v", recorder.sent())
	}
}

func TestExplorerReadsRejectEveryNonReadProfileWithoutSending(t *testing.T) {
	acquired, recorder := newExplorerAcquisition(t, 0x31, 0x36)
	ctx := admittedDispatch(t, acquired, context.Background())
	for _, opcode := range []byte{0x00, 0x01, 0x03, 0x07, 0x0D, 0x0E, 0x29} {
		for name, err := range map[string]error{
			"group":    second(acquired.ExplorerB524GroupDescriptor(ctx, 0, 0x15, opcode, 1)),
			"instance": second(acquired.ExplorerB524Instance(ctx, 0, 0x15, opcode, 1, 0)),
			"register": second(acquired.ExplorerB524Register(ctx, 0, 0x15, opcode, 1, 0, 3)),
		} {
			if !errors.Is(err, ErrExplorerReadProfile) {
				t.Errorf("b524 %s opcode 0x%02x error = %v", name, opcode, err)
			}
		}
	}
	for _, opcode := range []byte{0x00, 0x02, 0x06, 0x0E, 0x28, 0x2A} {
		if _, err := acquired.ExplorerB509Register(ctx, 0, 0x15, opcode, 0x28); !errors.Is(err, ErrExplorerReadProfile) {
			t.Errorf("b509 opcode 0x%02x error = %v", opcode, err)
		}
	}
	if frames := recorder.sent(); len(frames) != 0 {
		t.Fatalf("non-read profiles sent %+v", frames)
	}
}

func second(_ []byte, err error) error { return err }

func TestExplorerReadsReturnDetachedBytesAndKeepEmptyAndMissingResponsesApart(t *testing.T) {
	acquired, recorder := newExplorerAcquisition(t, 0x31, 0x36)
	ctx := admittedDispatch(t, acquired, context.Background())
	shared := []byte{9, 8, 7}
	recorder.reply = func(protocol.Frame) (*protocol.Frame, error) { return &protocol.Frame{Data: shared}, nil }
	got, err := acquired.ExplorerB509Register(ctx, 0, 0x15, 0x0D, 1)
	if err != nil {
		t.Fatal(err)
	}
	got[0] = 0xFF
	shared[1] = 0xEE
	if !bytes.Equal(got, []byte{0xFF, 8, 7}) || !bytes.Equal(shared, []byte{9, 0xEE, 7}) {
		t.Fatalf("response aliases the transport frame: returned %x, transport %x", got, shared)
	}

	recorder.reply = func(protocol.Frame) (*protocol.Frame, error) { return &protocol.Frame{}, nil }
	got, err = acquired.ExplorerB524Register(ctx, 0, 0x15, 0x02, 1, 0, 3)
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("empty response = %#v, error = %v; want a non-nil empty slice", got, err)
	}

	recorder.reply = func(protocol.Frame) (*protocol.Frame, error) { return nil, nil }
	got, err = acquired.ExplorerB524Register(ctx, 0, 0x15, 0x02, 1, 0, 3)
	if got != nil || !errors.Is(err, ErrExplorerEmptyResponse) || err.Error() != "empty response" || ExplorerSourceUnavailable(err) {
		t.Fatalf("missing response = %#v, error = %v", got, err)
	}
}

func TestExplorerReadsPropagateTransportFailureOnceAndNotAsUnavailable(t *testing.T) {
	acquired, recorder := newExplorerAcquisition(t, 0x31, 0x36)
	ctx := admittedDispatch(t, acquired, context.Background())
	failure := errors.New("synthetic transport failure")
	recorder.reply = func(protocol.Frame) (*protocol.Frame, error) { return &protocol.Frame{Data: []byte{1}}, failure }
	got, err := acquired.ExplorerB524Instance(ctx, 0, 0x15, 0x02, 1, 2)
	if got != nil || !errors.Is(err, failure) || ExplorerSourceUnavailable(err) || SourceUnavailable(err) {
		t.Fatalf("result = %x, error = %v; want the transport failure", got, err)
	}
	if len(recorder.sent()) != 1 {
		t.Fatalf("a failing read sent %d frames, want exactly one", len(recorder.sent()))
	}
}

func TestExplorerReadsNeverSendWithoutTheCurrentAdmission(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*Acquisition)
	}{
		{"withdrawn", func(a *Acquisition) { a.Suspend() }},
		{"withdrawn with boiler state", func(a *Acquisition) { _ = a.WithdrawAdmission() }},
		{"replaced by the same addresses", func(a *Acquisition) { a.Admit(0x31, 0x36) }},
		{"replaced by other addresses", func(a *Acquisition) { a.Admit(0x33, 0x38) }},
		{"source changed", func(a *Acquisition) { a.poller.SetSourceAndCompanion(0x33, 0x36) }},
		{"companion changed", func(a *Acquisition) { a.poller.SetSourceAndCompanion(0x31, 0x38) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acquired, recorder := newExplorerAcquisition(t, 0x31, 0x36)
			ctx := admittedDispatch(t, acquired, context.Background())
			if _, err := acquired.ExplorerB509Register(ctx, 0, 0x15, 0x0D, 1); err != nil {
				t.Fatal(err)
			}
			tc.mutate(acquired)
			assertExplorerUnavailable(t, acquired, ctx, 0)
			if len(recorder.sent()) != 1 {
				t.Fatalf("stale admission sent %d frames in total, want the one before the change", len(recorder.sent()))
			}
		})
	}
}

func assertExplorerUnavailable(t *testing.T, acquired *Acquisition, ctx context.Context, source byte) {
	t.Helper()
	for name, err := range map[string]error{
		"group":    second(acquired.ExplorerB524GroupDescriptor(ctx, source, 0x15, 0x02, 1)),
		"instance": second(acquired.ExplorerB524Instance(ctx, source, 0x15, 0x02, 1, 0)),
		"register": second(acquired.ExplorerB524Register(ctx, source, 0x15, 0x02, 1, 0, 3)),
		"b509":     second(acquired.ExplorerB509Register(ctx, source, 0x15, 0x0D, 3)),
		"chunk":    second(acquired.ExplorerIdentificationChunk(ctx, source, 0x15, 0x24)),
		"profile":  second(acquired.ExplorerB509Register(ctx, source, 0x15, 0x0E, 3)),
	} {
		if !errors.Is(err, ErrExplorerSourceUnavailable) || !ExplorerSourceUnavailable(err) {
			t.Errorf("%s error = %v, want source unavailable", name, err)
		}
	}
}

func TestExplorerReadsRejectMissingMismatchedAndForeignAdmissions(t *testing.T) {
	acquired, recorder := newExplorerAcquisition(t, 0x31, 0x36)
	ctx := admittedDispatch(t, acquired, context.Background())
	assertExplorerUnavailable(t, acquired, ctx, 0x33)
	assertExplorerUnavailable(t, acquired, ctx, 0xF0)
	assertExplorerUnavailable(t, acquired, nil, 0)
	assertExplorerUnavailable(t, acquired, context.Background(), 0)
	assertExplorerUnavailable(t, nil, ctx, 0)

	unadmitted := NewAcquisition(Config{}, Substrate{})
	unadmittedRecorder := &explorerRecorder{}
	unadmitted.poller.sendFrameFn = unadmittedRecorder.send
	assertExplorerUnavailable(t, unadmitted, ctx, 0)
	assertExplorerUnavailable(t, unadmitted, context.Background(), 0)

	other, otherRecorder := newExplorerAcquisition(t, 0x31, 0x36)
	assertExplorerUnavailable(t, other, ctx, 0)
	assertExplorerUnavailable(t, acquired, admittedDispatch(t, other, context.Background()), 0)

	for _, sent := range [][]protocol.Frame{recorder.sent(), unadmittedRecorder.sent(), otherRecorder.sent()} {
		if len(sent) != 0 {
			t.Fatalf("rejected reads sent %+v", sent)
		}
	}
}

func TestExplorerReadsDoNotSendForACancelledCallerAndDoNotCallItUnavailable(t *testing.T) {
	acquired, recorder := newExplorerAcquisition(t, 0x31, 0x36)
	caller, cancelCaller := context.WithCancel(context.Background())
	cancelCaller()
	ctx := admittedDispatch(t, acquired, caller)
	for name, err := range map[string]error{
		"group":    second(acquired.ExplorerB524GroupDescriptor(ctx, 0, 0x15, 0x02, 1)),
		"instance": second(acquired.ExplorerB524Instance(ctx, 0, 0x15, 0x02, 1, 0)),
		"register": second(acquired.ExplorerB524Register(ctx, 0, 0x15, 0x02, 1, 0, 3)),
		"b509":     second(acquired.ExplorerB509Register(ctx, 0, 0x15, 0x0D, 3)),
		"chunk":    second(acquired.ExplorerIdentificationChunk(ctx, 0, 0x15, 0x24)),
	} {
		if !errors.Is(err, context.Canceled) || ExplorerSourceUnavailable(err) {
			t.Errorf("%s error = %v, want context.Canceled", name, err)
		}
	}
	if frames := recorder.sent(); len(frames) != 0 {
		t.Fatalf("cancelled caller sent %+v", frames)
	}
}

func TestExplorerReadsShareOneExchangeAtATime(t *testing.T) {
	acquired, recorder := newExplorerAcquisition(t, 0x31, 0x36)
	ctx := admittedDispatch(t, acquired, context.Background())
	var mu sync.Mutex
	active, peak := 0, 0
	recorder.reply = func(protocol.Frame) (*protocol.Frame, error) {
		mu.Lock()
		active++
		peak = max(peak, active)
		mu.Unlock()
		time.Sleep(5 * time.Millisecond)
		mu.Lock()
		active--
		mu.Unlock()
		return &protocol.Frame{Data: []byte{1}}, nil
	}
	var wg sync.WaitGroup
	for index := range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := acquired.ExplorerB509Register(ctx, 0, 0x15, 0x0D, uint16(index)); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if peak != 1 || len(recorder.sent()) != 6 {
		t.Fatalf("peak concurrent exchanges = %d with %d sends, want 1 and 6", peak, len(recorder.sent()))
	}
}

func TestExplorerReadsServeAnExplicitlyAdmittedZeroSource(t *testing.T) {
	acquired, recorder := newExplorerAcquisition(t, 0x00, 0x05)
	dispatch := admittedDispatch(t, acquired, context.Background())
	data, err := acquired.ExplorerB509Register(dispatch, 0, 0x15, ExplorerB509OpcodeRead, 0x0102)
	if err != nil || !bytes.Equal(data, []byte{0xAA}) {
		t.Fatalf("data = %x, err = %v, want the response of the admitted 00/05 pair", data, err)
	}
	want := protocol.Frame{FrameType: protocol.FrameTypeForTarget(0x15), Source: 0x00, Target: 0x15, Primary: 0xB5, Secondary: 0x09, Data: []byte{0x0D, 0x01, 0x02}}
	if got := recorder.sent(); len(got) != 1 || !reflect.DeepEqual(got[0], want) {
		t.Fatalf("sent %+v, want exactly %+v", got, want)
	}
	// A nonzero request still has to equal the admitted source; zero stays "the admitted one".
	data, err = acquired.ExplorerB509Register(dispatch, 0x31, 0x15, ExplorerB509OpcodeRead, 1)
	if data != nil || !errors.Is(err, ErrExplorerSourceUnavailable) {
		t.Fatalf("mismatched source: data = %x, err = %v, want source unavailable", data, err)
	}
	if got := recorder.sent(); len(got) != 1 {
		t.Fatalf("mismatched source sent %d frames in total, want 1", len(got))
	}
	// A missing admission is distinct from an admitted zero source.
	if _, err := acquired.ExplorerB509Register(context.Background(), 0, 0x15, ExplorerB509OpcodeRead, 1); !errors.Is(err, ErrExplorerSourceUnavailable) {
		t.Fatalf("no admission: err = %v, want source unavailable", err)
	}
}

func TestExplorerReadCancelledDuringTheExchangeReportsTheCaller(t *testing.T) {
	acquired, recorder := newExplorerAcquisition(t, 0x31, 0x36)
	caller, cancelCaller := context.WithCancel(context.Background())
	defer cancelCaller()
	ctx := admittedDispatch(t, acquired, caller)
	started := make(chan struct{})
	recorder.reply = func(protocol.Frame) (*protocol.Frame, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	done := make(chan error, 1)
	go func() {
		_, err := acquired.ExplorerB524Register(ctx, 0, 0x15, 0x02, 1, 0, 3)
		done <- err
	}()
	<-started
	cancelCaller()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || ExplorerSourceUnavailable(err) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled read did not return")
	}
	if len(recorder.sent()) != 1 {
		t.Fatalf("sent %d frames, want 1", len(recorder.sent()))
	}
}

func TestExplorerReadReportsTheCallerWhenTheTransportFailsAfterTheCallerCancelled(t *testing.T) {
	acquired, recorder := newExplorerAcquisition(t, 0x31, 0x32)
	caller, cancel := context.WithCancel(context.Background())
	defer cancel()
	var unbound context.Context
	admissionCtx, stop := acquired.AdmissionContext(unbound)
	if admissionCtx == nil {
		t.Fatal("no admission")
	}
	defer stop()
	dispatch := admissionCallerContext{Context: admissionCtx, caller: caller}
	transportErr := errors.New("distinct transport failure")
	recorder.reply = func(protocol.Frame) (*protocol.Frame, error) {
		cancel()
		return nil, transportErr
	}
	data, err := acquired.ExplorerB509Register(dispatch, 0, 0x08, ExplorerB509OpcodeRead, 0x1234)
	if !errors.Is(err, context.Canceled) || errors.Is(err, transportErr) || ExplorerSourceUnavailable(err) || data != nil {
		t.Fatalf("data = %v, err = %v, want the caller's cancellation and no data", data, err)
	}
	if got := recorder.sent(); len(got) != 1 {
		t.Fatalf("sent %d frames, want 1", len(got))
	}
}

func TestExplorerReadDiscardsAResponseThatArrivesAfterTheCallerCancelled(t *testing.T) {
	acquired, recorder := newExplorerAcquisition(t, 0x31, 0x32)
	caller, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The caller's cancellation reaches the dispatch context asynchronously. Binding the dispatch
	// to the admission without that propagation holds the callback back for the whole exchange.
	var unbound context.Context
	admissionCtx, stop := acquired.AdmissionContext(unbound)
	if admissionCtx == nil {
		t.Fatal("no admission")
	}
	defer stop()
	dispatch := admissionCallerContext{Context: admissionCtx, caller: caller}
	recorder.reply = func(protocol.Frame) (*protocol.Frame, error) {
		cancel()
		return &protocol.Frame{Data: []byte{0xAA}}, nil
	}
	data, err := acquired.ExplorerB509Register(dispatch, 0, 0x08, ExplorerB509OpcodeRead, 0x1234)
	if !errors.Is(err, context.Canceled) || ExplorerSourceUnavailable(err) || data != nil {
		t.Fatalf("data = %v, err = %v, want the caller's cancellation and no data", data, err)
	}
	if got := recorder.sent(); len(got) != 1 {
		t.Fatalf("sent %d frames, want 1", len(got))
	}
}

func TestExplorerReadCallerDeadlineOutranksAnEndedAdmissionAtEntry(t *testing.T) {
	acquired, recorder := newExplorerAcquisition(t, 0x31, 0x32)
	caller, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	<-caller.Done()
	var unbound context.Context
	admissionCtx, stop := acquired.AdmissionContext(unbound)
	defer stop()
	dispatch := admissionCallerContext{Context: admissionCtx, caller: caller}
	acquired.Suspend()
	data, err := acquired.ExplorerB509Register(dispatch, 0, 0x15, ExplorerB509OpcodeRead, 3)
	if data != nil || !errors.Is(err, context.DeadlineExceeded) || ExplorerSourceUnavailable(err) {
		t.Fatalf("data = %x, err = %v, want the caller's deadline", data, err)
	}
	if got := recorder.sent(); len(got) != 0 {
		t.Fatalf("sent %+v", got)
	}
}

// queuedProbe reports, once, that the bus evaluated Done of the request's context. Bus.send does so
// only after the request was pushed onto the queue, so the signal marks the actual queued state.
type queuedProbe struct {
	context.Context
	once   *sync.Once
	queued chan struct{}
}

func (p queuedProbe) Done() <-chan struct{} {
	p.once.Do(func() { close(p.queued) })
	return p.Context.Done()
}

// TestExplorerReadQueuedInsideTheBusSendSendsNothingOnceTheCallerCancelled holds the bus worker,
// lets the read queue inside Send and cancels the original caller while the admission stays live and
// the relay of the cancellation to the dispatch has not run. The bus reads Err when it dequeues the
// request, so the caller's cancellation must be visible there, with and without a stopping signal.
func TestExplorerReadQueuedInsideTheBusSendSendsNothingOnceTheCallerCancelled(t *testing.T) {
	for _, form := range []string{"stopping signal bound", "unbound"} {
		for _, name := range []string{"group", "instance", "register", "b509", "chunk"} {
			t.Run(form+"/"+name, func(t *testing.T) {
				wire := &heldWire{done: make(chan struct{})}
				bus := protocol.NewBus(wire, protocol.BusConfig{}, 0)
				busCtx, stopBus := context.WithCancel(context.Background())
				bus.Run(busCtx)
				t.Cleanup(func() {
					stopBus()
					_ = wire.Close()
				})
				held, release := make(chan struct{}), make(chan struct{})
				holder := make(chan error, 1)
				go func() {
					holder <- bus.RawTransportOp(busCtx, func(transport.RawTransport) error {
						close(held)
						<-release
						return nil
					})
				}()
				<-held

				acquired, recorder := newExplorerAcquisition(t, 0x31, 0x32)
				queued := make(chan struct{})
				acquired.poller.sendFrameFn = func(ctx context.Context, frame protocol.Frame) (*protocol.Frame, error) {
					return bus.Send(queuedProbe{ctx, new(sync.Once), queued}, frame)
				}
				caller, cancelCaller := context.WithCancel(context.Background())
				defer cancelCaller()
				// No relay of the caller's cancellation: the dispatch only learns of it from the caller.
				var unbound context.Context
				admissionCtx, stop := acquired.AdmissionContext(unbound)
				if admissionCtx == nil {
					t.Fatal("no admission")
				}
				defer stop()
				var dispatch context.Context = admissionCallerContext{Context: admissionCtx, caller: caller}
				if form != "unbound" {
					dispatch = ExplorerBindStopping(dispatch, make(chan struct{}))
				}
				type outcome struct {
					data []byte
					err  error
				}
				done := make(chan outcome, 1)
				go func() {
					data, err := explorerStoppingCalls(acquired)[name](dispatch)
					done <- outcome{data, err}
				}()
				<-queued
				cancelCaller()
				if _, err := acquired.explorerAdmittedSource(dispatch, 0); err != nil {
					t.Fatalf("the test needs a live admission: %v", err)
				}
				close(release)
				if err := <-holder; err != nil {
					t.Fatal(err)
				}
				// The barrier runs after the read's queued request, which has a higher priority than a transport operation.
				barrierCtx, cancelBarrier := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancelBarrier()
				if err := bus.RawTransportOp(barrierCtx, func(transport.RawTransport) error { return nil }); err != nil {
					t.Fatalf("the bus did not drain behind the released worker: %v", err)
				}
				if got := wire.written(); got != 0 {
					t.Fatalf("%d writes reached the wire", got)
				}
				select {
				case got := <-done:
					if got.data != nil || !errors.Is(got.err, context.Canceled) || ExplorerSourceUnavailable(got.err) {
						t.Fatalf("data = %x, err = %v, want no data and the caller's cancellation", got.data, got.err)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("the read did not return")
				}
				if got := recorder.sent(); len(got) != 0 {
					t.Fatalf("recorder saw %+v", got)
				}
			})
		}
	}
}
