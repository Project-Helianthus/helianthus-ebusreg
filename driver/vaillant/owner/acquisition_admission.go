package owner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

type admissionDispatch struct {
	owner             *Acquisition
	generation        context.Context
	source, companion byte
}

type admissionDispatchKey struct{}

func admissionFromContext(ctx context.Context) *admissionDispatch {
	if ctx == nil {
		return nil
	}
	dispatch, _ := ctx.Value(admissionDispatchKey{}).(*admissionDispatch)
	return dispatch
}

// AdmissionContext binds a dispatch to the current source admission.
func (a *Acquisition) AdmissionContext(caller context.Context) (context.Context, context.CancelFunc) {
	a.admissionMu.Lock()
	admission := a.admission
	a.admissionMu.Unlock()
	if admission == nil {
		return nil, nil
	}
	return withAdmissionCaller(admission, caller)
}

type admissionCallerContext struct {
	context.Context
	caller context.Context
}

func (ctx admissionCallerContext) Value(key any) any {
	if value := ctx.Context.Value(key); value != nil {
		return value
	}
	return ctx.caller.Value(key)
}

func withAdmissionCaller(admission, caller context.Context) (context.Context, context.CancelFunc) {
	if caller == nil {
		return admission, func() {}
	}
	var ctx context.Context
	var cancel context.CancelFunc
	if deadline, ok := caller.Deadline(); ok {
		ctx, cancel = context.WithDeadline(admission, deadline)
	} else {
		ctx, cancel = context.WithCancel(admission)
	}
	stop := context.AfterFunc(caller, cancel)
	if caller.Err() != nil {
		cancel()
	}
	return admissionCallerContext{ctx, caller}, func() {
		stop()
		cancel()
	}
}

func (p *vaillantSemanticPoller) admissionDispatchCurrent(ctx context.Context, source byte) bool {
	dispatch := admissionFromContext(ctx)
	if dispatch == nil {
		return true
	}
	currentSource, companion := p.sourceAndCompanion()
	// A dispatch bound to a stopping signal is no longer current once the signal closes, which
	// happens before the admission itself is withdrawn.
	return !explorerStopped(ctx) && ctx.Err() == nil && dispatch.generation.Err() == nil && dispatch.owner.poller == p && source == dispatch.source &&
		source == currentSource && companion == dispatch.companion
}

func (a *Acquisition) enqueueAdmittedTask(admission context.Context, key semanticTaskKey, priority semanticTaskPriority, refresh func(context.Context)) {
	a.admissionMu.Lock()
	if a.admission != admission {
		a.admissionMu.Unlock()
		return
	}
	if a.queuedAdmissions == nil {
		a.queuedAdmissions = make(map[semanticTaskKey]context.Context)
	}
	a.queuedAdmissions[key] = admission
	a.admissionMu.Unlock()
	a.poller.enqueueTask(key, priority, func(taskCtx context.Context) {
		a.admissionMu.Lock()
		admission := a.queuedAdmissions[key]
		delete(a.queuedAdmissions, key)
		a.admissionMu.Unlock()
		if admission == nil || admission.Err() != nil {
			return
		}
		ctx, cancel := withAdmissionCaller(admission, taskCtx)
		defer cancel()
		if ctx.Err() == nil {
			refresh(ctx)
		}
	})
}

func (a *Acquisition) clearAdmission() {
	if a.cancelAdmission != nil {
		a.cancelAdmission()
		a.cancelAdmission = nil
		a.admission = nil
	}
	clear(a.queuedAdmissions)
}

func (a *Acquisition) bindAdmission(source, companion byte) context.Context {
	a.admissionMu.Lock()
	defer a.admissionMu.Unlock()
	a.clearAdmission()
	dispatch := &admissionDispatch{owner: a, source: source, companion: companion}
	ctx := context.WithValue(context.Background(), admissionDispatchKey{}, dispatch)
	dispatch.generation, a.cancelAdmission = context.WithCancel(ctx)
	a.admission = dispatch.generation
	a.poller.setSourceAndCompanion(source, companion, dispatch)
	a.poller.ResumeAcquisition()
	return dispatch.generation
}

