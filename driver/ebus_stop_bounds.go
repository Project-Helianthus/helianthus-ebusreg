package driver

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

const (
	stopDrainTimeout = 2 * time.Second
	stopCloseTimeout = 2 * time.Second
)

type instanceRun struct {
	ready      chan struct{}
	stopping   chan struct{}
	reported   chan struct{}
	joined     chan struct{}
	report     semdriver.CloseReport
	cleanupErr error
	// withdrawPending is the rejected withdrawal of the owned boiler flow fact at stop. The fact is
	// still in the hub, so the start's Withdraw retries it and the key is not reusable before that.
	withdrawPending error
	// flowSettled is set once the hub accepted the withdrawal of the fact of this start, after which a
	// rejection the stop saw earlier is stale and is not recorded.
	flowSettled bool
	rolloutBus  *protocol.Bus
}

func (i *instance) startGeneration(ctx context.Context, session semdriver.Session) error {
	if ctx == nil {
		ctx = context.Background()
	}
	run := &instanceRun{
		ready: make(chan struct{}), stopping: make(chan struct{}),
		reported: make(chan struct{}), joined: make(chan struct{}),
	}
	f := i.factory
	f.mu.Lock()
	if f.instances[i.key] != i {
		f.mu.Unlock()
		return errors.New("instance was replaced")
	}
	if i.run != nil {
		f.mu.Unlock()
		return errors.New("instance already started")
	}
	i.run = run
	f.mu.Unlock()

	err := i.start(ctx, session, run)
	f.mu.Lock()
	if err != nil {
		i.retireRolloutLocked(run)
		select {
		case <-run.stopping:
		default:
			i.run = nil
		}
	}
	close(run.ready)
	f.mu.Unlock()
	return err
}

func (run *instanceRun) canReplace() (bool, error) {
	select {
	case <-run.joined:
		return true, errors.Join(run.cleanupErr, run.withdrawPending)
	case <-run.stopping:
		return false, nil
	default:
		return false, errors.New("previous instance has not stopped")
	}
}

