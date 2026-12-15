package owner

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner/b503session"
)

// A reply received inside the emission fence belongs to the generation that sent
// it, even when the epoch advances immediately after the fence is released and
// before the dispatcher classifies the reply. The exact native result stays on
// the obligation that sent it, but it authorizes nothing: the caller still sees
// a stale completion without data, the obligation stays retained, and no new
// enable is admitted or resent.
func TestAcquisitionReplyBeforeRolloverKeepsNativeEvidenceUnderOldObligation(t *testing.T) {
	enable := []byte{historyDispatchTestSource, historyDispatchTestTarget, 0xb5, 3, 2, 0, 3}
	t.Run("autonomous idle disable", func(t *testing.T) {
		ctx, acquired, bus, wire := newHistoryDispatchAcquisition(t, historyDispatchGenerousBudget, false)
		enableHistoryDispatchMonitor(t, ctx, acquired)
		var once sync.Once
		acquired.dispatcher.afterEmissionRelease = func() {
			once.Do(func() { acquired.Runtime().EBusDriverActivated(3) })
		}
		expireHistoryIdleTimer(acquired)
		cleanup := awaitHistoryCleanupAttempt(t, ctx, acquired)
		if !cleanup.LastEmitted || cleanup.LastNative != b503session.NativeACK || !errors.Is(cleanup.LastErr, errRawFrameStaleEpoch) || cleanup.LastAttemptEpoch != 2 {
			t.Fatalf("cleanup outcome = %+v, want the emitted ACK of epoch 2 with the stale completion error", cleanup)
		}
		if acquired.History().IsOwned() || !acquired.History().TargetBlocked(historyDispatchTestTarget) {
			t.Fatal("the obligation must stay retained with no owner after the rollover")
		}
		if _, err := acquired.LiveMonitor(ctx, "enable", "", historyDispatchTestTarget); err == nil {
			t.Fatal("an enable was admitted while the obligation is retained")
		}
		assertHistoryWireRequests(t, ctx, bus, wire, [][]byte{enable, enable})
	})
	t.Run("autonomous idle disable bus error", func(t *testing.T) {
		busErr := errors.New("synthetic bus failure of the disable")
		ctx, acquired, _, _ := newHistoryDispatchAcquisition(t, historyDispatchGenerousBudget, false)
		enableHistoryDispatchMonitor(t, ctx, acquired)
		realBus := acquired.dispatcher.bus
		sends := 0
		acquired.dispatcher.bus = historyDispatchSend(func(sendCtx context.Context, frame protocol.Frame) (*protocol.Frame, error) {
			sends++
			if _, err := realBus.Send(sendCtx, frame); err != nil {
				return nil, err
			}
			return nil, busErr
		})
		var once sync.Once
		acquired.dispatcher.afterEmissionRelease = func() {
			once.Do(func() { acquired.Runtime().EBusDriverActivated(3) })
		}
		expireHistoryIdleTimer(acquired)
		cleanup := awaitHistoryCleanupAttempt(t, ctx, acquired)
		if !cleanup.LastEmitted || cleanup.LastAttemptEpoch != 2 || !errors.Is(cleanup.LastErr, errRawFrameStaleEpoch) || !errors.Is(cleanup.LastErr, busErr) {
			t.Fatalf("cleanup outcome = %+v, want the stale completion joined with the observed bus error of epoch 2", cleanup)
		}
		if acquired.History().IsOwned() || !acquired.History().TargetBlocked(historyDispatchTestTarget) {
			t.Fatal("the obligation must stay retained with no owner after the rollover")
		}
		if sends != 1 {
			t.Fatalf("disable sends = %d, want exactly one", sends)
		}
	})
	t.Run("read of the old generation", func(t *testing.T) {
		ctx, acquired, bus, wire := newHistoryDispatchAcquisition(t, historyDispatchGenerousBudget, false)
		enableHistoryDispatchMonitor(t, ctx, acquired)
		var once sync.Once
		acquired.dispatcher.afterEmissionRelease = func() {
			once.Do(func() { acquired.Runtime().EBusDriverActivated(3) })
		}
		if reply, err := acquired.LiveMonitor(ctx, "read", "", historyDispatchTestTarget); err == nil {
			t.Fatalf("read of the old generation returned %+v, want the stale completion", reply)
		}
		assertHistoryWireRequests(t, ctx, bus, wire, [][]byte{enable, enable})
	})
	// A NAK received inside the fence of an ordinary read, with the epoch
	// advancing before the reply is classified, is the stale completion alone:
	// the raw bus error never reaches the public code or message, and no reply
	// body is returned.
	t.Run("read of the old generation with a negative acknowledgement", func(t *testing.T) {
		ctx, acquired, _, _ := newHistoryDispatchAcquisition(t, historyDispatchGenerousBudget, false)
		enableHistoryDispatchMonitor(t, ctx, acquired)
		realBus := acquired.dispatcher.bus
		acquired.dispatcher.bus = historyDispatchSend(func(sendCtx context.Context, frame protocol.Frame) (*protocol.Frame, error) {
			if _, err := realBus.Send(sendCtx, frame); err != nil {
				return nil, err
			}
			return nil, ebuserrors.ErrNACK
		})
		var once sync.Once
		acquired.dispatcher.afterEmissionRelease = func() {
			once.Do(func() { acquired.Runtime().EBusDriverActivated(3) })
		}
		reply, readErr := acquired.LiveMonitor(ctx, "read", "", historyDispatchTestTarget)
		if readErr == nil {
			t.Fatalf("read of the old generation returned %+v, want the stale completion", reply)
		}
		if readErr.Code != "UPSTREAM_RPC_FAILED" || readErr.Message != "b503mcp: UPSTREAM_RPC_FAILED: "+errRawFrameStaleEpoch.Error() {
			t.Fatalf("public error = %q / %q, want the stale-epoch message alone", readErr.Code, readErr.Message)
		}
		if reply.RawHex != "" {
			t.Fatalf("reply = %+v, want no data", reply)
		}
	})
}

// The unfenced path keeps classifying after the send: a rollover during a send
// that carries no pending-operation identity is a stale completion that records
// no native evidence.
func TestRawFrameDispatcherUnfencedRolloverStaysAmbiguousStale(t *testing.T) {
	ctx, acquired, _, _ := newHistoryDispatchAcquisition(t, historyDispatchGenerousBudget, false)
	enableHistoryDispatchMonitor(t, ctx, acquired)
	acquired.dispatcher.afterEmissionRelease = func() { t.Error("the fence hook ran for an unfenced send") }
	realBus := acquired.dispatcher.bus
	acquired.dispatcher.bus = historyDispatchSend(func(sendCtx context.Context, frame protocol.Frame) (*protocol.Frame, error) {
		acquired.Runtime().EBusDriverActivated(3)
		return realBus.Send(sendCtx, frame)
	})
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	outcome := acquired.dispatcher.invokeB503Outcome(callCtx, historyDispatchTestTarget, []byte{2, 0, 3})
	if !outcome.Emitted || outcome.Native != b503session.NativeAmbiguous || !errors.Is(outcome.Err, errRawFrameStaleEpoch) || outcome.Response != nil {
		t.Fatalf("unfenced outcome = %+v, want an ambiguous stale completion without data", outcome)
	}
}