// SuspendForFence is Suspend for a fence of the owner. Under one hold of admissionMu it captures the
// exact source admission it cancels and suspends acquisition, so no admission can be bound between the
// capture and the cancellation. It returns the generation it canceled or, when none was active, the
// admission of a boiler flow binding that had already ended and is still present; it is nil when there
// is neither, and never identifies an admission bound after the call.
func (a *Acquisition) SuspendForFence() context.Context {
	if a == nil || a.poller == nil {
		return nil
	}
	a.admissionMu.Lock()
	defer a.admissionMu.Unlock()
	ended := a.endedAdmissionLocked()
	a.clearAdmission()
	a.poller.SuspendAcquisition()
	return ended
}

// endedAdmissionLocked is the admission that is current or, when none is, that of the binding that had
// already ended. The caller holds admissionMu.
func (a *Acquisition) endedAdmissionLocked() context.Context {
	if a.admission != nil {
		return a.admission
	}
	if bound := a.boundThermal.Load(); bound != nil {
		return bound.generation
	}
	return a.poller.lastBoilerFlowAdmission()
}

// SuspendForAdmission starts suspended and releases the gate when the instance stops.
func (a *Acquisition) SuspendForAdmission(ctx context.Context) {
	a.Suspend()
	context.AfterFunc(ctx, a.poller.ResumeAcquisition)
}

// ReleaseStoppedAdmission removes the suspension after cancellation.
// Waiters leave through their cancelled contexts.
func (a *Acquisition) ReleaseStoppedAdmission() {
	semanticPollSuspensions.Delete(&a.poller.pollMu)
}

// Admit binds the addresses at a task boundary before resuming polling.
func (a *Acquisition) Admit(source, companion byte) {
	_ = a.AdmitChecked(source, companion, false)
}

// AdmitChecked is Admit. With unbound it refuses to bind the new admission while the hub still
// holds the boiler flow fact of the earlier one: a withdrawal the hub rejected leaves the earlier
// admission, its fact and its callbacks untouched, so the caller can retry, and the new admission
// begins without any boiler flow publisher, so the poller reads and publishes the flow value as an
// instance without a hub does until BindBoilerThermal installs one. Without unbound it is the lent
// admission: a rejected withdrawal does not stop the new addresses from binding.
func (a *Acquisition) AdmitChecked(source, companion byte, unbound bool) error {
	_, err := a.AdmitGeneration(source, companion, unbound)
	return err
}

// AdmitGeneration is AdmitChecked that also returns the source admission it bound, so a caller that
// relocks afterwards can verify that exact generation is still active before it acts on it. It is nil
// when nothing was bound.
func (a *Acquisition) AdmitGeneration(source, companion byte, unbound bool) (context.Context, error) {
	if a == nil || a.poller == nil {
		return nil, nil
	}
	poller := a.poller
	poller.pollMu.Lock()
	defer poller.pollMu.Unlock()
	if !unbound {
		_ = a.WithdrawBoilerThermal()
		return a.bindAdmission(source, companion), nil
	}
	// A hub that rejects the withdrawal keeps the earlier publisher exactly as it was.
	// The retirement also detaches the publisher, in the same publication critical section, so an
	// operation that selects the publisher afterwards sees none.
	if err := a.retireAndDetachBoilerThermal(); err != nil {
		return nil, err
	}
	if err := poller.withdrawMeasuredBoilerFlow(poller.lastBoilerFlowAdmission()); err != nil {
		return nil, err
	}
	return a.bindAdmission(source, companion), nil
}

