package driver

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// OwnedBoilerFlow is the host's boiler flow publication binding for one running start of an owning
// instance. Both functions belong to that start alone: once it stops, or a successor start of the same
// key replaces it, they refuse every call and reach no host callback. The one exception is Withdraw
// after a Stop whose withdrawal of the published fact the hub rejected, described below.
//
// Call order for a host. Start the instance and let it return; the driver alone selects and admits the
// native source, and Start never waits for the host. After Start returns and the host has decided the
// instance is running, call Factory.OwnedBoilerFlow once for that start. Bind only after the admitted
// source was reported (AttachAdmittedSourceNotifier, or the active state of AttachAdmissionTransition)
// and the host holds publication authority for exactly this start; pass the reported source and
// companion back as the observed addresses. Bind fails without effect while the admission is pending,
// degraded, withdrawn or has other addresses. Every admission begins without a binding, so after a new
// active admission bind again; until then the instance reads and publishes the flow as one without a
// hub does. A withdrawal, a failed active probe, a fence, a stop or a newer admission
// end the binding; nothing is published through it afterwards. The functions belong to the start, not to
// an admission: when the same addresses are admitted again, the host calls Bind again on the same
// OwnedBoilerFlow with the handle its hub still honours. No new handle or admission token is needed, the
// bind reads and republishes nothing of the earlier admission, and the next fresh reading publishes. A
// handle the hub revoked is not checked by Bind, which does not call the hub; it never publishes, and a
// valid handle replaces it by a later Bind. A fence, Withdraw or replacing Bind whose
// hub rejects the withdrawal of the published fact keeps the callbacks and the fact, so the host can
// retry Withdraw or Bind; Factory.Admit then fails too and leaves the earlier admission in place until
// the hub accepts the withdrawal. A Stop whose withdrawal the hub rejects does the same: the callbacks
// stay, the start's Withdraw (the only call a stopped start honours) retries the withdrawal, and the key
// cannot be constructed again before the hub accepted it, through that Withdraw or through the cleanup
// of a Bind, a fence cleanup or an explicit Withdraw that overlapped the Stop and removed the fact
// itself. A fence cleanup never reaches a binding installed after the fence.
//
// Fence and withdrawal. A fence of the owner suspends the admission immediately and locally: the
// transport is fenced, the source is suspended and the admission ends before the fence returns, whatever
// the host's hub does. The withdrawal of the published fact is a hub call and completes later, on one
// tracked cleanup worker of the instance, for the exact admission the fence ended; repeated fences of one
// admission make one withdrawal, and Stop waits for it within its own timeout. A stalled hub therefore
// delays the withdrawal alone, never the fence or the supervisor that issued it, and a host admission or
// withdrawal does not hold the instance lock while it calls the hub. The fence cancels exactly one
// admission, captured and suspended together after the transport fence; a fresh reading that waits in the
// host's Begin or Apply at that moment is aborted and commits nothing, and no Celsius value of the ended
// admission is presented. A host Commit that was already entered cannot be recalled: the candidate stays
// known for the cleanup, which withdraws it.
//
// Fence callback contract. The declare function passed to Bind receives the fence callback of the
// current binding as its last argument, and the poller declares again before every publication. The host
// must make that callback the one its hub delivers fences to on EVERY successful declaration, replacing
// the one it held, even when the hub keeps its first declaration otherwise. A callback belongs to one
// binding alone and reaches nothing of a later one, whatever identity it names, so a hub that keeps the
// first callback after a replacing Bind, a rebind or a restart of the same key never delivers a fence to
// the current publisher and leaves its fact and projection in place. A declare that fails registers
// nothing. Declare registers or refreshes the current fence callback and nothing more: a host must not
// call that callback inline from declare, nor wait for it while it services the publication that
// registered it, because the callback operates on the same instance that is publishing and would
// reenter it. The host delivers a fence as a separate control operation, after the publication call
// returned. The instance still processes every current fence and still rejects a publication on revoked
// authority, including when the host already knows the fence. Independent concurrent delivery of control
// is not prohibited.
//
// Lifetime of the callbacks. The poller calls them while it publishes; they must return without calling
// back into the factory, the instance, Bind or Withdraw; this includes the fence callback received by
// declare, which is delivered separately and never from inside the publication. After a replacing Bind, Withdraw or Stop the
// replaced callbacks are never called again, and a transaction they began cannot commit. Until the host
// binds, the instance reads and publishes the flow value exactly as an instance without a hub does; a
// successful Bind withdraws that value and from then on only the qualified fact is published.
type OwnedBoilerFlow struct {
	// Bind installs the host's hub callbacks and publication authority on the admission that is current
	// now. source and companion are the admitted addresses the host observed; they are checked against the
	// admission and never select it. handle is the host's authority for this start, and qualification the
	// host's JSON identity of the flow (empty publishes nothing). An unadmitted, withdrawn or replaced
	// admission, a mismatching handle or qualification, or incomplete callbacks are refused and leave
	// the current binding untouched. A successful call replaces the previous binding of this start and
	// withdraws what it had published.
	Bind func(
		source, companion byte, handle any, qualification string,
		declare func(semreg.AssetID, semreg.SourceID, []semreg.PackValidator, func(semreg.Snapshot) error) error,
		begin func(any, semreg.AssetID) (any, error),
		readAdmitted func(semreg.AssetID) bool,
		snapshot func(semreg.AssetID) (semreg.Snapshot, error),
	) error
	// Withdraw withdraws the published flow fact and ends the binding without touching the admission.
	Withdraw func() error
}

