package owner

import (
	"bytes"
	"context"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner/b503session"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

const (
	historyDispatchTestSource     = 0x31
	historyDispatchTestTarget     = 0x15
	historyDispatchPollTarget     = 0x08
	historyDispatchSemanticBudget = 100 * time.Millisecond
	historyDispatchGenerousBudget = 5 * time.Second
)

func TestAcquisitionHistoryDispatchEffectiveDeadline(t *testing.T) {
	const farCaller = time.Hour
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		caller  time.Duration
		want    time.Duration
	}{
		{name: "configured 100ms", timeout: 100 * time.Millisecond, want: 100 * time.Millisecond},
		{name: "configured 750ms", timeout: 750 * time.Millisecond, want: 750 * time.Millisecond},
		{name: "configured 5s", timeout: 5 * time.Second, want: 5 * time.Second},
		{name: "earlier caller deadline over a larger configured value", timeout: 5 * time.Second, caller: 200 * time.Millisecond},
		{name: "later caller deadline over a smaller configured value", timeout: 100 * time.Millisecond, caller: farCaller, want: 100 * time.Millisecond},
		{name: "zero adds no bound"},
		{name: "zero keeps the caller deadline", caller: 200 * time.Millisecond},
		{name: "negative adds no bound", timeout: -time.Second},
	} {
		for _, lent := range []bool{false, true} {
			name := tc.name + "/owned"
			if lent {
				name = tc.name + "/lent"
			}
			t.Run(name, func(t *testing.T) {
				_, acquired, _, _ := newHistoryDispatchAcquisition(t, tc.timeout, lent)
				if got := acquired.dispatcher.requestTimeout; got != tc.timeout {
					t.Errorf("dispatcher request timeout = %v, want configured %v", got, tc.timeout)
				}
				// A caller without a deadline is cancellable only, so a fallback bound
				// for zero or negative configured values would show on the bus context.
				base, stop := context.WithCancel(context.Background())
				defer stop()
				caller, cancel := base, context.CancelFunc(func() {})
				if tc.caller != 0 {
					caller, cancel = context.WithTimeout(base, tc.caller)
				}
				defer cancel()
				callerDeadline, hasCaller := caller.Deadline()
				// The deadline is observed at the send boundary of a recording bus that
				// answers at once, so no real bus round trip has to fit in the window.
				var deadlines []time.Time
				var present []bool
				var requests [][]byte
				acquired.dispatcher.bus = historyDispatchSend(func(ctx context.Context, frame protocol.Frame) (*protocol.Frame, error) {
					got, ok := ctx.Deadline()
					deadlines, present = append(deadlines, got), append(present, ok)
					requests = append(requests, slices.Clone(frame.Data))
					return &protocol.Frame{Data: historyBody(0, 41)}, nil
				})
				before := time.Now()
				_, err := acquired.ErrorHistory(caller, historyDispatchTestTarget)
				after := time.Now()
				if err != nil {
					t.Fatalf("history: %v", err)
				}
				if len(deadlines) != 1 {
					t.Fatalf("bus sends = %d, want 1", len(deadlines))
				}
				got, ok := deadlines[0], present[0]
				switch {
				case tc.want == 0 && !hasCaller:
					if ok {
						t.Errorf("bus deadline = %v, want none (no configured bound, no caller deadline)", got)
					}
				case hasCaller && (tc.want == 0 || callerDeadline.Before(before.Add(tc.want))):
					if !ok || !got.Equal(callerDeadline) {
						t.Errorf("bus deadline = %v, %v, want caller deadline %v", got, ok, callerDeadline)
					}
				default:
					if !ok || got.Before(before.Add(tc.want)) || got.After(after.Add(tc.want)) {
						t.Errorf("bus deadline = %v, %v, want within [%v, %v] (start + %v)", got, ok, before.Add(tc.want), after.Add(tc.want), tc.want)
					}
				}
				if !slices.EqualFunc(requests, [][]byte{{1, 1}}, bytes.Equal) {
					t.Errorf("bus requests = %x, want one initial history read", requests)
				}
			})
		}
	}
}

