package owner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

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

func (a *Acquisition) bindAdmission(source, companion byte) {
	a.admissionMu.Lock()
	defer a.admissionMu.Unlock()
	a.clearAdmission()
	a.poller.SetSourceAndCompanion(source, companion)
	dispatch := &admissionDispatch{owner: a, source: source, companion: companion}
	ctx := context.WithValue(context.Background(), admissionDispatchKey{}, dispatch)
	dispatch.generation, a.cancelAdmission = context.WithCancel(ctx)
	a.admission = dispatch.generation
	a.poller.ResumeAcquisition()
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
	_ = a.AdmitChecked(source, companion)
}

// AdmitChecked is Admit that refuses to bind the new admission while the hub still holds the
// boiler flow fact of the earlier one: a withdrawal the hub rejected leaves the earlier admission,
// its fact and its callbacks untouched, so the caller can retry.
func (a *Acquisition) AdmitChecked(source, companion byte) error {
	if a == nil || a.poller == nil {
		return nil
	}
	poller := a.poller
	poller.pollMu.Lock()
	defer poller.pollMu.Unlock()
	if err := a.WithdrawBoilerThermal(); err != nil {
		return err
	}
	a.bindAdmission(source, companion)
	return nil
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
	pub.mu.Unlock()
	poller.clearBoilerThermalScalar()
	a.bindAdmission(source, companion)
	return nil
}

// BindBoilerThermal installs the host's boiler flow publisher on the source admission that is
// current now. That admission must be live and carry exactly the observed source and companion.
// It never binds, replaces or resumes an admission, and its publisher ends with that admission:
// a later admission, withdrawal, suspension or stop publishes nothing through it.
func (a *Acquisition) BindBoilerThermal(source, companion byte, hub BoilerThermalHub, handle BoilerThermalHandle, qualification string) error {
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
	generation, err := a.admittedGeneration(source, companion)
	if err != nil {
		return err
	}

	withdrawErr := a.WithdrawBoilerThermal()
	current := func() (BoilerThermalHandle, error) { return handle, nil }
	pub := poller.attachBoilerThermal(hub, current)
	lock := poller.boilerPublishLock()
	lock.Lock()
	pub.mu.Lock()
	if withdrawErr != nil && pub.published != nil {
		// The earlier fact is still in the hub: keep the earlier callbacks and the fact so that
		// the host can retry, and report the failure instead of replacing the publisher.
		pub.mu.Unlock()
		lock.Unlock()
		return withdrawErr
	}
	pub.published = nil
	pub.hub, pub.handle, pub.binding = hub, current, binding
	pub.onWithheld = poller.clearBoilerThermalScalar
	pub.suspended = func() bool {
		if generation.Err() != nil {
			return true
		}
		_, suspended := (&semanticPollSchedule{pollMu: &poller.pollMu}).suspension()
		return suspended
	}
	pub.mu.Unlock()
	poller.clearBoilerThermalScalar()
	lock.Unlock()

	a.admissionMu.Lock()
	stillAdmitted := a.admission == generation
	a.admissionMu.Unlock()
	if !stillAdmitted {
		_ = a.WithdrawBoilerThermal()
		return errors.New("source admission changed before the boiler flow binding was installed")
	}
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

// WithdrawBoilerThermal clears the qualified scalar and withdraws its published fact.
func (a *Acquisition) WithdrawBoilerThermal() error {
	poller := a.poller
	poller.mu.Lock()
	pub := poller.boilerThermal
	poller.mu.Unlock()
	if pub == nil {
		return nil
	}
	lock := poller.boilerPublishLock()
	lock.Lock()
	defer lock.Unlock()
	pub.mu.Lock()
	defer pub.mu.Unlock()
	if pub.published != nil {
		wall, mono := pub.now()
		pub.withdrawPublished(pub.currentHandle(), wall, mono)
	}
	pub.clearAdmission()
	poller.clearBoilerThermalScalar()
	if pub.published != nil {
		return pub.lastError
	}
	return nil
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