// OwnedBoilerFlow returns the binding of the running, owning instance of key. It changes no admission,
// selects nothing and sends nothing.
func (f *Factory) OwnedBoilerFlow(key semdriver.InstanceKey) (OwnedBoilerFlow, error) {
	built, err := f.admissionInstance(key)
	if err != nil {
		return OwnedBoilerFlow{}, err
	}
	built.mu.Lock()
	runCtx, acquired, running := built.runCtx, built.acquired, built.cancel != nil
	built.mu.Unlock()
	f.mu.Lock()
	run, current := built.run, f.instances[key] == built
	f.mu.Unlock()
	switch {
	case !current || run == nil || !running || runCtx == nil || runCtx.Err() != nil || acquired == nil:
		return OwnedBoilerFlow{}, fmt.Errorf("instance %q is not running", key)
	}
	start := &ownedBoilerFlowStart{instance: built, run: run, runCtx: runCtx, acquired: acquired}
	return OwnedBoilerFlow{Bind: start.bind, Withdraw: start.withdraw}, nil
}

type ownedBoilerFlowStart struct {
	instance *instance
	run      *instanceRun
	runCtx   context.Context
	acquired *owner.Acquisition
}

type ownedBoilerFlowSlot struct {
	bindMu sync.Mutex
	hub    atomic.Pointer[ownedBoilerFlowHub]
	// installing is the hub of a Bind in progress, from before the owner may publish through it until
	// the Bind stored it in hub or retired it, so a stop that overlaps the Bind sees it.
	installing atomic.Pointer[ownedBoilerFlowHub]
	// afterInstall runs inside Bind once the owner holds the new publisher; only tests set it.
	afterInstall func()
	// afterStopWithdraw runs in the stop drain between its withdrawal and the check for a live binding;
	// only tests set it.
	afterStopWithdraw func()
	// afterBoundFirstRead runs in bound between its first look at the slot and its second; only tests set it.
	afterBoundFirstRead func()
	// afterStopBound runs in the stop drain right after it read whether a binding exists; only tests set it.
	afterStopBound func()
	// afterWithdrawLive runs inside the start's Withdraw once it passed its liveness check, before it
	// asks the owner; only tests set it.
	afterWithdrawLive func()
	// beforeStopRecord runs when the stop has finished its work and is about to record its pending
	// withdrawal; only tests set it.
	beforeStopRecord func()
}

func (s *ownedBoilerFlowSlot) retire() {
	s.hub.Swap(nil).retire()
}

