package owner

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
)

func TestExplorerReadWithdrawnDuringTheExchangeIsUnavailableEvenWithAResponse(t *testing.T) {
	for _, tc := range []struct {
		name      string
		replace   bool
		respondOK bool
	}{
		{"withdrawal with a late response", false, true},
		{"withdrawal with a failure", false, false},
		{"replacement with a late response", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acquired, recorder := newExplorerAcquisition(t, 0x31, 0x36)
			ctx := admittedDispatch(t, acquired, context.Background())
			started, release := make(chan struct{}), make(chan struct{})
			recorder.reply = func(protocol.Frame) (*protocol.Frame, error) {
				close(started)
				<-release
				if tc.respondOK {
					return &protocol.Frame{Data: []byte{1, 2}}, nil
				}
				return nil, errors.New("synthetic failure after withdrawal")
			}
			type outcome struct {
				data []byte
				err  error
			}
			done := make(chan outcome, 1)
			go func() {
				data, err := acquired.ExplorerB509Register(ctx, 0, 0x15, 0x0D, 5)
				done <- outcome{data, err}
			}()
			<-started
			if tc.replace {
				acquired.Admit(0x31, 0x36)
			} else {
				acquired.Suspend()
			}
			close(release)
			select {
			case got := <-done:
				if got.data != nil || !errors.Is(got.err, ErrExplorerSourceUnavailable) {
					t.Fatalf("result = %x, error = %v; want no data and source unavailable", got.data, got.err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("withdrawn read did not return")
			}
			if len(recorder.sent()) != 1 {
				t.Fatalf("sent %d frames, want 1", len(recorder.sent()))
			}
			assertExplorerUnavailable(t, acquired, ctx, 0)
			if len(recorder.sent()) != 1 {
				t.Fatalf("reads after withdrawal sent %d frames in total", len(recorder.sent()))
			}
		})
	}
}

func TestExplorerReadCancelledByTheCallerThenWithdrawnReportsTheCaller(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replace bool
	}{
		{"withdrawn", false},
		{"replaced", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acquired, recorder := newExplorerAcquisition(t, 0x31, 0x36)
			caller, cancelCaller := context.WithCancel(context.Background())
			defer cancelCaller()
			ctx := admittedDispatch(t, acquired, caller)
			started, release := make(chan struct{}), make(chan struct{})
			recorder.reply = func(protocol.Frame) (*protocol.Frame, error) {
				close(started)
				<-release
				return &protocol.Frame{Data: []byte{1, 2}}, nil
			}
			type outcome struct {
				data []byte
				err  error
			}
			done := make(chan outcome, 1)
			go func() {
				data, err := acquired.ExplorerB509Register(ctx, 0, 0x15, 0x0D, 5)
				done <- outcome{data, err}
			}()
			<-started
			cancelCaller()
			if tc.replace {
				acquired.Admit(0x31, 0x36)
			} else {
				acquired.Suspend()
			}
			close(release)
			select {
			case got := <-done:
				if got.data != nil || !errors.Is(got.err, context.Canceled) || ExplorerSourceUnavailable(got.err) {
					t.Fatalf("result = %x, error = %v; want no data and the caller's context.Canceled", got.data, got.err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("cancelled and withdrawn read did not return")
			}
			if len(recorder.sent()) != 1 {
				t.Fatalf("sent %d frames, want 1", len(recorder.sent()))
			}
		})
	}
}

func TestExplorerReadDeadlineBoundsTheWaitForTheExchangeLock(t *testing.T) {
	acquired, recorder := newExplorerAcquisition(t, 0x31, 0x32)
	acquired.poller.readMu.Lock()
	held := true
	defer func() {
		if held {
			acquired.poller.readMu.Unlock()
		}
	}()
	caller, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	dispatch := admittedDispatch(t, acquired, caller)
	done := make(chan error, 1)
	go func() {
		_, err := acquired.ExplorerB509Register(dispatch, 0, 0x08, ExplorerB509OpcodeRead, 0x1234)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) || ExplorerSourceUnavailable(err) {
			t.Fatalf("err = %v, want the caller's deadline", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("read stayed blocked behind the held exchange lock")
	}
	if got := recorder.sent(); len(got) != 0 {
		t.Fatalf("sent %d frames, want none", len(got))
	}
	acquired.poller.readMu.Unlock()
	held = false
	// The abandoned wait must not keep the lock: the next read proceeds.
	if _, err := acquired.ExplorerB509Register(admittedDispatch(t, acquired, context.Background()), 0, 0x08, ExplorerB509OpcodeRead, 0x1234); err != nil {
		t.Fatalf("next read: %v", err)
	}
	if got := recorder.sent(); len(got) != 1 {
		t.Fatalf("sent %d frames, want 1", len(got))
	}
}

func TestExplorerReadCancelledWhileWaitingForTheExchangeLockSendsNothing(t *testing.T) {
	acquired, recorder := newExplorerAcquisition(t, 0x31, 0x32)
	acquired.poller.readMu.Lock()
	defer acquired.poller.readMu.Unlock()
	caller, cancel := context.WithCancel(context.Background())
	dispatch := admittedDispatch(t, acquired, caller)
	done := make(chan error, 1)
	go func() {
		_, err := acquired.ExplorerB509Register(dispatch, 0, 0x08, ExplorerB509OpcodeRead, 0x1234)
		done <- err
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || ExplorerSourceUnavailable(err) {
			t.Fatalf("err = %v, want the caller's cancellation", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled read stayed blocked behind the held exchange lock")
	}
	if got := recorder.sent(); len(got) != 0 {
		t.Fatalf("sent %d frames, want none", len(got))
	}
}

// lockWaitCaller is a caller whose cancellation is visible through Err before its Done channel
// closes. Done is first called by the exchange lock wait; onWait runs there, so the caller can give
// up and the admission can end while the lock is already free, with every wake-up ready at once.
type lockWaitCaller struct {
	context.Context
	cancelled atomic.Bool
	armed     atomic.Bool
	onWait    func()
	done      chan struct{}
}

func (c *lockWaitCaller) Err() error {
	if c.cancelled.Load() {
		return context.Canceled
	}
	return nil
}

func (c *lockWaitCaller) Done() <-chan struct{} {
	if c.armed.CompareAndSwap(true, false) {
		c.onWait()
	}
	return c.done
}

func TestExplorerReadCancelledAndWithdrawnWhileTheLockBecomesFreeReportsTheCaller(t *testing.T) {
	for range 50 {
		acquired, recorder := newExplorerAcquisition(t, 0x31, 0x32)
		caller := &lockWaitCaller{Context: context.Background(), done: make(chan struct{})}
		dispatch := admittedDispatch(t, acquired, caller)
		// Let the standard library's watcher of the caller start before the hook is armed.
		time.Sleep(10 * time.Millisecond)
		caller.onWait = func() {
			caller.cancelled.Store(true)
			acquired.Suspend()
			// The lock is free: give the lock goroutine time to acquire it before the wait selects.
			time.Sleep(5 * time.Millisecond)
		}
		caller.armed.Store(true)
		data, err := acquired.ExplorerB509Register(dispatch, 0, 0x08, ExplorerB509OpcodeRead, 0x1234)
		close(caller.done)
		if data != nil || !errors.Is(err, context.Canceled) || ExplorerSourceUnavailable(err) {
			t.Fatalf("result = %x, error = %v; want no data and the caller's context.Canceled", data, err)
		}
		if got := recorder.sent(); len(got) != 0 {
			t.Fatalf("sent %d frames, want none", len(got))
		}
	}
}

func explorerStoppingCalls(acquired *Acquisition) map[string]func(context.Context) ([]byte, error) {
	return map[string]func(context.Context) ([]byte, error){
		"group": func(ctx context.Context) ([]byte, error) {
			return acquired.ExplorerB524GroupDescriptor(ctx, 0, 0x15, ExplorerB524OpcodeLocal, 1)
		},
		"instance": func(ctx context.Context) ([]byte, error) {
			return acquired.ExplorerB524Instance(ctx, 0, 0x15, ExplorerB524OpcodeLocal, 1, 0)
		},
		"register": func(ctx context.Context) ([]byte, error) {
			return acquired.ExplorerB524Register(ctx, 0, 0x15, ExplorerB524OpcodeLocal, 1, 0, 3)
		},
		"b509": func(ctx context.Context) ([]byte, error) {
			return acquired.ExplorerB509Register(ctx, 0, 0x15, ExplorerB509OpcodeRead, 3)
		},
		"chunk": func(ctx context.Context) ([]byte, error) {
			return acquired.ExplorerIdentificationChunk(ctx, 0, 0x15, ExplorerIdentificationChunkFirst)
		},
	}
}

func TestExplorerReadsOnAGenerationThatBeganStoppingSendNothingWhileTheAdmissionIsLive(t *testing.T) {
	acquired, recorder := newExplorerAcquisition(t, 0x31, 0x32)
	stopping := make(chan struct{})
	dispatch := ExplorerBindStopping(admittedDispatch(t, acquired, context.Background()), stopping)
	for name, read := range explorerStoppingCalls(acquired) {
		if _, err := read(dispatch); err != nil {
			t.Fatalf("%s: read before stopping: %v", name, err)
		}
	}
	close(stopping)
	if acquired.explorerAdmittedSourceForTest(t, dispatch) {
		t.Fatal("the test needs a live admission")
	}
	before := len(recorder.sent())
	for name, read := range explorerStoppingCalls(acquired) {
		data, err := read(dispatch)
		if data != nil || !errors.Is(err, ErrExplorerSourceUnavailable) {
			t.Errorf("%s: data = %x, err = %v, want no data and source unavailable", name, data, err)
		}
	}
	if got := len(recorder.sent()); got != before {
		t.Fatalf("stopping generation sent %d frames", got-before)
	}
}

// explorerAdmittedSourceForTest reports whether the admission itself ended, ignoring the stopping signal.
func (a *Acquisition) explorerAdmittedSourceForTest(t *testing.T, dispatch context.Context) bool {
	t.Helper()
	inner := dispatch.(explorerStopContext).Context
	_, err := a.explorerAdmittedSource(inner, 0)
	return err != nil
}

func TestExplorerReadQueuedBehindAnExchangeSendsNothingOnceTheGenerationBeganStopping(t *testing.T) {
	for _, name := range []string{"group", "instance", "register", "b509", "chunk"} {
		t.Run(name, func(t *testing.T) {
			acquired, recorder := newExplorerAcquisition(t, 0x31, 0x32)
			stopping := make(chan struct{})
			dispatch := ExplorerBindStopping(admittedDispatch(t, acquired, context.Background()), stopping)
			read := explorerStoppingCalls(acquired)[name]
			acquired.poller.readMu.Lock()
			done := make(chan error, 1)
			go func() {
				_, err := read(dispatch)
				done <- err
			}()
			time.Sleep(10 * time.Millisecond)
			close(stopping)
			select {
			case err := <-done:
				if !errors.Is(err, ErrExplorerSourceUnavailable) {
					t.Fatalf("err = %v, want source unavailable", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the queued read stayed blocked after the generation began stopping")
			}
			acquired.poller.readMu.Unlock()
			if got := recorder.sent(); len(got) != 0 {
				t.Fatalf("queued read sent %+v", got)
			}
		})
	}
}

func TestExplorerReadWhoseLockBecomesFreeAsTheGenerationBeginsStoppingSendsNothing(t *testing.T) {
	for range 100 {
		acquired, recorder := newExplorerAcquisition(t, 0x31, 0x32)
		stopping := make(chan struct{})
		dispatch := ExplorerBindStopping(admittedDispatch(t, acquired, context.Background()), stopping)
		acquired.poller.readMu.Lock()
		done := make(chan error, 1)
		go func() {
			_, err := acquired.ExplorerB509Register(dispatch, 0, 0x15, ExplorerB509OpcodeRead, 3)
			done <- err
		}()
		time.Sleep(time.Millisecond)
		close(stopping)
		acquired.poller.readMu.Unlock()
		if err := <-done; !errors.Is(err, ErrExplorerSourceUnavailable) {
			t.Fatalf("err = %v, want source unavailable", err)
		}
		if got := recorder.sent(); len(got) != 0 {
			t.Fatalf("read sent %+v", got)
		}
	}
}

func TestExplorerReadAnsweredAfterTheGenerationBeganStoppingIsUnavailable(t *testing.T) {
	acquired, recorder := newExplorerAcquisition(t, 0x31, 0x32)
	stopping := make(chan struct{})
	dispatch := ExplorerBindStopping(admittedDispatch(t, acquired, context.Background()), stopping)
	recorder.reply = func(protocol.Frame) (*protocol.Frame, error) {
		close(stopping)
		return &protocol.Frame{Data: []byte{0xAA}}, nil
	}
	data, err := acquired.ExplorerB509Register(dispatch, 0, 0x15, ExplorerB509OpcodeRead, 3)
	if data != nil || !errors.Is(err, ErrExplorerSourceUnavailable) {
		t.Fatalf("data = %x, err = %v, want no data and source unavailable", data, err)
	}
	if got := recorder.sent(); len(got) != 1 {
		t.Fatalf("sent %d frames, want 1", len(got))
	}
}

func TestExplorerReadFailedAfterTheGenerationBeganStoppingIsUnavailable(t *testing.T) {
	for _, name := range []string{"group", "instance", "register", "b509", "chunk"} {
		t.Run(name, func(t *testing.T) {
			acquired, recorder := newExplorerAcquisition(t, 0x31, 0x32)
			stopping := make(chan struct{})
			dispatch := ExplorerBindStopping(admittedDispatch(t, acquired, context.Background()), stopping)
			recorder.reply = func(protocol.Frame) (*protocol.Frame, error) {
				close(stopping)
				return nil, errors.New("transport down")
			}
			data, err := explorerStoppingCalls(acquired)[name](dispatch)
			if data != nil || !errors.Is(err, ErrExplorerSourceUnavailable) {
				t.Fatalf("data = %x, err = %v, want no data and source unavailable", data, err)
			}
			if got := recorder.sent(); len(got) != 1 {
				t.Fatalf("sent %d frames, want 1", len(got))
			}
		})
	}
}

func TestExplorerSendPathSendsNothingOnceTheStoppingSignalClosedWhileTheAdmissionIsLive(t *testing.T) {
	acquired, recorder := newExplorerAcquisition(t, 0x31, 0x32)
	stopping := make(chan struct{})
	dispatch := ExplorerBindStopping(admittedDispatch(t, acquired, context.Background()), stopping)
	// The signal closes after the exchange's own last check and before the send path's check.
	close(stopping)
	if acquired.explorerAdmittedSourceForTest(t, dispatch) {
		t.Fatal("the test needs a live admission")
	}
	response, err := acquired.poller.sendSemanticFrame(dispatch, protocol.Frame{Source: 0x31, Target: 0x15, Primary: 0xB5, Secondary: 0x09, Data: []byte{0x0D, 0, 3}})
	if response != nil || !errors.Is(err, errRawFrameSourceNotAdmitted) {
		t.Fatalf("response = %+v, err = %v, want errRawFrameSourceNotAdmitted", response, err)
	}
	if got := recorder.sent(); len(got) != 0 {
		t.Fatalf("sent %+v", got)
	}
}

func TestExplorerReadCallerCancellationOutranksAStoppingGeneration(t *testing.T) {
	for _, phase := range []string{"entry", "lock wait"} {
		t.Run(phase, func(t *testing.T) {
			acquired, recorder := newExplorerAcquisition(t, 0x31, 0x32)
			caller, cancel := context.WithCancel(context.Background())
			defer cancel()
			stopping := make(chan struct{})
			dispatch := ExplorerBindStopping(admittedDispatch(t, acquired, caller), stopping)
			if phase == "entry" {
				cancel()
				close(stopping)
				acquired.Suspend()
			} else {
				acquired.poller.readMu.Lock()
				defer acquired.poller.readMu.Unlock()
				go func() {
					time.Sleep(10 * time.Millisecond)
					cancel()
					close(stopping)
				}()
			}
			data, err := acquired.ExplorerB509Register(dispatch, 0, 0x15, ExplorerB509OpcodeRead, 3)
			if data != nil || !errors.Is(err, context.Canceled) || ExplorerSourceUnavailable(err) {
				t.Fatalf("data = %x, err = %v, want the caller's context.Canceled", data, err)
			}
			if got := recorder.sent(); len(got) != 0 {
				t.Fatalf("sent %+v", got)
			}
		})
	}
}

// TestExplorerSendContextReportsAClosedStoppingSignalSynchronously reads the context the bus keeps
// with the queued request: Err reports a closed stopping signal at once and Done is closed too,
// without waiting for the bus worker, while the admission is live. Values and deadlines stay.
func TestExplorerSendContextReportsAClosedStoppingSignalSynchronously(t *testing.T) {
	type valueKey struct{}
	acquired, recorder := newExplorerAcquisition(t, 0x31, 0x32)
	stopping := make(chan struct{})
	caller, cancelCaller := context.WithTimeout(context.WithValue(context.Background(), valueKey{}, "kept"), time.Hour)
	defer cancelCaller()
	dispatch := ExplorerBindStopping(admittedDispatch(t, acquired, caller), stopping)
	type observed struct {
		before, after       error
		closed, hasDeadline bool
		value               any
		admission           *admissionDispatch
	}
	seen := make(chan observed, 1)
	acquired.poller.sendFrameFn = func(ctx context.Context, frame protocol.Frame) (*protocol.Frame, error) {
		var got observed
		got.before = ctx.Err()
		close(stopping)
		got.after = ctx.Err()
		_, got.hasDeadline = ctx.Deadline()
		got.value = ctx.Value(valueKey{})
		got.admission = admissionFromContext(ctx)
		select {
		case <-ctx.Done():
			got.closed = true
		case <-time.After(5 * time.Second):
		}
		seen <- got
		return &protocol.Frame{Data: []byte{0xAA}}, nil
	}
	data, err := acquired.ExplorerB509Register(dispatch, 0, 0x15, ExplorerB509OpcodeRead, 3)
	if data != nil || !errors.Is(err, ErrExplorerSourceUnavailable) {
		t.Fatalf("data = %x, err = %v, want no data and source unavailable", data, err)
	}
	got := <-seen
	if got.before != nil || !errors.Is(got.after, context.Canceled) || !got.closed {
		t.Fatalf("Err before = %v, after = %v, Done closed = %t; want nil, canceled, true", got.before, got.after, got.closed)
	}
	if !got.hasDeadline || got.value != "kept" || got.admission == nil {
		t.Fatalf("deadline = %t, value = %v, admission = %v; the caller's deadline, values and the admission must stay", got.hasDeadline, got.value, got.admission)
	}
	if len(recorder.sent()) != 0 {
		t.Fatalf("recorder saw %+v", recorder.sent())
	}
}

// TestExplorerSendContextEndsItsWatcherOnEveryExit proves an ordinary completion releases the
// send context: its Done closes once the exchange returned, so no watcher is left behind.
func TestExplorerSendContextEndsItsWatcherOnEveryExit(t *testing.T) {
	acquired, _ := newExplorerAcquisition(t, 0x31, 0x32)
	stopping := make(chan struct{})
	dispatch := ExplorerBindStopping(admittedDispatch(t, acquired, context.Background()), stopping)
	var sendCtx context.Context
	acquired.poller.sendFrameFn = func(ctx context.Context, frame protocol.Frame) (*protocol.Frame, error) {
		sendCtx = ctx
		return &protocol.Frame{Data: []byte{0xAA}}, nil
	}
	if _, err := acquired.ExplorerB509Register(dispatch, 0, 0x15, ExplorerB509OpcodeRead, 3); err != nil {
		t.Fatal(err)
	}
	select {
	case <-sendCtx.Done():
	default:
		t.Fatal("the send context stayed open after the exchange returned")
	}
}

// heldWire is a transport that never answers; it only counts the writes that reach the wire.
type heldWire struct {
	mu     sync.Mutex
	done   chan struct{}
	writes int
}

func (w *heldWire) ReadByte() (byte, error) {
	<-w.done
	return 0, io.EOF
}

func (w *heldWire) Write(payload []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.writes++
	return len(payload), nil
}

func (w *heldWire) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	select {
	case <-w.done:
	default:
		close(w.done)
	}
	return nil
}

func (w *heldWire) written() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.writes
}

// TestExplorerReadQueuedInsideTheBusSendSendsNothingOnceTheGenerationBeganStopping holds the bus
// worker, lets the read queue inside Send, closes the stopping signal while the admission is live
// and only then releases the worker. The read returns unavailable while the worker is still held,
// and nothing of it reaches the wire.
func TestExplorerReadQueuedInsideTheBusSendSendsNothingOnceTheGenerationBeganStopping(t *testing.T) {
	for _, name := range []string{"group", "instance", "register", "b509", "chunk"} {
		t.Run(name, func(t *testing.T) {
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
			entered := make(chan struct{})
			acquired.poller.sendFrameFn = func(ctx context.Context, frame protocol.Frame) (*protocol.Frame, error) {
				close(entered)
				return bus.Send(ctx, frame)
			}
			stopping := make(chan struct{})
			dispatch := ExplorerBindStopping(admittedDispatch(t, acquired, context.Background()), stopping)
			type outcome struct {
				data []byte
				err  error
			}
			done := make(chan outcome, 1)
			go func() {
				data, err := explorerStoppingCalls(acquired)[name](dispatch)
				done <- outcome{data, err}
			}()
			<-entered
			close(stopping)
			if acquired.explorerAdmittedSourceForTest(t, dispatch) {
				t.Fatal("the test needs a live admission")
			}
			select {
			case got := <-done:
				if got.data != nil || !errors.Is(got.err, ErrExplorerSourceUnavailable) {
					t.Fatalf("data = %x, err = %v, want no data and source unavailable", got.data, got.err)
				}
			case <-time.After(10 * time.Second):
				close(release)
				t.Fatal("the read stayed queued in Send while the bus worker was held")
			}
			close(release)
			if err := <-holder; err != nil {
				t.Fatal(err)
			}
			// The barrier runs after the read's queued request, which has a higher priority than a transport operation.
			if err := bus.RawTransportOp(busCtx, func(transport.RawTransport) error { return nil }); err != nil {
				t.Fatal(err)
			}
			if got := wire.written(); got != 0 {
				t.Fatalf("%d writes reached the wire", got)
			}
			if got := recorder.sent(); len(got) != 0 {
				t.Fatalf("recorder saw %+v", got)
			}
		})
	}
}