func TestAcquisitionHistoryDispatchBudget(t *testing.T) {
	for _, tc := range []struct {
		name      string
		timeout   time.Duration
		wantIndex int
		wantError string
	}{
		{name: "configured window expires first", timeout: historyDispatchSemanticBudget, wantIndex: 0, wantError: context.DeadlineExceeded.Error()},
		{name: "larger configured value", timeout: historyDispatchGenerousBudget, wantIndex: 1, wantError: ebuserrors.ErrTimeout.Error()},
		{name: "zero adds no bound", wantIndex: 1, wantError: ebuserrors.ErrTimeout.Error()},
	} {
		for _, lent := range []bool{false, true} {
			name := tc.name + "/owned"
			if lent {
				name = tc.name + "/lent"
			}
			t.Run(name, func(t *testing.T) {
				ctx, acquired, bus, wire := newHistoryDispatchAcquisition(t, tc.timeout, lent)
				ready, release := make(chan struct{}), make(chan struct{})
				releaseReply := sync.OnceFunc(func() { close(release) })
				t.Cleanup(releaseReply)
				wire.holdHistoryReply = func() {
					close(ready)
					select {
					case <-release:
					case <-ctx.Done():
					}
				}
				done := startHistoryDispatch(ctx, acquired)
				awaitHistoryDispatch(t, ctx, ready)
				if tc.wantIndex == 1 {
					// Give the same valid reply only after a full semantic request window.
					semanticWindow, cancel := context.WithTimeout(ctx, historyDispatchSemanticBudget)
					defer cancel()
					awaitHistoryDispatch(t, ctx, semanticWindow.Done())
					releaseReply()
				}
				result := awaitHistoryDispatch(t, ctx, done)
				releaseReply()
				assertHistoryDispatchResult(t, result, tc.wantIndex)
				if !strings.Contains(result.list.Failure.Message, tc.wantError) {
					t.Fatalf("failure = %+v, want detail %q", result.list.Failure, tc.wantError)
				}
				assertHistoryDispatchFrames(t, ctx, bus, wire, false, tc.wantIndex+1)
			})
		}
	}
}

func TestAcquisitionHistoryDispatchWithAndWithoutPollContention(t *testing.T) {
	for _, dedicated := range []bool{false, true} {
		for _, inProgress := range []bool{false, true} {
			lock, poll := "shared gate", "poll released"
			if dedicated {
				lock = "dedicated gate"
			}
			if inProgress {
				poll = "poll in progress"
			}
			t.Run(lock+"/"+poll, func(t *testing.T) {
				ctx, acquired, bus, wire := newHistoryDispatchAcquisition(t, historyDispatchGenerousBudget, false)
				queued := make(chan struct{})
				if dedicated {
					acquired.dispatcher.readMu = &sync.Mutex{}
					acquired.dispatcher.bus = historyDispatchSend(func(ctx context.Context, frame protocol.Frame) (*protocol.Frame, error) {
						if bytes.Equal(frame.Data, []byte{1, 1, 0}) {
							ctx = queuedProbe{ctx, new(sync.Once), queued}
						}
						return bus.Send(ctx, frame)
					})
				}
				pollEntered, release := make(chan struct{}), make(chan struct{})
				releasePoll := sync.OnceFunc(func() { close(release) })
				t.Cleanup(releasePoll)
				wire.holdPollReply = func() {
					close(pollEntered)
					select {
					case <-release:
					case <-ctx.Done():
					}
				}
				pollDone := make(chan bool, 1)
				pollCtx := admittedDispatch(t, acquired, ctx)
				go func() {
					pollDone <- acquired.poller.readCurrentError(pollCtx, historyDispatchPollTarget).Admitted
				}()
				awaitHistoryDispatch(t, ctx, pollEntered)
				if !inProgress {
					releasePoll()
					if !awaitHistoryDispatch(t, ctx, pollDone) {
						t.Fatal("released poll did not decode its reply")
					}
				}

				done := startHistoryDispatch(ctx, acquired)
				if inProgress {
					if dedicated {
						awaitHistoryDispatch(t, ctx, queued)
					} else {
						awaitHistoryGate(t, ctx, acquired)
					}
					releasePoll()
					if !awaitHistoryDispatch(t, ctx, pollDone) {
						t.Fatal("in-progress poll did not decode its reply")
					}
				}
				assertHistoryDispatchResult(t, awaitHistoryDispatch(t, ctx, done), 1)
				assertHistoryDispatchFrames(t, ctx, bus, wire, true, 2)
			})
		}
	}
}