// bound reports whether a binding, or a Bind that may already publish through its hub, exists. A Bind
// stores installing before it publishes and transfers it to hub before it clears installing, so the
// reader looks in the opposite order: installing first, hub second. A Bind that finishes between the two
// looks is then seen in hub, and one that has not started cannot have published.
func (s *ownedBoilerFlowSlot) bound() bool {
	installing := s.installing.Load() != nil
	if s.afterBoundFirstRead != nil {
		s.afterBoundFirstRead()
	}
	return installing || s.hub.Load() != nil
}

func (s *ownedBoilerFlowStart) live() error {
	i := s.instance
	f := i.factory
	f.mu.Lock()
	current := f.instances[i.key] == i && i.run == s.run
	stopping := false
	select {
	case <-s.run.stopping:
		stopping = true
	default:
	}
	f.mu.Unlock()
	if !current || stopping || s.runCtx.Err() != nil {
		return fmt.Errorf("instance %q start is no longer running", i.key)
	}
	return nil
}

// endedSignal is the nonblocking terminal check of this start for the owned publisher: the synchronous
// close of the start's stopping channel, which Stop performs before anything drains, and the
// cancellation of the start's own run context. It captures those two values only, never the instance,
// and takes no lock, so it holds while a drain still waits for an admission that waits for the host.
func (s *ownedBoilerFlowStart) endedSignal() func() bool {
	stopping, runCtx := s.run.stopping, s.runCtx
	return func() bool {
		select {
		case <-stopping:
			return true
		default:
		}
		return runCtx.Err() != nil
	}
}

func (s *ownedBoilerFlowStart) bind(
	source, companion byte, handle any, qualification string,
	declare func(semreg.AssetID, semreg.SourceID, []semreg.PackValidator, func(semreg.Snapshot) error) error,
	begin func(any, semreg.AssetID) (any, error),
	readAdmitted func(semreg.AssetID) bool,
	snapshot func(semreg.AssetID) (semreg.Snapshot, error),
) error {
	authority, ok := handle.(owner.BoilerThermalHandle)
	if !ok || nilBoilerFlowValue(handle) {
		return fmt.Errorf("invalid owned boiler flow handle of type %T", handle)
	}
	if declare == nil || begin == nil || readAdmitted == nil || snapshot == nil {
		return errors.New("incomplete owned boiler flow publication hub")
	}
	slot := &s.instance.ownedFlow
	slot.bindMu.Lock()
	defer slot.bindMu.Unlock()
	hub := &ownedBoilerFlowHub{declare: declare, begin: begin, readAdmitted: readAdmitted, snapshot: snapshot}
	slot.installing.Store(hub)
	defer slot.installing.CompareAndSwap(hub, nil)
	if err := s.live(); err != nil {
		hub.retire()
		return err
	}
	if err := s.acquired.BindBoilerThermalUntil(source, companion, hub, authority, qualification, s.endedSignal()); err != nil {
		hub.retire()
		return err
	}
	if slot.afterInstall != nil {
		slot.afterInstall()
	}
	slot.hub.Swap(hub).retire()
	if err := s.live(); err != nil {
		if withdrawErr := s.acquired.WithdrawBoilerThermal(); withdrawErr != nil {
			// The hub rejected the withdrawal of a fact published before the start ended: keep the
			// callbacks, as Stop does, so the start's Withdraw can still remove it.
			s.keepWithdrawal(withdrawErr)
			return errors.Join(err, withdrawErr)
		}
		slot.hub.CompareAndSwap(hub, nil)
		hub.retire()
		// The fact is gone: a Stop that overlapped this Bind and could not withdraw it, in either order
		// of the two, must not leave the key waiting for a Withdraw that has nothing to remove.
		s.settleWithdrawal()
		return err
	}
	return nil
}

// keepWithdrawal records, for a stop that completed without seeing the fact, that the fact is still
// published, so the key is not reusable before the start's Withdraw removed it.
func (s *ownedBoilerFlowStart) keepWithdrawal(err error) {
	i := s.instance
	f := i.factory
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.instances[i.key] == i && i.run == s.run && s.run.withdrawPending == nil {
		s.run.withdrawPending = err
	}
}

