package owner

import (
	"bytes"
	"context"
	"errors"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner/b503session"
)

// enableHistoryDispatchMonitor admits the live monitor on the acquisition and
// returns once the single enable frame is on the wire. The enable is setup: it
// does not run under the configured request window, which a test may set short
// to expire a later read and which a loaded computer can exceed on a successful
// exchange. The configured window is back in force on return.
func enableHistoryDispatchMonitor(t *testing.T, ctx context.Context, acquired *Acquisition) {
	t.Helper()
	acquired.Runtime().EBusDriverActivated(2)
	b503session.ReleaseRestartFenceForTest(acquired.History())
	configured := acquired.dispatcher.requestTimeout
	acquired.dispatcher.requestTimeout = historyDispatchGenerousBudget
	defer func() { acquired.dispatcher.requestTimeout = configured }()
	enabled, err := acquired.LiveMonitor(ctx, "enable", "", historyDispatchTestTarget)
	if err != nil || enabled.IssuerToken == "" {
		t.Fatalf("enable = %+v, %v", enabled, err)
	}
}

// awaitHistoryCleanupAttempt waits until the manager has recorded the outcome of
// the autonomous disable and returns the obligation it retained. The outcome
// is read from the one obligation snapshot, so a recorded attempt whose outcome
// is not stored yet is never mistaken for a settled one.
func awaitHistoryCleanupAttempt(t *testing.T, ctx context.Context, acquired *Acquisition) b503session.CleanupObligationSnapshot {
	t.Helper()
	for {
		cleanup, ok := acquired.History().CleanupObligation()
		if ok && cleanup.LastAttempted && (cleanup.LastEmitted || cleanup.LastErr != nil || cleanup.LastNative != 0) {
			return cleanup
		}
		select {
		case <-ctx.Done():
			t.Fatalf("cleanup attempt did not settle: %v", ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
}

// expireHistoryIdleTimer lets the manager's own timer callback drive the cleanup.
func expireHistoryIdleTimer(acquired *Acquisition) {
	b503session.ArmIdleExpiryForTest(acquired.History(), time.Millisecond)
}

// A poll that holds the shared gate past the ordinary request window must not
// consume the autonomous disable: the one disable goes out when the gate opens,
// and the recorded outcome is the actual one.
func TestAcquisitionIdleCleanupSurvivesHeldPollPastRequestWindow(t *testing.T) {
	ctx, acquired, bus, wire := newHistoryDispatchAcquisition(t, historyDispatchSemanticBudget, false)
	enableHistoryDispatchMonitor(t, ctx, acquired)
	acquired.LockDispatcher()
	released := false
	defer func() {
		if !released {
			acquired.UnlockDispatcher()
		}
	}()
	expireHistoryIdleTimer(acquired)
	awaitHistoryGate(t, ctx, acquired)
	// Hold the gate until the ordinary request window is long over, still far
	// inside the manager's cleanup budget.
	awaitHistoryDispatch(t, ctx, time.After(3*historyDispatchSemanticBudget))
	if cleanup, _ := acquired.History().CleanupObligation(); cleanup.LastEmitted {
		t.Fatalf("cleanup emitted while the gate was held: %+v", cleanup)
	}
	acquired.UnlockDispatcher()
	released = true
	cleanup := awaitHistoryCleanupAttempt(t, ctx, acquired)
	if !cleanup.LastEmitted || cleanup.LastNative != b503session.NativeACK || cleanup.LastErr != nil {
		t.Fatalf("cleanup outcome = %+v, want emitted ACK without error", cleanup)
	}
	if acquired.History().IsOwned() {
		t.Fatal("session still owned after the autonomous disable")
	}
	enable := []byte{historyDispatchTestSource, historyDispatchTestTarget, 0xb5, 3, 2, 0, 3}
	disable := []byte{historyDispatchTestSource, historyDispatchTestTarget, 0xb5, 3, 2, 0, 3}
	assertHistoryWireRequests(t, ctx, bus, wire, [][]byte{enable, disable})
}

// The autonomous disable reaches the bus with the manager's cleanup budget as
// its deadline, whatever shorter request window is configured, so a poll that
// releases the gate later than that window cannot consume it unsent. The
// deadline is read at the send boundary, with no wait on a real-time hold.
func TestAcquisitionIdleCleanupBusDeadlineIsCleanupBudget(t *testing.T) {
	const cleanupBudget = 5 * time.Second // b503session cleanup budget
	for _, lent := range []bool{false, true} {
		name := "owned"
		if lent {
			name = "lent"
		}
		t.Run(name, func(t *testing.T) {
			ctx, acquired, _, _ := newHistoryDispatchAcquisition(t, historyDispatchSemanticBudget, lent)
			enableHistoryDispatchMonitor(t, ctx, acquired)
			deadlines := make(chan time.Time, 1)
			acquired.dispatcher.bus = historyDispatchSend(func(ctx context.Context, frame protocol.Frame) (*protocol.Frame, error) {
				got, ok := ctx.Deadline()
				if !ok {
					got = time.Time{}
				}
				deadlines <- got
				return &protocol.Frame{Data: []byte{1, 0}}, nil
			})
			before := time.Now()
			expireHistoryIdleTimer(acquired)
			got := awaitHistoryDispatch(t, ctx, deadlines)
			after := time.Now()
			if got.Before(before.Add(cleanupBudget)) || got.After(after.Add(cleanupBudget)) {
				t.Fatalf("cleanup bus deadline = %v, want within [%v, %v] (start + cleanup budget, not the %v request window)",
					got, before.Add(cleanupBudget), after.Add(cleanupBudget), historyDispatchSemanticBudget)
			}
			awaitHistoryCleanupAttempt(t, ctx, acquired)
		})
	}
}

// A transport rollover while the disable waits for the gate cancels it: the
// obligation stays retained and nothing is sent when the gate opens.
func TestAcquisitionIdleCleanupDoesNotEmitLateAfterTransportRollover(t *testing.T) {
	ctx, acquired, bus, wire := newHistoryDispatchAcquisition(t, historyDispatchSemanticBudget, false)
	enableHistoryDispatchMonitor(t, ctx, acquired)
	acquired.LockDispatcher()
	released := false
	defer func() {
		if !released {
			acquired.UnlockDispatcher()
		}
	}()
	expireHistoryIdleTimer(acquired)
	awaitHistoryGate(t, ctx, acquired)
	acquired.Runtime().EBusDriverActivated(3)
	acquired.UnlockDispatcher()
	released = true
	cleanup := awaitHistoryCleanupAttempt(t, ctx, acquired)
	if cleanup.LastEmitted {
		t.Fatalf("cleanup after transport loss = %+v, want no emission", cleanup)
	}
	enable := []byte{historyDispatchTestSource, historyDispatchTestTarget, 0xb5, 3, 2, 0, 3}
	assertHistoryWireRequests(t, ctx, bus, wire, [][]byte{enable})
}

// The cleanup budget cancelling a disable that still waits for the gate leaves
// nothing to send when the gate opens, whatever the ordinary request timeout.
func TestAutomaticCleanupDispatchNotEmittedAfterCancellation(t *testing.T) {
	for _, timeout := range []time.Duration{0, historyDispatchSemanticBudget} {
		ctx, acquired, bus, wire := newHistoryDispatchAcquisition(t, timeout, false)
		acquired.LockDispatcher()
		cleanupCtx, cancel := context.WithCancel(ctx)
		done := make(chan B503DispatchOutcome, 1)
		go func() {
			done <- acquired.dispatcher.invokeAutomaticCleanup(cleanupCtx, historyDispatchTestTarget, []byte{0, 3})
		}()
		awaitHistoryGate(t, ctx, acquired)
		cancel()
		acquired.UnlockDispatcher()
		outcome := awaitHistoryDispatch(t, ctx, done)
		if outcome.Emitted || outcome.Err == nil {
			t.Fatalf("timeout %v: outcome after cancellation = %+v, want an unsent error", timeout, outcome)
		}
		assertHistoryWireRequests(t, ctx, bus, wire, nil)
	}
}

// delayedGate wraps the dispatcher's lock so the nth acquisition meets a gate
// that stays held for a fixed time, as a poll exchange that starts first.
type delayedGate struct {
	inner   sync.Locker
	n       atomic.Int32
	delayAt int32
	delay   time.Duration
}

func (g *delayedGate) Lock() {
	if g.n.Add(1) == g.delayAt {
		time.Sleep(g.delay)
	}
	g.inner.Lock()
}

func (g *delayedGate) Unlock() { g.inner.Unlock() }

// An idle expiry deferred to a failing monitor read still sends its one
// disable with the cleanup budget: a poll that holds the gate past the ordinary
// request window when that disable starts must not consume the attempt unsent.
func TestAcquisitionDeferredIdleCleanupSurvivesHeldPollPastRequestWindow(t *testing.T) {
	ctx, acquired, bus, wire := newHistoryDispatchAcquisition(t, historyDispatchSemanticBudget, false)
	// Acquisitions of the gate: the enable, the read, then the disable.
	acquired.dispatcher.readMu = &delayedGate{inner: acquired.gate, delayAt: 3, delay: 3 * historyDispatchSemanticBudget}
	enableHistoryDispatchMonitor(t, ctx, acquired)
	acquired.LockDispatcher()
	released := false
	defer func() {
		if !released {
			acquired.UnlockDispatcher()
		}
	}()
	readDone := make(chan *B503ReadError, 1)
	go func() {
		_, err := acquired.LiveMonitor(ctx, "read", "", historyDispatchTestTarget)
		readDone <- err
	}()
	awaitHistoryGate(t, ctx, acquired)
	// The timer elapses while the read waits, so the expiry is deferred to it.
	expireHistoryIdleTimer(acquired)
	for !b503session.IdleExpiryPendingForTest(acquired.History()) {
		if err := ctx.Err(); err != nil {
			t.Fatalf("idle timer did not elapse under the read: %v", err)
		}
		runtime.Gosched()
	}
	// Keep the read behind the gate past both the idle window and its own
	// request window, so it fails without sending.
	awaitHistoryDispatch(t, ctx, time.After(2*historyDispatchSemanticBudget))
	acquired.UnlockDispatcher()
	released = true
	if err := awaitHistoryDispatch(t, ctx, readDone); err == nil {
		t.Fatal("read past its request window succeeded, want a failure")
	}
	cleanup := awaitHistoryCleanupAttempt(t, ctx, acquired)
	if !cleanup.LastEmitted || cleanup.LastNative != b503session.NativeACK || cleanup.LastErr != nil {
		t.Fatalf("deferred cleanup outcome = %+v, want emitted ACK without error", cleanup)
	}
	enable := []byte{historyDispatchTestSource, historyDispatchTestTarget, 0xb5, 3, 2, 0, 3}
	assertHistoryWireRequests(t, ctx, bus, wire, [][]byte{enable, enable})
}

// heldGate makes the nth acquisition of the dispatcher lock report itself and
// wait for an explicit release before it contends for the shared gate.
type heldGate struct {
	inner   sync.Locker
	n       atomic.Int32
	holdAt  int32
	entered chan struct{}
	release func()
	wait    chan struct{}
}

func newHeldGate(t *testing.T, inner sync.Locker, holdAt int32) *heldGate {
	t.Helper()
	g := &heldGate{inner: inner, holdAt: holdAt, entered: make(chan struct{}), wait: make(chan struct{})}
	g.release = sync.OnceFunc(func() { close(g.wait) })
	t.Cleanup(g.release)
	return g
}

func (g *heldGate) Lock() {
	if g.n.Add(1) == g.holdAt {
		close(g.entered)
		<-g.wait
	}
	g.inner.Lock()
}

func (g *heldGate) Unlock() { g.inner.Unlock() }

// A withdrawal of the current generation cancels the ownerless idle disable that
// still waits behind the poll lock, with no further activation: the lock opening
// later sends nothing and the obligation stays retained. A withdrawal of an
// earlier generation leaves it alone and the disable goes out.
func TestAcquisitionIdleCleanupCurrentWithdrawalCancelsHeldDisable(t *testing.T) {
	for _, current := range []bool{true, false} {
		name := "stale generation"
		if current {
			name = "current generation"
		}
		t.Run(name, func(t *testing.T) {
			ctx, acquired, bus, wire := newHistoryDispatchAcquisition(t, historyDispatchSemanticBudget, false)
			enableHistoryDispatchMonitor(t, ctx, acquired)
			acquired.LockDispatcher()
			released := false
			defer func() {
				if !released {
					acquired.UnlockDispatcher()
				}
			}()
			expireHistoryIdleTimer(acquired)
			awaitHistoryGate(t, ctx, acquired)
			if current {
				acquired.Runtime().EBusDriverWithdrawn(2)
			} else {
				acquired.Runtime().EBusDriverWithdrawn(1)
			}
			// Hold the lock past the ordinary request window, as a long poll exchange.
			awaitHistoryDispatch(t, ctx, time.After(2*historyDispatchSemanticBudget))
			acquired.UnlockDispatcher()
			released = true
			cleanup := awaitHistoryCleanupAttempt(t, ctx, acquired)
			enable := []byte{historyDispatchTestSource, historyDispatchTestTarget, 0xb5, 3, 2, 0, 3}
			if !current {
				if !cleanup.LastEmitted || cleanup.LastNative != b503session.NativeACK || cleanup.LastErr != nil {
					t.Fatalf("cleanup after stale withdrawal = %+v, want emitted ACK", cleanup)
				}
				assertHistoryWireRequests(t, ctx, bus, wire, [][]byte{enable, enable})
				return
			}
			if cleanup.LastEmitted || cleanup.LastErr == nil || cleanup.Target != historyDispatchTestTarget {
				t.Fatalf("cleanup after current withdrawal = %+v, want an unsent attempt on the retained obligation", cleanup)
			}
			if acquired.History().IsOwned() {
				t.Fatal("session owned after withdrawal")
			}
			assertHistoryWireRequests(t, ctx, bus, wire, [][]byte{enable})
		})
	}
}

// awaitWithdrawalOrdered waits, without a clock, until the withdrawal either
// returned (done closed) or is blocked in the session manager on a lock. It
// reports whether it returned.
func awaitWithdrawalOrdered(t *testing.T, done <-chan struct{}) bool {
	t.Helper()
	buf := make([]byte, 1<<20)
	for {
		select {
		case <-done:
			return true
		default:
		}
		n := runtime.Stack(buf, true)
		for _, goroutine := range strings.Split(string(buf[:n]), "\n\n") {
			if strings.Contains(goroutine, "(*Manager).OnTransportDisconnect") && strings.Contains(goroutine, "(*Mutex).Lock") {
				return false
			}
		}
		runtime.Gosched()
	}
}

// The production dispatcher holds the emission fence from admission through
// bus.Send. A withdrawal of the current generation that arrives after the
// ownerless idle disable was admitted, but before its send started, is ordered
// against that interval: no send starts after the withdrawal returned, and the
// send keeps its real outcome. A withdrawal of an earlier generation is inert
// and returns without waiting.
func TestAcquisitionIdleCleanupAdmittedSendOrdersAgainstWithdrawal(t *testing.T) {
	for _, current := range []bool{true, false} {
		name := "stale generation"
		if current {
			name = "current generation"
		}
		t.Run(name, func(t *testing.T) {
			ctx, acquired, bus, wire := newHistoryDispatchAcquisition(t, historyDispatchSemanticBudget, false)
			enableHistoryDispatchMonitor(t, ctx, acquired)
			admitted, proceed := make(chan struct{}), make(chan struct{})
			acquired.dispatcher.afterPendingEmission = func() {
				close(admitted)
				<-proceed
			}
			t.Cleanup(func() {
				select {
				case <-proceed:
				default:
					close(proceed)
				}
			})
			expireHistoryIdleTimer(acquired)
			awaitHistoryDispatch(t, ctx, admitted)
			generation := uint64(1)
			if current {
				generation = 2
			}
			withdrawn := make(chan struct{})
			go func() {
				acquired.Runtime().EBusDriverWithdrawn(generation)
				close(withdrawn)
			}()
			returnedEarly := awaitWithdrawalOrdered(t, withdrawn)
			if returnedEarly == current {
				t.Fatalf("withdrawal returned before the admitted send = %t, want %t", returnedEarly, !current)
			}
			close(proceed)
			awaitHistoryDispatch(t, ctx, withdrawn)
			cleanup := awaitHistoryCleanupAttempt(t, ctx, acquired)
			if !cleanup.LastEmitted || cleanup.LastNative != b503session.NativeACK || cleanup.LastErr != nil {
				t.Fatalf("cleanup outcome = %+v, want the real emitted ACK of the entered send", cleanup)
			}
			enable := []byte{historyDispatchTestSource, historyDispatchTestTarget, 0xb5, 3, 2, 0, 3}
			assertHistoryWireRequests(t, ctx, bus, wire, [][]byte{enable, enable})
		})
	}
}

// The synchronous cleanup that follows a caller's failed enable is not the idle
// timer's work. While its disable waits for the bus reply, a withdrawal of the
// current generation returns at once and does not wait for that reply; the
// entered send keeps its real native result, and nothing is sent afterwards.
func TestAcquisitionFailedEnableCleanupDoesNotBlockWithdrawal(t *testing.T) {
	ctx, acquired, bus, wire := newHistoryDispatchAcquisition(t, historyDispatchGenerousBudget, false)
	acquired.Runtime().EBusDriverActivated(2)
	b503session.ReleaseRestartFenceForTest(acquired.History())

	var sends atomic.Int32
	inCleanup, proceed := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(proceed) })
	t.Cleanup(release)
	realBus := acquired.dispatcher.bus
	acquired.dispatcher.bus = historyDispatchSend(func(sendCtx context.Context, frame protocol.Frame) (*protocol.Frame, error) {
		if sends.Add(1) == 1 {
			return nil, errors.New("synthetic enable failure")
		}
		close(inCleanup)
		<-proceed
		return realBus.Send(sendCtx, frame)
	})

	enableDone := make(chan *B503ReadError, 1)
	go func() {
		_, err := acquired.LiveMonitor(ctx, "enable", "", historyDispatchTestTarget)
		enableDone <- err
	}()
	// The failed enable's own cleanup disable is now inside the bus.
	awaitHistoryDispatch(t, ctx, inCleanup)

	withdrawn := make(chan struct{})
	go func() {
		acquired.Runtime().EBusDriverWithdrawn(2)
		close(withdrawn)
	}()
	if !awaitWithdrawalOrdered(t, withdrawn) {
		t.Fatal("current-generation withdrawal waited for the reply of a failed enable's synchronous cleanup")
	}
	if cleanup, ok := acquired.History().CleanupObligation(); !ok || cleanup.LastEmitted {
		t.Fatalf("obligation before the reply = %+v (present=%t), want it retained with no outcome yet", cleanup, ok)
	}
	release()
	if err := awaitHistoryDispatch(t, ctx, enableDone); err == nil || !strings.Contains(err.Message, "synthetic enable failure") {
		t.Fatalf("enable result = %v, want the original failure", err)
	}
	cleanup := awaitHistoryCleanupAttempt(t, ctx, acquired)
	if !cleanup.LastEmitted || cleanup.LastNative != b503session.NativeACK || !cleanup.OriginEmitted {
		t.Fatalf("cleanup outcome = %+v, want the real emitted ACK of the entered send", cleanup)
	}
	if got := sends.Load(); got != 2 {
		t.Fatalf("bus sends = %d, want the failed enable and its one cleanup disable", got)
	}
	assertHistoryWireRequests(t, ctx, bus, wire, [][]byte{{historyDispatchTestSource, historyDispatchTestTarget, 0xb5, 3, 2, 0, 3}})
}

// triggeredDeadline is a caller context whose deadline passes when the test calls
// expire. The contexts derived from it have ended before Done closes, so a
// waiter on Done never meets a derived context that is still live.
type triggeredDeadline struct {
	context.Context
	done chan struct{}

	mu      sync.Mutex
	err     error
	derived []func()
}

func newTriggeredDeadline(parent context.Context) (*triggeredDeadline, func()) {
	d := &triggeredDeadline{Context: parent, done: make(chan struct{})}
	return d, sync.OnceFunc(func() {
		d.mu.Lock()
		d.err = context.DeadlineExceeded
		derived := d.derived
		d.mu.Unlock()
		for _, end := range derived {
			end()
		}
		close(d.done)
	})
}

func (d *triggeredDeadline) Done() <-chan struct{} { return d.done }

func (d *triggeredDeadline) Err() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.err
}