// AdmitBoilerThermal binds the host's admitted generation and resumes acquisition.
func (a *Acquisition) AdmitBoilerThermal(source, companion byte, hub BoilerThermalHub, handle BoilerThermalHandle, qualification string) error {
	binding, err := parseBoilerThermalQualification(source, handle, qualification)
	if err != nil {
		return err
	}

	poller := a.poller
	poller.pollMu.Lock()
	defer poller.pollMu.Unlock()
	withdrawErr := a.WithdrawBoilerThermal()
	current := func() (BoilerThermalHandle, error) { return handle, nil }
	pub := poller.attachBoilerThermal(hub, current)
	lock := poller.boilerPublishLock()
	lock.Lock()
	defer lock.Unlock()
	pub.mu.Lock()
	if withdrawErr != nil && pub.published != nil && pub.published.matches(handle) {
		pub.mu.Unlock()
		return withdrawErr
	}
	pub.published = nil
	pub.hub, pub.handle, pub.binding = hub, current, binding
	pub.onWithheld = poller.clearBoilerThermalScalar
	pub.suspended = func() bool {
		_, suspended := (&semanticPollSchedule{pollMu: &poller.pollMu}).suspension()
		return suspended
	}
	// The lent publisher is not bound to one admission generation.
	pub.ended = nil
	pub.mu.Unlock()
	poller.clearBoilerThermalScalar()
	a.bindAdmission(source, companion)
	return nil
}

// BindBoilerThermal installs the host's boiler flow publisher on the source admission that is
// current now. That admission must be live and carry exactly the observed source and companion.
// It never binds, replaces or resumes an admission, and its publisher ends with that admission:
// a later admission, withdrawal, suspension or stop publishes nothing through it.
//
// The install is linearized against Suspend: under the boiler publication lock the exact admission
// that was checked first is validated again under admissionMu, and only then is the publisher
// attached and the binding stored, before admissionMu is released. A suspension that wins that race
// refuses the bind and leaves the publisher absent and the retained flow value intact; one that
// follows is an ordinary later suspension, which the publisher's own suspension check observes.
// The lock order is pollMu, the boiler publication lock, admissionMu, the poller lock, the publisher
// lock. No hub call is made under admissionMu; the only
// callback it reaches is the poller's clock, read once when the first publisher is created.
func (a *Acquisition) BindBoilerThermal(source, companion byte, hub BoilerThermalHub, handle BoilerThermalHandle, qualification string) error {
	return a.BindBoilerThermalUntil(source, companion, hub, handle, qualification, nil)
}

// BindBoilerThermalUntil is BindBoilerThermal for a publisher that also ends with a terminal signal of
// the caller's own start. startEnded must be a nonblocking read of signals captured by the caller, it
// takes no lock and calls nothing of the host; once it reports true the publisher refuses every upsert
// exactly as it does after its admission ended, and withdrawals stay allowed. A nil startEnded adds
// no end beyond the admission's.
func (a *Acquisition) BindBoilerThermalUntil(source, companion byte, hub BoilerThermalHub, handle BoilerThermalHandle, qualification string, startEnded func() bool) error {
	if a == nil || a.poller == nil {
		return errors.New("boiler flow binding needs an acquisition")
	}
	binding, err := parseBoilerThermalQualification(source, handle, qualification)
	if err != nil {
		return err
	}
	// Source admissions and publisher installs are ordered by the task boundary lock, as Admit does,
	// so a newer admission cannot land between the generation check and the install.
	poller := a.poller
	poller.pollMu.Lock()
	defer poller.pollMu.Unlock()
	// Refuse an unobserved or inactive admission before the hub or the publisher is touched.
	generation, err := a.admittedGeneration(source, companion)
	if err != nil {
		return err
	}

	// A hub that rejects the withdrawal of the earlier fact leaves the earlier publisher, its
	// qualification, observation and projection exactly as they were. The withdrawal is a hub call
	// and runs outside admissionMu.
	if err := a.retireBoilerThermal(); err != nil {
		return err
	}
	current := func() (BoilerThermalHandle, error) { return handle, nil }
	lock := poller.boilerPublishLock()
	lock.Lock()
	defer lock.Unlock()

	a.admissionMu.Lock()
	if a.admission != generation || generation.Err() != nil {
		a.admissionMu.Unlock()
		return errors.New("source admission changed before the boiler flow binding was installed")
	}
	pub := poller.attachBoilerThermal(hub, current)
	pub.mu.Lock()
	// A reading retained while the predecessor was being retired is the predecessor's, never the
	// successor's.
	pub.published, pub.attempt, pub.good = nil, nil, nil
	pub.hub, pub.handle, pub.binding = hub, current, binding
	pub.onWithheld = poller.clearBoilerThermalScalar
	pub.suspended = func() bool {
		if generation.Err() != nil {
			return true
		}
		_, suspended := (&semanticPollSchedule{pollMu: &poller.pollMu}).suspension()
		return suspended
	}
	// Every upsert is refused once this exact admission or the caller's start ended; a withdrawal never is.
	pub.ended = func() bool { return generation.Err() != nil || startEnded != nil && startEnded() }
	install := &boundBoilerThermal{generation: generation}
	pub.onFenced = poller.boundFenceHandler(pub, a, install)
	a.boundThermal.Store(install)
	pub.mu.Unlock()
	a.admissionMu.Unlock()
	poller.clearBoilerThermalScalar()
	return nil
}