// settleWithdrawal records that the hub accepted the withdrawal of the fact of this exact start, so the
// pending rejection of an overlapping Stop is stale: the one recorded already is dropped and one the
// stop records later is not kept. Another start or a replaced instance is left alone.
func (s *ownedBoilerFlowStart) settleWithdrawal() {
	i := s.instance
	f := i.factory
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.instances[i.key] == i && i.run == s.run {
		s.run.flowSettled = true
		s.run.withdrawPending = nil
	}
}

func (s *ownedBoilerFlowStart) withdraw() error {
	slot := &s.instance.ownedFlow
	slot.bindMu.Lock()
	defer slot.bindMu.Unlock()
	if err := s.live(); err != nil {
		return s.withdrawAfterStop(err)
	}
	if slot.afterWithdrawLive != nil {
		slot.afterWithdrawLive()
	}
	err := s.acquired.WithdrawBoilerThermal()
	if err == nil {
		// A failed withdrawal keeps the callbacks, which a second Withdraw needs to remove the fact.
		slot.retire()
		// The call entered while the start was live; a Stop that began meanwhile and whose own
		// withdrawal the hub rejected finds the fact gone.
		s.instance.settleStoppingWithdrawal(s.run)
	}
	return err
}

// withdrawAfterStop is the only call a stopped start still honours: when the hub rejected the
// withdrawal of the published fact at stop, the callbacks were kept and the key stays unusable, so a
// retry that the hub accepts removes the fact, retires the callbacks and frees the key. Any other
// stopped or replaced start refuses with the liveness error.
func (s *ownedBoilerFlowStart) withdrawAfterStop(notLive error) error {
	i := s.instance
	f := i.factory
	f.mu.Lock()
	pending := f.instances[i.key] == i && i.run == s.run && s.run.withdrawPending != nil
	f.mu.Unlock()
	if !pending {
		return notLive
	}
	if err := s.acquired.WithdrawBoilerThermal(); err != nil {
		return err
	}
	i.ownedFlow.retire()
	s.settleWithdrawal()
	return nil
}

// fenceCleanupQueue runs the hub-facing withdrawals that fences queued: at most one worker goroutine per
// instance, started on demand and gone when the queue is empty. A target already queued or running is
// not queued again, so repeated fences of one admission make one withdrawal. The worker takes no
// instance or factory lock while it waits.
type fenceCleanupQueue struct {
	mu      sync.Mutex
	pending []*fenceCleanupTarget
	running *fenceCleanupTarget
	done    chan struct{}
}

func (q *fenceCleanupQueue) submit(i *instance, target *fenceCleanupTarget) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.running != nil && q.running.same(target) {
		return
	}
	for _, queued := range q.pending {
		if queued.same(target) {
			return
		}
	}
	q.pending = append(q.pending, target)
	if q.done == nil {
		q.done = make(chan struct{})
		go q.work(i, q.done)
	}
}

func (q *fenceCleanupQueue) work(i *instance, done chan struct{}) {
	for {
		q.mu.Lock()
		if len(q.pending) == 0 {
			q.running, q.done = nil, nil
			close(done)
			q.mu.Unlock()
			return
		}
		target := q.pending[0]
		q.pending = q.pending[1:]
		q.running = target
		q.mu.Unlock()
		i.withdrawFenced(target.acquired, target.admission)
	}
}

// wait returns once every queued withdrawal ran, whatever its outcome. No lock is held while it waits.
func (q *fenceCleanupQueue) wait() {
	q.mu.Lock()
	done := q.done
	q.mu.Unlock()
	if done != nil {
		<-done
	}
}

func (t *fenceCleanupTarget) same(other *fenceCleanupTarget) bool {
	return t.acquired == other.acquired && t.admission == other.admission
}

// waitFenceCleanups returns once the withdrawals queued by earlier fences completed.
func (i *instance) waitFenceCleanups() { i.fenceCleanups.wait() }