// AfterFunc lets the context package end a derived context as part of expire. A
// call after expire runs end at once, on its own goroutine.
func (d *triggeredDeadline) AfterFunc(end func()) func() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err != nil {
		go end()
		return func() bool { return false }
	}
	position := len(d.derived)
	d.derived = append(d.derived, end)
	return func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.err != nil {
			return false
		}
		d.derived[position] = func() {}
		return true
	}
}

// An idle expiry deferred to a failing public read keeps the one disable the
// timer owes, with the manager's cleanup budget and not the caller's deadline
// or the request window. Without an elapsed timer the failing read triggers no
// disable. The read result, the frames on the wire and the retained outcome are
// asserted exactly; the gate is held by events, not long sleeps.
func TestAcquisitionDeferredIdleExpiryAfterFailingRead(t *testing.T) {
	enable := []byte{historyDispatchTestSource, historyDispatchTestTarget, 0xb5, 3, 2, 0, 3}
	for _, tc := range []struct {
		name       string
		configured time.Duration
		caller     bool // the caller deadline passes while the read waits at the gate
		emitted    bool // the read reaches the bus and fails there
		timer      bool // the idle timer elapsed under the read
		readText   string
	}{
		{name: "unsent read past the caller deadline", configured: historyDispatchGenerousBudget, caller: true, timer: true, readText: "context deadline exceeded"},
		{name: "unsent read past the registered timeout", configured: historyDispatchSemanticBudget, timer: true, readText: "context deadline exceeded"},
		{name: "emitted read failure", configured: historyDispatchGenerousBudget, emitted: true, timer: true, readText: "synthetic read failure"},
		{name: "unsent read past the caller deadline, no elapsed timer", configured: historyDispatchGenerousBudget, caller: true, readText: "context deadline exceeded"},
		{name: "emitted read failure, no elapsed timer", configured: historyDispatchGenerousBudget, emitted: true, readText: "synthetic read failure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, acquired, bus, wire := newHistoryDispatchAcquisition(t, tc.configured, false)
			gate := newHeldGate(t, acquired.gate, 3) // enable, read, then the disable
			acquired.dispatcher.readMu = gate
			enableHistoryDispatchMonitor(t, ctx, acquired)

			var mu sync.Mutex
			var sends [][]byte
			inSend, proceed := make(chan struct{}), make(chan struct{})
			releaseRead := sync.OnceFunc(func() { close(proceed) })
			t.Cleanup(releaseRead)
			realBus := acquired.dispatcher.bus
			acquired.dispatcher.bus = historyDispatchSend(func(sendCtx context.Context, frame protocol.Frame) (*protocol.Frame, error) {
				mu.Lock()
				sends = append(sends, append([]byte{frame.Source, frame.Target, frame.Primary, frame.Secondary, byte(len(frame.Data))}, frame.Data...))
				first := len(sends) == 1
				mu.Unlock()
				if tc.emitted && first {
					close(inSend)
					<-proceed
					return nil, errors.New("synthetic read failure")
				}
				return realBus.Send(sendCtx, frame)
			})

			caller, expire := ctx, func() {}
			if tc.caller {
				caller, expire = newTriggeredDeadline(ctx)
			}
			defer expire()
			readDone := make(chan *B503ReadError, 1)
			if !tc.emitted {
				acquired.LockDispatcher()
			}
			released := tc.emitted
			defer func() {
				if !released {
					acquired.UnlockDispatcher()
				}
			}()
			go func() {
				_, err := acquired.LiveMonitor(caller, "read", "", historyDispatchTestTarget)
				readDone <- err
			}()
			if tc.emitted {
				awaitHistoryDispatch(t, ctx, inSend)
			} else {
				awaitHistoryGate(t, ctx, acquired)
			}
			if tc.timer {
				expireHistoryIdleTimer(acquired)
				for !b503session.IdleExpiryPendingForTest(acquired.History()) {
					if err := ctx.Err(); err != nil {
						t.Fatalf("idle timer did not elapse under the read: %v", err)
					}
					runtime.Gosched()
				}
			}
			if !tc.emitted {
				// The read waits behind the held gate until the window that bounds it is
				// over: the caller deadline, or the registered timeout.
				if tc.caller {
					expire()
					awaitHistoryDispatch(t, ctx, caller.Done())
				} else {
					awaitHistoryDispatch(t, ctx, time.After(2*tc.configured))
				}
				acquired.UnlockDispatcher()
				released = true
			} else {
				releaseRead()
			}
			// The read's outcome is final once the timer's disable is owed, so its
			// caller receives that result before the disable can leave the gate:
			// the disable is held at the shared gate here, and the read must not
			// wait behind it, whatever window the read itself had.
			readErr := awaitHistoryDispatch(t, ctx, readDone)
			if readErr == nil || readErr.Code != "UPSTREAM_RPC_FAILED" || !strings.Contains(readErr.Message, tc.readText) {
				t.Fatalf("read result = %v, want UPSTREAM_RPC_FAILED containing %q", readErr, tc.readText)
			}
			if tc.timer {
				awaitHistoryDispatch(t, ctx, gate.entered)
				if cleanup, ok := acquired.History().CleanupObligation(); !ok || cleanup.LastEmitted || acquired.History().IsOwned() {
					t.Fatalf("obligation while the disable waits = %+v (present=%t) owned=%t, want a visible unsent obligation and a released owner",
						cleanup, ok, acquired.History().IsOwned())
				}
				if !tc.caller && !tc.emitted {
					awaitHistoryDispatch(t, ctx, time.After(2*tc.configured))
				}
				gate.release()
				b503session.AwaitDetachedCleanupForTest(acquired.History())
			}
			wantSends := [][]byte(nil)
			if tc.emitted {
				wantSends = append(wantSends, enable)
			}
			if !tc.timer {
				cleanup, ok := acquired.History().CleanupObligation()
				if !ok || cleanup.LastAttempted || !acquired.History().IsOwned() || acquired.History().State() != b503session.Active {
					t.Fatalf("session after a failing read without an elapsed timer = %+v (present=%t) state %v, want the owner and its obligation untouched",
						cleanup, ok, acquired.History().State())
				}
				mu.Lock()
				defer mu.Unlock()
				if !slices.EqualFunc(sends, wantSends, bytes.Equal) {
					t.Fatalf("dispatcher sends = %x, want %x", sends, wantSends)
				}
				assertHistoryWireRequests(t, ctx, bus, wire, [][]byte{enable})
				return
			}
			cleanup := awaitHistoryCleanupAttempt(t, ctx, acquired)
			if !cleanup.LastEmitted || cleanup.LastNative != b503session.NativeACK || cleanup.LastErr != nil || !cleanup.OriginEmitted {
				t.Fatalf("deferred cleanup outcome = %+v, want emitted ACK without error", cleanup)
			}
			if acquired.History().IsOwned() {
				t.Fatal("session still owned after the deferred disable")
			}
			mu.Lock()
			defer mu.Unlock()
			wantSends = append(wantSends, enable)
			if !slices.EqualFunc(sends, wantSends, bytes.Equal) {
				t.Fatalf("dispatcher sends = %x, want %x", sends, wantSends)
			}
			assertHistoryWireRequests(t, ctx, bus, wire, [][]byte{enable, enable})
		})
	}
}
