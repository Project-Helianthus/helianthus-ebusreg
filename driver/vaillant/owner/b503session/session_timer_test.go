package b503session

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// These tests retain the real 30-second timer and deliver its callback directly.
// Generation fencing is observable this way; whether Stop() was called on the
// old timer is not. ResetForRestart stops any remaining timer at test cleanup.
func newIdleTimerTestManager(t *testing.T) *Manager {
	t.Helper()
	m := New(TransportKey{}, 30*time.Second, nil)
	t.Cleanup(func() { m.ResetForRestart() })
	return m
}

// Capture generations under the same lock as the production callback. Never
// hold stateMu while delivering idleTimerFired, which acquires it itself.
func idleTimerGeneration(m *Manager) uint64 {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	return m.idleTimerGen
}

func TestSession_IdleTimeout_AutoDisable(t *testing.T) {
	m := newIdleTimerTestManager(t)
	transport := m.TransportKey()
	if _, err := m.Enable(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.idleTimerFired(idleTimerGeneration(m))
	if got := m.StatusSnapshot(); got.State != Idle || got.Owned {
		t.Fatalf("expired snapshot = %+v; want Idle without ownership", got)
	}
	if err := m.Read(transport); !errors.Is(err, ErrNotActive) {
		t.Fatalf("Read after expiry = %v; want ErrNotActive", err)
	}
	if _, ok := m.CleanupObligation(); !ok {
		t.Fatal("expiry must retain a cleanup obligation")
	}
}

func TestSession_ReadResetsIdleTimer(t *testing.T) {
	m := newIdleTimerTestManager(t)
	transport := m.TransportKey()
	if _, err := m.Enable(context.Background()); err != nil {
		t.Fatal(err)
	}
	var staleGenerations []uint64
	for i := 0; i < 5; i++ {
		old := idleTimerGeneration(m)
		staleGenerations = append(staleGenerations, old)
		if err := m.Read(transport); err != nil {
			t.Fatalf("Read iteration %d: %v", i, err)
		}
		if current := idleTimerGeneration(m); current <= old {
			t.Fatalf("Read iteration %d did not advance timer generation: old=%d current=%d", i, old, current)
		}
		// Deliver every previous generation, including callbacks stopped by
		// earlier reads, after the newest timer has been armed.
		for _, stale := range staleGenerations {
			m.idleTimerFired(stale)
		}
		if got := m.StatusSnapshot(); got.State != Active || !got.Owned {
			t.Fatalf("Read iteration %d: stale callback changed owner: %+v", i, got)
		}
		if _, ok := m.CleanupObligation(); ok {
			t.Fatal("stale callback created cleanup")
		}
	}
	m.idleTimerFired(idleTimerGeneration(m))
	if got := m.StatusSnapshot(); got.State != Idle || got.Owned {
		t.Fatalf("current expiry snapshot = %+v; want Idle without ownership", got)
	}
	if err := m.Read(transport); !errors.Is(err, ErrNotActive) {
		t.Fatalf("Read after expiry = %v; want ErrNotActive", err)
	}
	if _, ok := m.CleanupObligation(); !ok {
		t.Fatal("current expiry must retain cleanup")
	}
}

// Direct delivery after Disable observes generation fencing, not Timer.Stop.
func TestSession_IdleStaleCallbackAfterDisable(t *testing.T) {
	m := newIdleTimerTestManager(t)
	key, err := m.Enable(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	generation := idleTimerGeneration(m)
	resume, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		<-resume
		m.idleTimerFired(generation)
	}()
	err = m.Disable(key)
	// Release and join the stale callback before checking the resulting state.
	close(resume)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("stale callback did not complete after Disable")
	}
	if err != nil {
		t.Fatal(err)
	}
	if current := idleTimerGeneration(m); current <= generation {
		t.Fatalf("Disable did not invalidate callback: old=%d current=%d", generation, current)
	}
	if got := m.StatusSnapshot(); got.State != Idle || got.Owned {
		t.Fatalf("stale callback after Disable changed snapshot: %+v", got)
	}
	if _, ok := m.CleanupObligation(); ok {
		t.Fatal("stale callback after Disable created cleanup")
	}
}

