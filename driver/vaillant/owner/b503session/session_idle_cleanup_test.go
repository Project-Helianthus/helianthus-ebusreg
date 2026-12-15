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
			AwaitDetachedCleanupForTest(manager)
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

// The read's outcome is final once its elapsed idle timer owes a disable: the
// caller receives that outcome without waiting for the disable, which may queue
// behind the shared exchange gate. The owner release and the obligation are
// visible when the read returns, and the one disable is then recorded on that
// obligation.
func TestOperationFailedReadReturnsBeforeDeferredDisableLeavesTheGate(t *testing.T) {
	readFailure := errors.New("read response failed")
	for _, tc := range []struct {
		name string
		read DispatchOutcome
		want func(error) bool
	}{
		{"read error", DispatchOutcome{Err: readFailure, Emitted: true, Native: NativeAmbiguous}, func(err error) bool { return errors.Is(err, readFailure) }},
		{"read without ACK", DispatchOutcome{Emitted: true, Native: NativeNAK}, func(err error) bool { return errors.Is(err, ErrTransportDown) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sends atomic.Int32
			held, release := make(chan struct{}), make(chan struct{})
			releaseOnce := sync.OnceFunc(func() { close(release) })
			t.Cleanup(releaseOnce)
			manager := ackedActiveManager(t, func(context.Context, byte) DispatchOutcome {
				close(held)
				<-release
				sends.Add(1)
				return DispatchOutcome{Emitted: true, Native: NativeACK}
			})
			readEntered, releaseRead := make(chan struct{}), make(chan struct{})
			readDone := make(chan error, 1)
			go func() {
				_, err := manager.ReadOperation(context.Background(), idleTimerOperationTarget, func(context.Context, byte) DispatchOutcome {
					close(readEntered)
					<-releaseRead
					return tc.read
				})
				readDone <- err
			}()
			<-readEntered
			manager.idleTimerFired(idleTimerGeneration(manager))
			if !IdleExpiryPendingForTest(manager) {
				t.Fatal("expiry did not defer to the admitted read")
			}
			close(releaseRead)
			select {
			case err := <-readDone:
				if !tc.want(err) {
					t.Fatalf("read completion = %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the failed read stayed blocked behind its deferred disable")
			}
			<-held // the disable is queued at the gate and has not sent
			before, ok := manager.CleanupObligation()
			if !ok || before.LastEmitted || sends.Load() != 0 || manager.StatusSnapshot().Owned {
				t.Fatalf("at return: obligation=%+v present=%t sends=%d owned=%t, want a visible unsent obligation and a released owner",
					before, ok, sends.Load(), manager.StatusSnapshot().Owned)
			}
			releaseOnce()
			AwaitDetachedCleanupForTest(manager)
			after, ok := manager.CleanupObligation()
			if !ok || after.GatewayCleanupAttemptID != before.GatewayCleanupAttemptID || !after.LastAttempted || !after.LastEmitted ||
				after.LastNative != NativeACK || after.LastErr != nil || sends.Load() != 1 {
				t.Fatalf("after the disable: obligation=%+v sends=%d, want one ACK recorded on attempt %s", after, sends.Load(), before.GatewayCleanupAttemptID)
			}
		})
	}
}

// A disable detached from a read names its obligation. It never operates on a
// different one, even when the epoch matches, and never when the transport
// moved on before it was admitted.
func TestOperationDetachedCleanupActsOnlyOnItsOwnObligation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		lifecycle func(m *Manager, epoch uint64)
		wantErr   bool // the original obligation records ErrTransportDown
		wantNew   bool // a replacement obligation exists and must stay untouched
	}{
		{"replaced obligation", func(m *Manager, epoch uint64) {
			m.stateMu.Lock()
			m.cleanup = nil
			m.createCleanupLocked(idleTimerOperationTarget, epoch, "replacement")
			m.stateMu.Unlock()
		}, false, true},
		{"epoch advance before admission", func(m *Manager, epoch uint64) { m.OnEpochAdvance(context.Background(), epoch+1) }, true, false},
		{"withdrawal before admission", func(m *Manager, _ uint64) { m.OnTransportDisconnect() }, true, false},
		{"restart before admission", func(m *Manager, _ uint64) { m.ResetForRestart() }, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sends atomic.Int32
			manager := ackedActiveManager(t, func(context.Context, byte) DispatchOutcome {
				sends.Add(1)
				return DispatchOutcome{Emitted: true, Native: NativeACK}
			})
			manager.stateMu.Lock()
			epoch := manager.transport.TransportEpoch
			manager.toDisabledLocked()
			manager.cleanup = nil
			manager.createCleanupLocked(idleTimerOperationTarget, epoch, "read")
			attemptID := manager.cleanup.GatewayCleanupAttemptID
			manager.stateMu.Unlock()
			tc.lifecycle(manager, epoch)
			manager.attemptCleanupFor(withAutonomousIdleCleanup(context.Background()), epoch, attemptID)
			if sends.Load() != 0 {
				t.Fatalf("stale detached attempt sent %d disables, want none", sends.Load())
			}
			if pending, ok := manager.PendingOperation(); ok {
				t.Fatalf("stale attempt left a pending operation: %+v", pending)
			}
			cleanup, ok := manager.CleanupObligation()
			switch {
			case tc.wantNew:
				if !ok || cleanup.GatewayCleanupAttemptID == attemptID || cleanup.LastAttempted || cleanup.LastEmitted || cleanup.LastErr != nil {
					t.Fatalf("replacement obligation = %+v present=%t, want it untouched", cleanup, ok)
				}
			case tc.wantErr:
				if !ok || cleanup.GatewayCleanupAttemptID != attemptID || !cleanup.LastAttempted || cleanup.LastEmitted || !errors.Is(cleanup.LastErr, ErrTransportDown) {
					t.Fatalf("original obligation = %+v present=%t, want one unsent ErrTransportDown attempt", cleanup, ok)
				}
			default:
				if ok {
					t.Fatalf("restart left obligation %+v", cleanup)
				}
			}
		})
	}
}
