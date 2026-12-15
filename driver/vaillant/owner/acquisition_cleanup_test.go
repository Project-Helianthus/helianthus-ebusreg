package owner

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner/b503session"
)

// enableHistoryDispatchMonitor admits the live monitor on the acquisition and
// returns once the single enable frame is on the wire.
func enableHistoryDispatchMonitor(t *testing.T, ctx context.Context, acquired *Acquisition) {
	t.Helper()
	acquired.Runtime().EBusDriverActivated(2)
	b503session.ReleaseRestartFenceForTest(acquired.History())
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