func TestSession_IdleCallbackRacesWithStop(t *testing.T) {
	m := newIdleTimerTestManager(t)
	key, err := m.Enable(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	generation := idleTimerGeneration(m)
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		m.idleTimerFired(generation)
	}()
	go func() {
		defer wg.Done()
		<-start
		err = m.Disable(key)
	}()
	close(start)
	wg.Wait()
	if err != nil && !errors.Is(err, ErrNotActive) {
		t.Fatalf("Disable racing expiry: %v", err)
	}
	if current := idleTimerGeneration(m); current <= generation {
		t.Fatalf("expiry/Disable did not invalidate callback: old=%d current=%d", generation, current)
	}
	if got := m.StatusSnapshot(); got.State != Idle || got.Owned {
		t.Fatalf("snapshot after racing expiry and stop: %+v", got)
	}
	// Only an expiry that wins against Disable may leave cleanup behind.
	if _, cleanup := m.CleanupObligation(); cleanup != errors.Is(err, ErrNotActive) {
		t.Fatalf("cleanup = %v, Disable error = %v", cleanup, err)
	}
}

const idleTimerOperationTarget byte = 0x15

func TestOperationSuccessfulReadResetsIdleTimer(t *testing.T) {
	manager := newIdleTimerTestManager(t)
	ack := func(context.Context, byte) DispatchOutcome {
		return DispatchOutcome{Emitted: true, Native: NativeACK, Transport: manager.TransportKey()}
	}
	if _, err := manager.EnableOperation(context.Background(), idleTimerOperationTarget, ack); err != nil {
		t.Fatalf("enable = %v", err)
	}
	oldGeneration := idleTimerGeneration(manager)
	if _, err := manager.ReadOperation(context.Background(), idleTimerOperationTarget, ack); err != nil {
		t.Fatalf("successful read = %v", err)
	}
	if current := idleTimerGeneration(manager); current <= oldGeneration {
		t.Fatalf("successful read did not advance generation: old=%d current=%d", oldGeneration, current)
	}
	manager.idleTimerFired(oldGeneration)
	if got := manager.StatusSnapshot(); got.State != Active || !got.Owned {
		t.Fatalf("post-read idle snapshot = %+v, want owned Active", got)
	}
}

func TestOperationIdleExpiryWaitsForAdmittedReadACK(t *testing.T) {
	manager := newIdleTimerTestManager(t)
	cleanupStarted := make(chan struct{}, 1)
	manager.SetCleanupDispatcher(func(context.Context, byte) DispatchOutcome {
		cleanupStarted <- struct{}{}
		return DispatchOutcome{Emitted: true, Native: NativeACK, Transport: TransportKey{}}
	})
	ack := func(context.Context, byte) DispatchOutcome {
		return DispatchOutcome{Emitted: true, Native: NativeACK, Transport: TransportKey{}}
	}
	if _, err := manager.EnableOperation(context.Background(), idleTimerOperationTarget, ack); err != nil {
		t.Fatalf("enable: %v", err)
	}
	readEntered := make(chan struct{})
	releaseRead := make(chan struct{})
	readDone := make(chan error, 1)
	go func() {
		_, err := manager.ReadOperation(context.Background(), idleTimerOperationTarget, func(context.Context, byte) DispatchOutcome {
			close(readEntered)
			<-releaseRead
			return DispatchOutcome{Emitted: true, Native: NativeACK, Transport: TransportKey{}}
		})
		readDone <- err
	}()
	<-readEntered
	generation := idleTimerGeneration(manager)
	manager.idleTimerFired(generation)
	manager.stateMu.Lock()
	deferred := manager.idleExpiryPending
	manager.stateMu.Unlock()
	cleanupDuringRead := false
	select {
	case <-cleanupStarted:
		cleanupDuringRead = true
	default:
	}
	close(releaseRead)
	readErr := <-readDone
	if cleanupDuringRead {
		t.Fatal("idle cleanup crossed an admitted pending read")
	}
	if !deferred {
		t.Fatal("expiry did not defer to the admitted read")
	}
	if err := readErr; err != nil {
		t.Fatalf("read completion: %v", err)
	}
	manager.stateMu.Lock()
	stillDeferred := manager.idleExpiryPending
	manager.stateMu.Unlock()
	if current := idleTimerGeneration(manager); current <= generation || stillDeferred {
		t.Fatalf("ACK did not rearm and clear deferred expiry: old=%d current=%d deferred=%v", generation, current, stillDeferred)
	}
	manager.idleTimerFired(generation)
	select {
	case <-cleanupStarted:
		t.Fatal("successful read must re-arm instead of consuming its deferred idle expiry")
	default:
	}
	if got := manager.StatusSnapshot(); got.State != Active || !got.Owned {
		t.Fatalf("post-read state = %+v, want owned Active", got)
	}
}