func (a *Acquisition) admittedGeneration(source, companion byte) (context.Context, error) {
	a.admissionMu.Lock()
	generation := a.admission
	a.admissionMu.Unlock()
	if generation == nil || generation.Err() != nil {
		return nil, errors.New("no source admission is active")
	}
	dispatch := admissionFromContext(generation)
	if dispatch == nil || dispatch.owner != a || dispatch.source != source || dispatch.companion != companion {
		return nil, errors.New("the admitted source is not the observed one")
	}
	return generation, nil
}

func parseBoilerThermalQualification(source byte, handle BoilerThermalHandle, qualification string) (*boilerThermalBinding, error) {
	if qualification == "" {
		return nil, nil
	}
	binding := new(boilerThermalBinding)
	if err := json.Unmarshal([]byte(qualification), binding); err != nil {
		return nil, fmt.Errorf("invalid boiler flow qualification: %w", err)
	}
	if !binding.valid() || !binding.matches(handle) || binding.Identity.Initiator != source {
		return nil, errors.New("boiler flow qualification does not match the admitted identity")
	}
	return binding, nil
}

// boundBoilerThermal identifies one BindBoilerThermal install and the source admission it belongs to.
type boundBoilerThermal struct {
	generation context.Context
}

// boundFenceHandler is the hub fence callback of one install. A callback that a hub retained from an
// earlier install reaches nothing of a later one, whatever identity it names.
func (p *vaillantSemanticPoller) boundFenceHandler(pub *boilerThermalPublisher, a *Acquisition, install *boundBoilerThermal) func(semreg.Snapshot) error {
	return func(snapshot semreg.Snapshot) error {
		lock := p.boilerPublishLock()
		lock.Lock()
		defer lock.Unlock()
		pub.mu.Lock()
		defer pub.mu.Unlock()
		if a.boundThermal.Load() != install {
			return nil
		}
		if pub.binding != nil && pub.binding.fencedBy(snapshot) ||
			pub.published != nil && pub.published.fencedBy(snapshot) {
			pub.published = nil
			pub.clearAdmission()
			p.clearBoilerThermalScalar()
		}
		return nil
	}
}

// BoilerThermalAdmission identifies the source admission a fence ends: the one that is current now
// or, when none is, the admission of a binding that had already ended and is still present. It is nil
// when there is neither, and never identifies an admission bound after the call.
func (a *Acquisition) BoilerThermalAdmission() context.Context {
	a.admissionMu.Lock()
	defer a.admissionMu.Unlock()
	return a.endedAdmissionLocked()
}

// WithdrawBoundBoilerThermal is WithdrawBoilerThermal for the publisher that BindBoilerThermal
// installed on exactly the given admission, as BoilerThermalAdmission identified it. A publisher of
// any other admission, and any publisher at all when admission is nil, is left alone. It reports
// whether it applied.
func (a *Acquisition) WithdrawBoundBoilerThermal(admission context.Context) (bool, error) {
	applied, err := a.withdrawBoilerThermal(func(bound *boundBoilerThermal) bool {
		return bound != nil && admission != nil && bound.generation == admission
	}, false, false)
	if graphErr := a.poller.withdrawMeasuredBoilerFlow(admission); graphErr != nil {
		log.Printf("semantic_heat_generator_flow_withdrawal_failed err=%v", graphErr)
	}
	return applied, err
}