func (i *instance) Stop(ctx context.Context) semdriver.CloseReport {
	if i == nil {
		return semdriver.CloseReport{Err: errors.New("nil instance")}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	i.factory.mu.Lock()
	run := i.run
	if run == nil {
		i.factory.mu.Unlock()
		return semdriver.CloseReport{Confirmed: true}
	}
	select {
	case <-run.stopping:
	default:
		close(run.stopping)
		go run.stop(i)
	}
	i.factory.mu.Unlock()
	if err := waitForStop(ctx, run.reported); err != nil {
		return semdriver.CloseReport{Err: err}
	}
	return run.report
}

func (run *instanceRun) stop(i *instance) {
	drainCtx, cancelDrain := context.WithTimeout(context.Background(), stopDrainTimeout)
	drained := make(chan struct{})
	var drainErr error
	go func() {
		defer close(drained)
		<-run.ready
		if i.acquired != nil {
			drainErr = i.drainOwnedWork()
		}
	}()
	drainWaitErr := waitForStop(drainCtx, drained)
	cancelDrain()

	closeCtx, cancelClose := context.WithTimeout(context.Background(), stopCloseTimeout)
	closed := make(chan struct{})
	var closeErr error
	go func() {
		defer close(closed)
		<-run.ready
		closeErr = closeTransport(i.substrate)
	}()
	closeWaitErr := waitForStop(closeCtx, closed)
	cancelClose()

	// The close step of an owned ENH connection has two outcomes: the transport's Close and the expiry of the
	// write deadline launched by the fence. When the step did not finish in its budget, the outcome of the
	// Close is read from the shutdown, which publishes it as soon as the Close returned. A Close that
	// returned is never reported as timed out, and its exact error is reported even while the expiry runs.
	// closeErr itself is read only after the step ended.
	var publishedCloseErr, expiryErr error
	var enh *enhShutdown
	deadlineMissed := closeWaitErr != nil
	if deadlineMissed {
		select {
		case <-run.ready:
			enh = i.enh
		default:
		}
		if i.beforeCloseOutcome != nil {
			i.beforeCloseOutcome()
		}
		returned, err, expiryRunning := enh.outcome()
		closeWaitErr, publishedCloseErr, expiryErr = closeTimeoutOutcome(closeWaitErr, returned, err, expiryRunning)
	}
	if i.afterCloseOutcome != nil {
		i.afterCloseOutcome(closed)
	}
	// closeErr is copied only after the receive from closed, which orders the close goroutine's assignment
	// before this read. A close step that is still running contributes no result.
	closeStepEnded := false
	var closeResult error
	select {
	case <-closed:
		closeStepEnded = true
		closeResult = closeErr
	default:
	}
	// One final nonblocking read of the individual ENH Close outcome, only when the timeout snapshot missed
	// it and the close step itself has not ended (which already carries the Close error). The combined
	// completion stays open while the write deadline expiry runs, so it cannot expose a Close that returned
	// after the snapshot; the outcome the shutdown published can. This is the only read after the snapshot:
	// nothing waits, and nothing observes again after it.
	var lateCloseErr error
	if closeWaitErr != nil && !closeStepEnded {
		if returned, err, _ := enh.outcome(); returned {
			lateCloseErr = err
		}
	}
	if i.afterCloseObservation != nil {
		i.afterCloseObservation()
	}

	var reportErr error
	if drainWaitErr != nil {
		reportErr = fmt.Errorf("eBUS work did not drain: %w", drainWaitErr)
	} else {
		reportErr = drainErr
	}
	reportErr = errors.Join(reportErr, closeStepError(closeWaitErr, publishedCloseErr, expiryErr, closeStepEnded, closeResult, lateCloseErr))
	run.report = semdriver.CloseReport{Confirmed: reportErr == nil, Err: reportErr}
	// A missed close deadline is recorded once and a later outcome only refines its diagnostic.
	timedOut := drainWaitErr != nil || deadlineMissed
	if timedOut {
		close(run.reported)
	}

	<-drained
	<-closed
	run.cleanupErr = errors.Join(drainErr, closeErr)
	pending := i.stopWithdrawPending
	if pending != nil {
		run.cleanupErr = errors.Join(i.stopRestErr, closeErr)
	}
	if i.ownedFlow.beforeStopRecord != nil {
		i.ownedFlow.beforeStopRecord()
	}
	i.factory.mu.Lock()
	if pending != nil && !run.flowSettled {
		run.withdrawPending = pending
	}
	i.retireRolloutLocked(run)
	close(run.joined)
	i.factory.mu.Unlock()
	if !timedOut {
		close(run.reported)
	}
}

// closeTimeoutOutcome refines the diagnostic of a close step that missed its deadline from the outcome sampled
// afterwards. The deadline cause is never dropped: the returned errors always carry it, so a close and an expiry
// that both finished before the sample still leave the stop unconfirmed and early. A Close that returned
// contributes its exact error and is not described as unproven; an expiry still running is named as such; when
// both are done the error describes the missed proof deadline and claims neither is running, without stating
// which of the two returned before or after the deadline.
func closeTimeoutOutcome(deadline error, returned bool, closeErr error, expiryRunning bool) (waitErr, published, expiryErr error) {
	switch {
	case !returned:
		return deadline, nil, nil
	case expiryRunning:
		return nil, closeErr, fmt.Errorf("eBUS write deadline expiry of the retired connection did not finish: %w", deadline)
	default:
		return nil, closeErr, fmt.Errorf("eBUS transport close proof missed its deadline; the close and the write deadline expiry had both finished when it was observed: %w", deadline)
	}
}

// closeStepError is the close part of the stop report. The outstanding expiry decided by the timeout snapshot
// stays in the report even when the close step ended after the snapshot: the report was then already decided
// as early (see timedOut in stop), so it must carry the failure that made it early and can never be a
// confirmation before the run joined. The concrete Close error is the one the snapshot published, which is the
// error closeErr later holds. A Close that returned after the snapshot while the close step is still open
// (the write deadline expiry still runs) is carried as lateCloseErr, beside the timeout.
func closeStepError(closeWaitErr, publishedCloseErr, expiryErr error, closeStepEnded bool, closeErr, lateCloseErr error) error {
	switch {
	case closeWaitErr != nil:
		// A close step that ended after the timeout snapshot contributes its concrete error beside the timeout.
		notProven := fmt.Errorf("eBUS transport close was not proven: %w", closeWaitErr)
		if closeStepEnded {
			return errors.Join(notProven, closeErr)
		}
		return errors.Join(notProven, lateCloseErr)
	case expiryErr != nil:
		return errors.Join(publishedCloseErr, expiryErr)
	case closeStepEnded:
		return closeErr
	default:
		return publishedCloseErr
	}
}

func waitForStop(ctx context.Context, done <-chan struct{}) error {
	select {
	case <-done:
		return nil
	default:
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (i *instance) fenceTransport() {
	i.fenceOnce.Do(func() {
		if !i.substrate.Lent && i.substrate.FenceTransport != nil {
			i.substrate.FenceTransport()
		}
	})
}

func (i *instance) drainOwnedWork() error {
	acquired, substrate := i.acquired, i.substrate
	i.failure.Load().stop()
	i.fenceTransport()
	acquired.StopHostSink()
	i.cancel()

	i.mu.Lock()
	i.cancel = nil
	passive := i.passive
	i.passive = nil
	i.admissionState = ""
	done := []<-chan struct{}{i.busDone, i.scanSignals.Done, i.admissionDone, i.revalidationDone, i.addressTableDone}
	if i.lateDevices != nil {
		done = append(done, i.lateDevices.done)
	}
	i.mu.Unlock()

	acquired.History().ResetForRestart()
	// Fence cleanups queued before the stop settle first, and an admission that overlapped the stop
	// finishes before the stop's own withdrawal ends the admission. Neither wait holds a lock.
	i.fenceCleanups.wait()
	i.admitMu.Lock()
	withdrawErr := acquired.WithdrawAdmission()
	i.admitMu.Unlock()
	passiveErr := passive.close(acquired)
	if i.closeLentPassive != nil {
		passiveErr = errors.Join(passiveErr, i.closeLentPassive())
	}
	for _, worker := range done {
		if worker != nil {
			<-worker
		}
	}
	i.scanDelayed.Wait()
	i.steppedWork.Wait()
	if i.lateDevices != nil {
		substrate.Observability.SetAdmittedSourceProvider(nil)
	}
	acquired.WaitPolling()
	if i.ownedFlow.afterStopWithdraw != nil {
		i.ownedFlow.afterStopWithdraw()
	}
	// One read of the slot decides both the re-ask and the retry: a second read could see a fence cleanup
	// that retired the binding in between and report a transient rejection as the final one.
	bound := i.ownedFlow.bound()
	if i.ownedFlow.afterStopBound != nil {
		i.ownedFlow.afterStopBound()
	}
	if withdrawErr != nil && !substrate.Lent && !bound {
		// Only an owning instance has a slot that a fence cleanup can settle; a lent instance keeps its
		// single withdrawal attempt and its error. An overlapping fence cleanup withdrew the fact through
		// the hub and retired the binding after this withdrawal failed: the rejection was transient and
		// nothing is left to retry. Asking the owner again reports the fact's real state, which is nil
		// once it is gone.
		withdrawErr = acquired.WithdrawBoilerThermal()
	}
	retry := withdrawErr != nil && bound
	if !retry {
		i.ownedFlow.retire()
	}
	acquired.ReleaseStoppedAdmission()
	acquired.ReleaseCatalogueState()
	restErr := errors.Join(passiveErr, closeObservability(substrate))
	if retry {
		// The hub rejected the withdrawal: the fact is still published, so the callbacks stay live for
		// the start's Withdraw to retry. Nothing else of the binding survives the stop.
		i.stopWithdrawPending, i.stopRestErr = withdrawErr, restErr
	}
	return errors.Join(withdrawErr, restErr)
}