func TestOperationIdleExpiryAfterAdmittedReadFailureRunsOneCleanup(t *testing.T) {
	manager := newIdleTimerTestManager(t)
	cleanupStarted := make(chan struct{}, 2)
	manager.SetCleanupDispatcher(func(context.Context, byte) DispatchOutcome {
		cleanupStarted <- struct{}{}
		return DispatchOutcome{Emitted: true, Native: NativeACK, Transport: TransportKey{}}
	})
	ack := func(context.Context, byte) DispatchOutcome {
		return DispatchOutcome{Emitted: true, Native: NativeACK, Transport: TransportKey{}}
	}
	if _, err := manager.EnableOperation(context.Background(), idleTimerOperationTarget, ack); err != nil {
		t.Fatalf("enable: %v", err)
	}
	readEntered := make(chan struct{})
	releaseRead := make(chan struct{})
	readDone := make(chan error, 1)
	readFailure := errors.New("read response failed")
	go func() {
		_, err := manager.ReadOperation(context.Background(), idleTimerOperationTarget, func(context.Context, byte) DispatchOutcome {
			close(readEntered)
			<-releaseRead
			return DispatchOutcome{Err: readFailure, Emitted: true, Native: NativeAmbiguous, Transport: TransportKey{}}
		})
		readDone <- err
	}()
	<-readEntered
	generation := idleTimerGeneration(manager)
	manager.idleTimerFired(generation)
	manager.stateMu.Lock()
	deferred := manager.idleExpiryPending
	manager.stateMu.Unlock()
	cleanupDuringRead := false
	select {
	case <-cleanupStarted:
		cleanupDuringRead = true
	default:
	}
	close(releaseRead)
	readErr := <-readDone
	if cleanupDuringRead {
		t.Fatal("idle cleanup crossed an admitted pending read")
	}
	if !deferred {
		t.Fatal("expiry did not defer to the admitted read")
	}
	if err := readErr; !errors.Is(err, readFailure) {
		t.Fatalf("read completion = %v, want exact read failure", err)
	}
	select {
	case <-cleanupStarted:
	default:
		t.Fatal("expired pending read failure did not run conservative cleanup")
	}
	select {
	case <-cleanupStarted:
		t.Fatal("expired pending read failure ran more than one cleanup")
	default:
	}
}

// Both autonomous disables carry the manager's cleanup budget: the direct one
// and the one that first rebinds an owner whose transport advanced.
func TestOperationIdleCleanupDispatchCarriesCleanupBudget(t *testing.T) {
	for _, refreshed := range []bool{false, true} {
		name := "direct"
		if refreshed {
			name = "after rebind"
		}
		t.Run(name, func(t *testing.T) {
			refresh := func(context.Context) (TransportKey, error) { return TransportKey{TransportEpoch: 2}, nil }
			manager := New(TransportKey{}, 30*time.Second, refresh)
			t.Cleanup(func() { manager.ResetForRestart() })
			deadlines := make(chan time.Time, 1)
			manager.SetCleanupDispatcher(func(ctx context.Context, _ byte) DispatchOutcome {
				deadline, ok := ctx.Deadline()
				if !ok {
					deadline = time.Time{}
				}
				deadlines <- deadline
				return DispatchOutcome{Emitted: true, Native: NativeACK, Transport: TransportKey{TransportEpoch: 2}}
			})
			ack := func(context.Context, byte) DispatchOutcome {
				return DispatchOutcome{Emitted: true, Native: NativeACK, Transport: TransportKey{}}
			}
			if _, err := manager.EnableOperation(context.Background(), idleTimerOperationTarget, ack); err != nil {
				t.Fatalf("enable: %v", err)
			}
			if refreshed {
				manager.OnEpochAdvance(context.Background(), 2)
			}
			before := time.Now()
			manager.idleTimerFired(idleTimerGeneration(manager))
			after := time.Now()
			select {
			case deadline := <-deadlines:
				if deadline.Before(before.Add(cleanupBudget)) || deadline.After(after.Add(cleanupBudget)) {
					t.Fatalf("cleanup deadline = %v, want within [%v, %v] (start + cleanup budget)", deadline, before.Add(cleanupBudget), after.Add(cleanupBudget))
				}
			default:
				t.Fatal("idle expiry sent no cleanup")
			}
		})
	}
}