func TestAcquisitionHistoryDispatchHonorsCallerDeadline(t *testing.T) {
	ctx, acquired, bus, wire := newHistoryDispatchAcquisition(t, historyDispatchGenerousBudget, false)
	caller, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	deadline, _ := caller.Deadline()
	acquired.dispatcher.bus = historyDispatchSend(func(ctx context.Context, frame protocol.Frame) (*protocol.Frame, error) {
		if got, ok := ctx.Deadline(); !ok || !got.Equal(deadline) {
			t.Errorf("bus deadline = %v, %v, want caller deadline %v", got, ok, deadline)
		}
		return bus.Send(ctx, frame)
	})
	if _, err := acquired.ErrorHistory(caller, historyDispatchTestTarget); err != nil {
		t.Fatalf("history with shorter caller deadline: %v", err)
	}

	acquired.LockDispatcher()
	releaseGate := sync.OnceFunc(acquired.UnlockDispatcher)
	defer releaseGate()
	queuedCaller, cancelQueued := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancelQueued()
	done := startHistoryDispatch(queuedCaller, acquired)
	awaitHistoryGate(t, ctx, acquired)
	awaitHistoryDispatch(t, ctx, queuedCaller.Done())
	releaseGate()
	result := awaitHistoryDispatch(t, ctx, done)
	assertHistoryDispatchResult(t, result, 0)
	if !strings.Contains(result.list.Failure.Message, context.DeadlineExceeded.Error()) {
		t.Fatalf("failure = %+v, want caller deadline exceeded", result.list.Failure)
	}
	// The initial single read has no explicit index. The expired list adds no frame.
	assertHistoryWireRequests(t, ctx, bus, wire, [][]byte{{historyDispatchTestSource, historyDispatchTestTarget, 0xb5, 3, 2, 1, 1}})
}

func TestAcquisitionHistoryDispatchDisconnectFencesCleanup(t *testing.T) {
	ctx, acquired, bus, wire := newHistoryDispatchAcquisition(t, historyDispatchGenerousBudget, false)
	acquired.Runtime().EBusDriverActivated(2)
	b503session.ReleaseRestartFenceForTest(acquired.History())
	target := byte(historyDispatchTestTarget)
	enabled, err := acquired.LiveMonitor(ctx, "enable", "", target)
	if err != nil || enabled.IssuerToken == "" {
		t.Fatalf("enable = %+v, %v", enabled, err)
	}
	acquired.LockDispatcher()
	releaseGate := sync.OnceFunc(acquired.UnlockDispatcher)
	defer releaseGate()
	done := make(chan *B503ReadError, 1)
	go func() {
		_, err := acquired.LiveMonitor(ctx, "disable", enabled.IssuerToken, target)
		done <- err
	}()
	awaitHistoryGate(t, ctx, acquired)
	acquired.Runtime().EBusDriverWithdrawn(1)
	if pending, ok := acquired.History().PendingOperation(); !ok || pending.Kind != b503session.OperationDisable || pending.Emitted {
		t.Fatalf("disable after stale withdrawal = %+v, present=%t", pending, ok)
	}
	acquired.Runtime().EBusDriverWithdrawn(2)
	releaseGate()
	if err := awaitHistoryDispatch(t, ctx, done); err == nil || err.Code != "TRANSPORT_DOWN" {
		t.Fatalf("disable after current withdrawal = %v, want TRANSPORT_DOWN", err)
	}
	acquired.Runtime().EBusDriverActivated(3)
	cleanup, ok := acquired.History().CleanupObligation()
	if !ok || cleanup.Target != target || cleanup.TransportEpoch != 2 || cleanup.LastEmitted || acquired.History().IsOwned() {
		t.Fatalf("cleanup after reconnect = %+v, present=%t, want retained fence without a stale write", cleanup, ok)
	}
	if _, err := acquired.LiveMonitor(ctx, "enable", "", target); err == nil || err.Code != "UNKNOWN" {
		t.Fatalf("enable against retained cleanup = %v, want UNKNOWN", err)
	}
	assertHistoryWireRequests(t, ctx, bus, wire, [][]byte{{historyDispatchTestSource, target, 0xb5, 3, 2, 0, 3}})
}

type historyDispatchSend func(context.Context, protocol.Frame) (*protocol.Frame, error)

func (fn historyDispatchSend) Send(ctx context.Context, frame protocol.Frame) (*protocol.Frame, error) {
	return fn(ctx, frame)
}

type historyDispatchTestWire struct {
	zoneWire
	holdPollReply    func()
	holdHistoryReply func()
	noReply          bool
}

func (w *historyDispatchTestWire) respondToHistoryDispatch(frame []byte) []byte {
	switch {
	case bytes.Equal(frame[5:], []byte{0, 1}):
		w.holdPollReply()
		return historyBody(0, 41)[1:]
	case bytes.Equal(frame[5:], []byte{1, 1, 0}):
		if w.holdHistoryReply != nil {
			w.holdHistoryReply()
		}
		return historyBody(0, 41)
	case bytes.Equal(frame[5:], []byte{1, 1}):
		return historyBody(0, 41)
	case bytes.Equal(frame[5:], []byte{0, 3}):
		return []byte{1, 0}
	case bytes.Equal(frame[5:], []byte{1, 1, 1}):
		w.noReply = true
		return nil
	default:
		return nil
	}
}