// withdrawFenced withdraws the published fact of an owned binding after the owner was fenced and
// retires the callbacks once the hub accepted the withdrawal. A rejected withdrawal keeps them.
// admission is the source admission that was current at the fence: a binding of any other admission,
// installed since, is left alone.
func (i *instance) withdrawFenced(acquired *owner.Acquisition, admission context.Context) {
	slot := &i.ownedFlow
	slot.bindMu.Lock()
	defer slot.bindMu.Unlock()
	if applied, err := acquired.WithdrawBoundBoilerThermal(admission); applied && err == nil {
		slot.retire()
		i.settleStoppingWithdrawal(nil)
	}
}

// settleStoppingWithdrawal records that the hub accepted the withdrawal of the fact of the instance's
// run (run nil: its current one), after the binding was retired. It only concerns a run that is
// stopping: a Stop that rejected its own withdrawal before this one finds the fact gone, so the pending
// rejection it recorded is dropped and one it records later is not kept. A run that is not stopping is
// left alone, so a later admission and a failing stop of the same run stay retryable.
func (i *instance) settleStoppingWithdrawal(run *instanceRun) {
	f := i.factory
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.instances[i.key] != i || i.run == nil || (run != nil && i.run != run) {
		return
	}
	select {
	case <-i.run.stopping:
		i.run.flowSettled = true
		i.run.withdrawPending = nil
	default:
	}
}

type ownedBoilerFlowHub struct {
	retired      atomic.Bool
	declare      func(semreg.AssetID, semreg.SourceID, []semreg.PackValidator, func(semreg.Snapshot) error) error
	begin        func(any, semreg.AssetID) (any, error)
	readAdmitted func(semreg.AssetID) bool
	snapshot     func(semreg.AssetID) (semreg.Snapshot, error)
}

var errOwnedBoilerFlowRetired = errors.New("owned boiler flow binding is retired")

func (h *ownedBoilerFlowHub) retire() {
	if h != nil {
		h.retired.Store(true)
	}
}

func (h *ownedBoilerFlowHub) Declare(spec owner.BoilerThermalAssetSpec) error {
	if h.retired.Load() {
		return errOwnedBoilerFlowRetired
	}
	return h.declare(spec.AssetID, spec.SourceID, spec.Validators, spec.OnFenced)
}

func (h *ownedBoilerFlowHub) Begin(handle owner.BoilerThermalHandle, asset semreg.AssetID) (owner.BoilerThermalTransaction, error) {
	if h.retired.Load() {
		return nil, errOwnedBoilerFlowRetired
	}
	value, err := h.begin(handle, asset)
	if err != nil {
		return nil, err
	}
	tx, ok := value.(owner.BoilerThermalTransaction)
	if !ok || nilBoilerFlowValue(value) {
		return nil, fmt.Errorf("invalid owned boiler flow transaction of type %T", value)
	}
	return ownedBoilerFlowTransaction{BoilerThermalTransaction: tx, hub: h}, nil
}

func (h *ownedBoilerFlowHub) ReadAdmitted(asset semreg.AssetID) bool {
	return !h.retired.Load() && h.readAdmitted(asset)
}

func (h *ownedBoilerFlowHub) Snapshot(asset semreg.AssetID) (semreg.Snapshot, error) {
	if h.retired.Load() {
		return semreg.Snapshot{}, errOwnedBoilerFlowRetired
	}
	return h.snapshot(asset)
}

type ownedBoilerFlowTransaction struct {
	owner.BoilerThermalTransaction
	hub *ownedBoilerFlowHub
}

func (tx ownedBoilerFlowTransaction) Apply(batch semreg.PublicationBatch, monotonic semreg.MonotonicPoint) error {
	if tx.hub.retired.Load() {
		tx.Abort()
		return errOwnedBoilerFlowRetired
	}
	return tx.BoilerThermalTransaction.Apply(batch, monotonic)
}

func (tx ownedBoilerFlowTransaction) Commit() error {
	if tx.hub.retired.Load() {
		tx.Abort()
		return errOwnedBoilerFlowRetired
	}
	return tx.BoilerThermalTransaction.Commit()
}

func nilBoilerFlowValue(value any) bool {
	switch typed := reflect.ValueOf(value); typed.Kind() {
	case reflect.Invalid:
		return true
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice:
		return typed.IsNil()
	default:
		return false
	}
}