// Only the idle timer's own disable is marked autonomous. The disable that
// follows a failed enable is synchronous work of its caller and must stay on
// the ordinary request path of the dispatcher.
func TestCleanupDispatchMarksOnlyTheIdleTimerDisable(t *testing.T) {
	for _, idle := range []bool{false, true} {
		name := "after failed enable"
		if idle {
			name = "after idle expiry"
		}
		t.Run(name, func(t *testing.T) {
			manager := New(TransportKey{}, 30*time.Second, nil)
			t.Cleanup(func() { manager.ResetForRestart() })
			marks := make(chan bool, 1)
			manager.SetCleanupDispatcher(func(ctx context.Context, _ byte) DispatchOutcome {
				marks <- IsAutonomousIdleCleanup(ctx)
				return DispatchOutcome{Emitted: true, Native: NativeACK, Transport: TransportKey{}}
			})
			native := NativeACK
			if !idle {
				native = NativeNAK
			}
			dispatch := func(context.Context, byte) DispatchOutcome {
				return DispatchOutcome{Emitted: true, Native: native, Transport: TransportKey{}}
			}
			_, err := manager.EnableOperation(context.Background(), idleTimerOperationTarget, dispatch)
			if idle {
				if err != nil {
					t.Fatalf("enable: %v", err)
				}
				manager.idleTimerFired(idleTimerGeneration(manager))
			}
			select {
			case marked := <-marks:
				if marked != idle {
					t.Fatalf("autonomous mark = %v, want %v", marked, idle)
				}
			default:
				t.Fatal("no cleanup was dispatched")
			}
		})
	}
}

// An enable whose ACK was classified before the transport epoch advanced is
// rejected by the manager and cleaned up synchronously for its caller. That
// disable is not an idle expiry and must not carry the autonomous mark, which
// would let it outlive the request deadline on the new epoch.
func TestCleanupDispatchAfterAckedEnableEpochAdvanceIsNotMarkedAutonomous(t *testing.T) {
	manager := New(TransportKey{TransportEpoch: 1}, 30*time.Second, nil)
	t.Cleanup(func() { manager.ResetForRestart() })
	marks := make(chan bool, 2)
	manager.SetCleanupDispatcher(func(ctx context.Context, _ byte) DispatchOutcome {
		marks <- IsAutonomousIdleCleanup(ctx)
		return DispatchOutcome{Emitted: true, Native: NativeACK, Transport: TransportKey{TransportEpoch: 2}}
	})
	_, err := manager.EnableOperation(context.Background(), idleTimerOperationTarget, func(ctx context.Context, target byte) DispatchOutcome {
		operationID, ok := PendingOperationIDFromContext(ctx)
		if !ok || !manager.AdmitPendingEmission(operationID, target) {
			t.Error("pending enable was not admitted")
		}
		manager.OnEpochAdvance(context.Background(), 2)
		return DispatchOutcome{Emitted: true, Native: NativeACK, Transport: TransportKey{TransportEpoch: 1}}
	})
	if err == nil {
		t.Fatal("epoch-crossed enable must be rejected")
	}
	select {
	case marked := <-marks:
		if marked {
			t.Fatal("synchronous cleanup of a rejected acknowledged enable carries the idle-expiry mark")
		}
	default:
		t.Fatal("no cleanup was dispatched")
	}
}