func (w *historyDispatchTestWire) ReadByte() (byte, error) {
	b, err := w.zoneWire.ReadByte()
	// zoneWire queues a NAK for a nil response. Model silence at that read.
	if w.noReply && err == nil && b == protocol.SymbolNack && len(w.received) == 0 {
		w.noReply = false
		return 0, ebuserrors.ErrTimeout
	}
	return b, err
}

func newHistoryDispatchAcquisition(t *testing.T, timeout time.Duration, lent bool) (context.Context, *Acquisition, *protocol.Bus, *historyDispatchTestWire) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	wire := &historyDispatchTestWire{holdPollReply: func() {}}
	wire.respond = wire.respondToHistoryDispatch
	bus := protocol.NewBus(wire, protocol.BusConfig{}, 0)
	bus.Run(ctx)
	acquired := NewAcquisition(Config{
		ScanSource: historyDispatchTestSource, SemanticRequestTimeout: timeout,
	}, Substrate{Bus: bus, Transport: wire, Lent: lent, Registry: registry.NewDeviceRegistry(nil)})
	acquired.Admit(historyDispatchTestSource, historyDispatchPollTarget)
	t.Cleanup(func() {
		acquired.Suspend()
		acquired.History().ResetForRestart()
		cancel()
		awaitHistoryDispatch(t, context.Background(), bus.Done())
	})
	return ctx, acquired, bus, wire
}

type historyDispatchResult struct {
	list B503HistoryList
	err  *B503ReadError
}

func startHistoryDispatch(ctx context.Context, acquired *Acquisition) <-chan historyDispatchResult {
	done := make(chan historyDispatchResult, 1)
	go func() {
		limit := 2
		list, err := acquired.ErrorsHistoryListWithLimit(ctx, historyDispatchTestTarget, &limit)
		done <- historyDispatchResult{list, err}
	}()
	return done
}

func awaitHistoryDispatch[T any](t *testing.T, ctx context.Context, ready <-chan T) T {
	t.Helper()
	select {
	case value := <-ready:
		return value
	case <-ctx.Done():
		t.Fatalf("waiting for dispatch event: %v", ctx.Err())
	case <-hangGuard(t):
		t.Fatal("timed out waiting for dispatch event")
	}
	var zero T
	return zero
}

func awaitHistoryGate(t *testing.T, ctx context.Context, acquired *Acquisition) {
	t.Helper()
	for acquired.DispatcherWaiting() == 0 {
		if err := ctx.Err(); err != nil {
			t.Fatalf("dispatch did not wait at the shared gate: %v", err)
		}
		runtime.Gosched()
	}
}

func assertHistoryDispatchResult(t *testing.T, result historyDispatchResult, wantIndex int) {
	t.Helper()
	list := result.list
	if result.err != nil || len(list.Records) != wantIndex || list.Failure == nil ||
		list.Failure.Index != wantIndex || list.Failure.Code != "UPSTREAM_RPC_FAILED" {
		t.Fatalf("history = %+v, failure = %+v, error = %v, want %d records and UPSTREAM_RPC_FAILED at index %d",
			list.Records, list.Failure, result.err, wantIndex, wantIndex)
	}
	if wantIndex == 1 {
		record := list.Records[0]
		if record.Index != 0 {
			t.Fatalf("returned record index = %d, want 0", record.Index)
		}
		assertB503Slots(t, B503Current{Slots: record.Slots, FirstActiveError: record.FirstActiveError}, nil, []int{41, -1, -1, -1, -1}, 41)
	}
}

func assertHistoryDispatchFrames(t *testing.T, ctx context.Context, bus *protocol.Bus, wire *historyDispatchTestWire, poll bool, count int) {
	t.Helper()
	var want [][]byte
	if poll {
		want = append(want, []byte{historyDispatchTestSource, historyDispatchPollTarget, 0xb5, 3, 2, 0, 1})
	}
	for i := 0; i < count; i++ {
		want = append(want, []byte{historyDispatchTestSource, historyDispatchTestTarget, 0xb5, 3, 3, 1, 1, byte(i)})
	}
	assertHistoryWireRequests(t, ctx, bus, wire, want)
}

func assertHistoryWireRequests(t *testing.T, ctx context.Context, bus *protocol.Bus, wire *historyDispatchTestWire, want [][]byte) {
	t.Helper()
	// Drain any request whose caller timed out before the bus loop settled it.
	if err := bus.RawTransportOp(ctx, func(_ transport.RawTransport) error { return nil }); err != nil {
		t.Fatalf("drain history bus: %v", err)
	}
	wire.mu.Lock()
	defer wire.mu.Unlock()
	if !slices.EqualFunc(wire.frames, want, bytes.Equal) {
		t.Fatalf("wire requests = %x, want %x", wire.frames, want)
	}
}