// retireBoilerThermal retires the earlier publisher's state in one operation under the boiler
// publication lock and the publisher's lock: it withdraws the published fact and, only once the hub
// accepted that, clears the qualification, the retained observation and the Celsius projection. No
// readback can publish the earlier fact between the withdrawal and the clear. A hub that rejects the
// withdrawal leaves everything exactly as it was and the rejection is returned.
func (a *Acquisition) retireBoilerThermal() error {
	_, err := a.withdrawBoilerThermal(func(*boundBoilerThermal) bool { return true }, true, false)
	return err
}

// retireAndDetachBoilerThermal is retireBoilerThermal that, once the hub accepted the withdrawal,
// also detaches the publisher from the poller before the publication lock is released. A rejected
// withdrawal detaches nothing.
func (a *Acquisition) retireAndDetachBoilerThermal() error {
	_, err := a.withdrawBoilerThermal(func(*boundBoilerThermal) bool { return true }, true, true)
	return err
}

// WithdrawBoilerThermal clears the qualified scalar and withdraws its published fact.
func (a *Acquisition) WithdrawBoilerThermal() error {
	admission := a.poller.lastBoilerFlowAdmission()
	_, err := a.withdrawBoilerThermal(func(*boundBoilerThermal) bool { return true }, false, false)
	if admission != nil && admission.Err() != nil {
		err = errors.Join(err, a.poller.withdrawMeasuredBoilerFlow(admission))
	}
	return err
}

// withdrawBoilerThermal withdraws the published fact of the publisher when applies accepts its
// install, and clears its state. With keepOnRefusal a rejected withdrawal clears nothing. With
// detach the publisher is also removed from the poller once the withdrawal completed. The publisher
// is selected only after the boiler publication lock is held, so an operation that waited for the
// lock never acts on a publisher a readmission detached meanwhile; the poller lock is released
// before any other lock is taken.
func (a *Acquisition) withdrawBoilerThermal(applies func(*boundBoilerThermal) bool, keepOnRefusal, detach bool) (bool, error) {
	poller := a.poller
	lock := poller.boilerPublishLock()
	lock.Lock()
	defer lock.Unlock()
	poller.mu.Lock()
	pub := poller.boilerThermal
	poller.mu.Unlock()
	if pub == nil {
		return false, nil
	}
	pub.mu.Lock()
	defer pub.mu.Unlock()
	if !applies(a.boundThermal.Load()) {
		return false, nil
	}
	if pub.published != nil {
		wall, mono := pub.now()
		pub.withdrawPublished(pub.currentHandle(), wall, mono)
		if keepOnRefusal && pub.published != nil && pub.lastError != nil {
			return true, pub.lastError
		}
	}
	pub.clearAdmission()
	poller.clearBoilerThermalScalar()
	if pub.published != nil {
		return true, pub.lastError
	}
	a.boundThermal.Store(nil)
	if detach {
		poller.mu.Lock()
		if poller.boilerThermal == pub {
			poller.boilerThermal = nil
		}
		poller.mu.Unlock()
	}
	return true, nil
}

func (b *boilerThermalBinding) fencedBy(snapshot semreg.Snapshot) bool {
	id := b.Identity
	if snapshot.AssetID != id.Asset {
		return false
	}
	for _, cursor := range snapshot.Cursors {
		if cursor.SourceID == id.Source && cursor.SourceEpochID == id.Epoch && cursor.DriverGeneration == id.Generation && cursor.Fenced {
			return true
		}
	}
	for _, source := range snapshot.Sources {
		if source.SourceID == id.Source && source.SourceEpochID == id.Epoch && source.State == semreg.SourceRetired {
			return true
		}
	}
	return false
}