// ackedActiveManager returns a manager whose enable was acknowledged, so it
// holds an owner and a retained obligation, with the given cleanup dispatcher.
func ackedActiveManager(t *testing.T, cleanup DispatchFunc) *Manager {
	t.Helper()
	manager := New(TransportKey{}, 30*time.Second, nil)
	t.Cleanup(func() { manager.ResetForRestart() })
	manager.SetCleanupDispatcher(cleanup)
	ack := func(context.Context, byte) DispatchOutcome {
		return DispatchOutcome{Emitted: true, Native: NativeACK, Transport: TransportKey{}}
	}
	if _, err := manager.EnableOperation(context.Background(), idleTimerOperationTarget, ack); err != nil {
		t.Fatalf("enable: %v", err)
	}
	return manager
}

// A withdrawal of the current generation cancels the ownerless idle disable
// that is queued but not emitted, and the obligation keeps the unsent outcome.
// A disable that already entered the bus keeps its emitted outcome.
func TestOperationWithdrawalCancelsQueuedIdleCleanup(t *testing.T) {
	for _, emitted := range []bool{false, true} {
		name := "queued disable"
		if emitted {
			name = "disable already emitted"
		}
		t.Run(name, func(t *testing.T) {
			queued, release := make(chan struct{}), make(chan struct{})
			var manager *Manager
			var sent int
			manager = ackedActiveManager(t, func(ctx context.Context, target byte) DispatchOutcome {
				close(queued)
				<-release
				operationID, _ := PendingOperationIDFromContext(ctx)
				if err := ctx.Err(); err != nil {
					return DispatchOutcome{Err: context.Cause(ctx)}
				}
				if !manager.AdmitPendingEmission(operationID, target) {
					return DispatchOutcome{Err: ErrTransportDown}
				}
				sent++
				return DispatchOutcome{Emitted: true, Native: NativeACK}
			})
			done := make(chan struct{})
			go func() {
				manager.idleTimerFired(idleTimerGeneration(manager))
				close(done)
			}()
			<-queued
			if emitted {
				// Entering the bus first: the later withdrawal must not rewrite it.
				pending, ok := manager.PendingOperation()
				if !ok || !manager.AdmitPendingEmission(pending.OperationID, pending.Target) {
					t.Fatalf("queued disable was not admitted: %+v, %t", pending, ok)
				}
			}
			manager.OnTransportDisconnect()
			close(release)
			<-done
			cleanup, ok := manager.CleanupObligation()
			if !ok || !cleanup.LastAttempted {
				t.Fatalf("obligation = %+v, %t, want a retained attempted obligation", cleanup, ok)
			}
			if emitted {
				if !cleanup.LastEmitted || cleanup.LastNative != NativeACK || cleanup.LastErr != nil {
					t.Fatalf("outcome = %+v, want the emitted ACK retained", cleanup)
				}
				return
			}
			if sent != 0 || cleanup.LastEmitted || !errors.Is(cleanup.LastErr, ErrTransportDown) {
				t.Fatalf("outcome = %+v after %d sends, want unsent ErrTransportDown", cleanup, sent)
			}
		})
	}
}

// A lifecycle event between the creation of the obligation and the registration
// of its pending operation ends that attempt unsent, without calling the
// dispatcher, and consumes the attempt once. A withdrawal of the generation and
// an epoch advance with no owner both do so: the stale attempt is consumed for
// its own old obligation and is never carried to the later generation. An
// ownerless manager with no obligation stays as it is.
func TestOperationWithdrawalBeforeCleanupAttemptRegisters(t *testing.T) {
	for _, tc := range []struct {
		name      string
		lifecycle func(*Manager)
	}{
		{"withdrawal", func(m *Manager) { m.OnTransportDisconnect() }},
		{"epoch advance", func(m *Manager) { m.OnEpochAdvance(context.Background(), 2) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			manager := ackedActiveManager(t, func(context.Context, byte) DispatchOutcome {
				calls++
				return DispatchOutcome{Emitted: true, Native: NativeACK}
			})
			manager.stateMu.Lock()
			epoch := manager.transport.TransportEpoch
			manager.toDisabledLocked()
			manager.createCleanupLocked(idleTimerOperationTarget, epoch, "gap")
			manager.stateMu.Unlock()
			if _, ok := manager.CleanupObligation(); !ok {
				t.Fatal("no obligation to withdraw")
			}
			tc.lifecycle(manager)
			manager.attemptCleanup(context.Background(), epoch)
			manager.attemptCleanup(context.Background(), epoch)
			cleanup, ok := manager.CleanupObligation()
			if !ok || !cleanup.LastAttempted || cleanup.LastEmitted || !errors.Is(cleanup.LastErr, ErrTransportDown) || cleanup.LastAttemptEpoch != epoch {
				t.Fatalf("obligation = %+v, %t, want one unsent ErrTransportDown attempt on epoch %d", cleanup, ok, epoch)
			}
			if calls != 0 {
				t.Fatalf("cleanup dispatcher called %d times after the lifecycle event, want none", calls)
			}
			if pending, ok := manager.PendingOperation(); ok {
				t.Fatalf("stale attempt left a pending operation: %+v", pending)
			}
		})
	}

	idle := New(TransportKey{}, 30*time.Second, nil)
	t.Cleanup(func() { idle.ResetForRestart() })
	idle.OnTransportDisconnect()
	if _, ok := idle.CleanupObligation(); ok || idle.State() != Idle {
		t.Fatalf("ownerless withdrawal left state %v, obligation=%t, want Idle without cleanup", idle.State(), ok)
	}
}

// awaitWithdrawalOrdered waits, without a clock, until the withdrawal either
// returned (done closed) or is blocked in OnTransportDisconnect on a lock. It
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

// A cleanup disable that was admitted for emission holds the emission fence
// until its send returns. A withdrawal of the current generation is ordered
// against that interval: whichever wins, no send starts after the withdrawal
// has returned, and a send already entered keeps its real outcome. A held-owner
// withdrawal and the withdrawal of an earlier generation never wait for it.
func TestOperationWithdrawalOrdersAgainstAdmittedCleanupSend(t *testing.T) {
	var (
		manager  *Manager
		sends    atomic.Int32
		admitted = make(chan struct{})
		proceed  = make(chan struct{})
	)
	manager = ackedActiveManager(t, func(ctx context.Context, target byte) DispatchOutcome {
		operationID, _ := PendingOperationIDFromContext(ctx)
		release, ok := manager.BeginPendingEmission(operationID, target)
		if !ok {
			return DispatchOutcome{Err: ErrTransportDown}
		}
		defer release()
		close(admitted) // emitted, the send not yet entered
		<-proceed
		sends.Add(1) // the send enters the bus
		return DispatchOutcome{Emitted: true, Native: NativeACK}
	})
	timer := make(chan struct{})
	go func() {
		manager.idleTimerFired(idleTimerGeneration(manager))
		close(timer)
	}()
	<-admitted
	withdrawn := make(chan struct{})
	go func() {
		manager.OnTransportDisconnect()
		close(withdrawn)
	}()
	returnedEarly := awaitWithdrawalOrdered(t, withdrawn)
	sendsAtEarlyReturn := sends.Load()
	close(proceed)
	<-timer
	<-withdrawn
	if returnedEarly && sends.Load() != sendsAtEarlyReturn {
		t.Fatalf("a send started after the withdrawal returned (%d sends when it returned, %d after)", sendsAtEarlyReturn, sends.Load())
	}
	if sends.Load() != 1 {
		t.Fatalf("sends = %d, want the admitted disable to enter the bus once", sends.Load())
	}
	cleanup, ok := manager.CleanupObligation()
	if !ok || !cleanup.LastAttempted || !cleanup.LastEmitted || cleanup.LastNative != NativeACK || cleanup.LastErr != nil {
		t.Fatalf("obligation = %+v, %t, want the real emitted ACK of the entered send", cleanup, ok)
	}
}

// The control of the ordering above: a held-owner withdrawal returns while the
// enable's send is still in progress and retains the unknown fence.
func TestOperationHeldOwnerWithdrawalDoesNotWaitForSend(t *testing.T) {
	manager := New(TransportKey{}, 30*time.Second, nil)
	t.Cleanup(func() { manager.ResetForRestart() })
	manager.SetCleanupDispatcher(func(context.Context, byte) DispatchOutcome {
		return DispatchOutcome{Emitted: true, Native: NativeACK}
	})
	inSend, finish := make(chan struct{}), make(chan struct{})
	enabled := make(chan error, 1)
	go func() {
		_, err := manager.EnableOperation(context.Background(), idleTimerOperationTarget, func(ctx context.Context, target byte) DispatchOutcome {
			operationID, _ := PendingOperationIDFromContext(ctx)
			release, ok := manager.BeginPendingEmission(operationID, target)
			if !ok {
				return DispatchOutcome{Err: ErrTransportDown}
			}
			defer release()
			close(inSend)
			<-finish
			return DispatchOutcome{Emitted: true, Native: NativeACK}
		})
		enabled <- err
	}()
	<-inSend
	manager.OnTransportDisconnect() // must return while the send is in progress
	close(finish)
	<-enabled
	if _, ok := manager.CleanupObligation(); !ok {
		t.Fatal("held-owner withdrawal after emission lost the cleanup obligation")
	}
}

// An idle expiry deferred to an admitted read must not dispatch its cleanup
// into an older owner generation when the transport epoch advanced while the
// read was in flight: the surviving owner stays bound to the old epoch until
// its explicit refresh, so only the latest observed epoch reveals the move.
func TestOperationDeferredIdleExpiryNeverDispatchesIntoAdvancedEpoch(t *testing.T) {
	for _, tc := range []struct {
		name        string
		advance     bool
		wantSends   int
		wantEmitted bool
	}{
		{"epoch advanced during the read", true, 0, false},
		{"same generation control", false, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager := newIdleTimerTestManager(t)
			var cleanupSends atomic.Int32
			manager.SetCleanupDispatcher(func(context.Context, byte) DispatchOutcome {
				cleanupSends.Add(1)
				return DispatchOutcome{Emitted: true, Native: NativeACK}
			})
			ack := func(context.Context, byte) DispatchOutcome {
				return DispatchOutcome{Emitted: true, Native: NativeACK}
			}
			if _, err := manager.EnableOperation(context.Background(), idleTimerOperationTarget, ack); err != nil {
				t.Fatalf("enable: %v", err)
			}
			manager.stateMu.Lock()
			ownerEpoch := manager.transport.TransportEpoch
			manager.stateMu.Unlock()
			readEntered := make(chan struct{})
			releaseRead := make(chan struct{})
			readDone := make(chan error, 1)
			go func() {
				_, err := manager.ReadOperation(context.Background(), idleTimerOperationTarget, func(context.Context, byte) DispatchOutcome {
					close(readEntered)
					<-releaseRead
					return DispatchOutcome{Err: errors.New("read response failed"), Emitted: true, Native: NativeAmbiguous}
				})
				readDone <- err
			}()
			<-readEntered
			manager.idleTimerFired(idleTimerGeneration(manager))
			if tc.advance {
				manager.OnEpochAdvance(context.Background(), ownerEpoch+1)
			}
			close(releaseRead)
			if err := <-readDone; err == nil {
				t.Fatal("read completion = nil, want the failure")
			}
			if got := int(cleanupSends.Load()); got != tc.wantSends {
				t.Fatalf("cleanup sends = %d, want %d", got, tc.wantSends)
			}
			cleanup, ok := manager.CleanupObligation()
			if !ok || !cleanup.LastAttempted || cleanup.LastEmitted != tc.wantEmitted || cleanup.LastAttemptEpoch != ownerEpoch {
				t.Fatalf("obligation = %+v, %t, want an attempt on epoch %d with emitted=%t", cleanup, ok, ownerEpoch, tc.wantEmitted)
			}
			if !tc.advance {
				return
			}
			if !errors.Is(cleanup.LastErr, ErrTransportDown) {
				t.Fatalf("unsent attempt error = %v, want ErrTransportDown", cleanup.LastErr)
			}
			if pending, ok := manager.PendingOperation(); ok {
				t.Fatalf("stale attempt left a pending operation: %+v", pending)
			}
		})
	}
}
