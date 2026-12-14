package owner

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/input"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

func TestAcquisitionDispatchChecksAdmissionAndAddressesBeforeSend(t *testing.T) {
	for _, tc := range []struct {
		name        string
		mutate      func(*Acquisition)
		frameSource byte
	}{
		{"withdrawn", func(a *Acquisition) { a.Suspend() }, 0x31},
		{"same addresses replaced without withdrawal", func(a *Acquisition) { a.Admit(0x31, 0x36) }, 0x31},
		{"same addresses readmitted", func(a *Acquisition) { a.Suspend(); a.Admit(0x31, 0x36) }, 0x31},
		{"current source changed", func(a *Acquisition) { a.poller.SetSourceAndCompanion(0x33, 0x36) }, 0x31},
		{"current companion changed", func(a *Acquisition) { a.poller.SetSourceAndCompanion(0x31, 0x38) }, 0x31},
		{"frame and current source move together", func(a *Acquisition) { a.poller.SetSourceAndCompanion(0x33, 0x36) }, 0x33},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acquired := NewAcquisition(Config{}, Substrate{})
			acquired.Admit(0x31, 0x36)
			ctx, cancel := acquired.AdmissionContext(context.Background())
			defer cancel()
			poller := acquired.poller
			sends := 0
			poller.sendFrameFn = func(context.Context, protocol.Frame) (*protocol.Frame, error) {
				sends++
				return &protocol.Frame{}, nil
			}
			if _, err := poller.sendSemanticFrame(ctx, protocol.Frame{Source: 0x31}); err != nil || sends != 1 {
				t.Fatalf("current admission sent %d frames, error %v", sends, err)
			}
			tc.mutate(acquired)
			if _, err := poller.sendSemanticFrame(ctx, protocol.Frame{Source: tc.frameSource}); !errors.Is(err, errRawFrameSourceNotAdmitted) || sends != 1 {
				t.Fatalf("stale dispatch sent %d total frames, error %v", sends, err)
			}
			if poller.scheduleDispatchCurrent(ctx, tc.frameSource, 0x15) {
				t.Fatal("schedule send path accepted the stale dispatch")
			}
		})
	}
}

func TestAcquisitionDispatchCannotUseAnotherPollerWithTheSameAddresses(t *testing.T) {
	first := NewAcquisition(Config{}, Substrate{})
	second := NewAcquisition(Config{}, Substrate{})
	first.Admit(0x31, 0x36)
	second.Admit(0x31, 0x36)
	ctx, cancel := first.AdmissionContext(context.Background())
	defer cancel()
	second.poller.sendFrameFn = func(context.Context, protocol.Frame) (*protocol.Frame, error) {
		t.Fatal("sent a frame on another poller using the first poller's dispatch")
		return nil, nil
	}
	if _, err := second.poller.sendSemanticFrame(ctx, protocol.Frame{Source: 0x31}); !errors.Is(err, errRawFrameSourceNotAdmitted) {
		t.Fatalf("cross-instance send error = %v", err)
	}
}

func TestScheduleReadbackUsesItsWriteAdmissionWithAFreshDeadline(t *testing.T) {
	h := newVaillantPublicationHarness(t, "")
	acquired := &Acquisition{poller: h.poller}
	h.poller.controller = vaillantPublicationController
	const source, companion = vaillantPublicationSource, 0x36
	acquired.Admit(source, companion)

	caller, cancelCaller := context.WithTimeout(h.ctx, 5*time.Second)
	defer cancelCaller()
	write, finishWrite := acquired.AdmissionContext(caller)
	defer finishWrite()
	readback := scheduleReadbackContext(write)
	finishWrite()
	cancelCaller()

	if _, hasWriteDeadline := readback.Deadline(); hasWriteDeadline || readback.Err() != nil {
		t.Fatal("readback inherited the completed write's deadline or cancellation")
	}
	if cfg := h.poller.readB555Config(readback, 0, b555HCHeating); cfg == nil {
		t.Fatal("readback did not reach the synthetic wire after its caller finished")
	}

	acquired.Suspend()
	acquired.Admit(source, companion)
	before := h.site.clock.Now()
	if readback.Err() != context.Canceled {
		t.Fatal("withdrawal did not cancel the original readback")
	}
	h.poller.refreshScheduleForProgram(context.WithoutCancel(readback), 0, b555HCHeating, 2)
	if h.site.clock.Now() != before {
		t.Fatal("readback from the retired admission reached the synthetic wire")
	}

	next, finishNext := acquired.AdmissionContext(h.ctx)
	finishNext()
	if cfg := h.poller.readB555Config(scheduleReadbackContext(next), b555ZoneDHW, b555HCDHW); cfg == nil {
		t.Fatal("readback from the successor admission did not reach the synthetic wire")
	}
}

func TestDiscoveryPrimingUsesItsQueuedAdmissionAtSend(t *testing.T) {
	h := newVaillantPublicationHarness(t, "")
	poller := h.poller
	poller.controller = vaillantPublicationController
	poller.boilerAddress = vaillantPublicationBoiler
	poller.zones = map[byte]*vaillantZoneSnapshot{0: {}}
	acquired := &Acquisition{poller: poller}
	const source, companion = vaillantPublicationSource, 0x36
	acquired.Admit(source, companion)

	var wantDispatch *admissionDispatch
	sends := make(map[byte]int)
	poller.sendFrameFn = func(ctx context.Context, frame protocol.Frame) (*protocol.Frame, error) {
		if got := admissionFromContext(ctx); got == nil || got != wantDispatch {
			t.Errorf("priming frame to %02x carried admission %p, want %p", frame.Target, got, wantDispatch)
		}
		sends[frame.Target]++
		return h.site.send(ctx, frame)
	}
	enqueue := func() *admissionDispatch {
		ctx, finishDiscovery := acquired.AdmissionContext(h.ctx)
		defer finishDiscovery()
		poller.enqueueControllerSemanticPriming(ctx)
		poller.enqueueBoilerStatusPriming(ctx)
		return admissionFromContext(ctx)
	}

	enqueue()
	acquired.Suspend()
	acquired.Admit(source, companion)
	h.drainTasks()
	if len(sends) != 0 {
		t.Fatalf("priming from the retired admission sent frames: %v", sends)
	}

	enqueue()
	acquired.Suspend()
	acquired.Admit(source, companion)
	wantDispatch = enqueue()
	if got := len(poller.tasks.queue); got != 8 {
		t.Fatalf("coalesced priming queue has %d tasks, want 5 controller and 3 boiler tasks", got)
	}
	h.drainTasks()
	if sends[vaillantPublicationController] == 0 || sends[vaillantPublicationBoiler] == 0 {
		t.Fatalf("successor priming did not reach both targets: %v", sends)
	}
}

func TestAcquisitionAdmitClearsStateBoundToTheOldSource(t *testing.T) {
	const oldSource, oldCompanion = 0x10, 0x15
	const nextSource, nextCompanion = 0x33, 0x38
	acquired := NewAcquisition(Config{}, Substrate{})
	poller := acquired.poller
	acquired.Admit(oldSource, oldCompanion)
	assertAcquisitionAddresses(t, poller, oldSource, oldCompanion)
	selector := input.B524Selector{Opcode: 2, Group: 3, Instance: 1, Register: 3}
	poller.dhwThermal.samples = map[uint16]dhwThermalSample{2: {source: oldSource}}
	poller.controllerThermal = controllerThermalState{
		start:      time.Unix(1, 0),
		samples:    map[input.B524Selector]dhwThermalSample{selector: {source: oldSource}},
		zoneLimits: map[byte]zoneLimitObservation{1: {}},
	}
	poller.controllerWriteWitnesses = map[input.B524Selector]controllerWriteWitness{
		selector: {expires: time.Unix(2, 0)},
	}
	poller.thermalBindingWitnesses = map[thermalBindingPosition]registry.QualifiedIdentityWitness{
		{group: 3, instance: 1}: {Current: true},
	}

	acquired.Admit(oldSource, nextCompanion)
	assertAcquisitionAddresses(t, poller, oldSource, nextCompanion)
	if len(poller.dhwThermal.samples) != 1 || len(poller.controllerThermal.samples) != 1 ||
		len(poller.controllerThermal.zoneLimits) != 1 || poller.controllerThermal.start.IsZero() ||
		len(poller.controllerWriteWitnesses) != 1 || len(poller.thermalBindingWitnesses) != 1 {
		t.Fatal("a companion-only change discarded source-bound state")
	}

	acquired.Suspend()
	acquired.Admit(nextSource, nextCompanion)
	assertAcquisitionAddresses(t, poller, nextSource, nextCompanion)
	if len(poller.dhwThermal.samples) != 0 || poller.controllerThermal.samples != nil ||
		poller.controllerThermal.zoneLimits != nil || !poller.controllerThermal.start.IsZero() ||
		len(poller.controllerWriteWitnesses) != 0 || len(poller.thermalBindingWitnesses) != 0 {
		t.Fatal("source change kept state bound to the old source")
	}
}

func TestAcquisitionWithdrawLeavesRunningTaskAtItsOldSource(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	acquired := NewAcquisition(Config{}, Substrate{})
	poller := acquired.poller
	schedule := poller.pollSchedule()
	acquired.Admit(0x10, 0x15)
	inTask := make(chan struct{})
	finish := make(chan struct{})
	endedAt := make(chan byte, 1)
	go schedule.withPollLock(ctx, func(ctx context.Context) {
		close(inTask)
		select {
		case <-finish:
		case <-ctx.Done():
		}
		source, _ := poller.sourceAndCompanion()
		endedAt <- source
	})
	select {
	case <-inTask:
	case <-ctx.Done():
		t.Fatal("first task did not start")
	}
	acquired.Suspend()
	close(finish)
	select {
	case source := <-endedAt:
		if source != 0x10 {
			t.Fatalf("withdrawing changed the source in flight to %02x", source)
		}
	case <-ctx.Done():
		t.Fatal("first task did not end after withdrawal")
	}

	blocked, stopBlocked := context.WithCancel(ctx)
	stopBlocked()
	if unlock, ok := poller.LockPollResumed(blocked); ok {
		unlock()
		t.Fatal("next task acquired the poll lock after withdrawal")
	}
	acquired.Admit(0x33, 0x38)
	if unlock, ok := poller.LockPollResumed(ctx); ok {
		defer unlock()
		assertAcquisitionAddresses(t, poller, 0x33, 0x38)
	} else {
		t.Fatalf("next task did not resume: %v", ctx.Err())
	}
}

func TestAcquisitionAdmissionReleasesStoppedSuspension(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	acquired := NewAcquisition(Config{}, Substrate{})
	acquired.SuspendForAdmission(ctx)
	schedule := acquired.poller.pollSchedule()
	resume, suspended := schedule.suspension()
	if !suspended {
		t.Fatal("acquisition started without a suspension")
	}
	cancel()
	select {
	case <-resume:
		if _, suspended := schedule.suspension(); suspended {
			t.Fatal("stopped acquisition kept its suspension")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stop did not release suspension")
	}
}

func TestAcquisitionAdmitWaitsForTheRunningTask(t *testing.T) {
	acquired := NewAcquisition(Config{}, Substrate{})
	poller := acquired.poller
	acquired.Admit(0x10, 0x15)
	poller.pollMu.Lock()
	locked := true
	defer func() {
		if locked {
			poller.pollMu.Unlock()
		}
	}()
	started, admitted := make(chan struct{}), make(chan struct{})
	go func() {
		close(started)
		acquired.Admit(0x33, 0x38)
		close(admitted)
	}()
	<-started
	select {
	case <-admitted:
		t.Fatal("Admit crossed a running task's poll lock")
	case <-time.After(25 * time.Millisecond):
	}
	assertAcquisitionAddresses(t, poller, 0x10, 0x15)
	poller.pollMu.Unlock()
	locked = false
	select {
	case <-admitted:
		assertAcquisitionAddresses(t, poller, 0x33, 0x38)
	case <-time.After(5 * time.Second):
		t.Fatal("Admit did not finish after the task released the poll lock")
	}
}

func assertAcquisitionAddresses(t *testing.T, poller *vaillantSemanticPoller, source, companion byte) {
	t.Helper()
	gotSource, gotCompanion := poller.sourceAndCompanion()
	if gotSource != source || gotCompanion != companion {
		t.Fatalf("source and companion = %02x, %02x, want %02x, %02x", gotSource, gotCompanion, source, companion)
	}
}

func TestAcquisitionBindBoilerThermalNeverBindsAnAdmission(t *testing.T) {
	handle := recordingThermalHandle{source: "source:synthetic-boiler", epoch: "epoch:synthetic-boiler", generation: "1"}
	hub := &recordingThermalHub{}
	acquired := NewAcquisition(Config{}, Substrate{})
	if err := acquired.BindBoilerThermal(0x31, 0x36, hub, handle, ""); err == nil {
		t.Fatal("bound before any admission")
	}
	if acquired.admission != nil || acquired.poller.boilerThermal != nil {
		t.Fatal("a refused binding created an admission or a publisher")
	}
	acquired.Admit(0x31, 0x36)
	admission := acquired.admission
	for _, observed := range [][2]byte{{0x33, 0x36}, {0x31, 0x38}, {0x33, 0x38}} {
		if err := acquired.BindBoilerThermal(observed[0], observed[1], hub, handle, ""); err == nil {
			t.Fatalf("bound observed addresses %02x, %02x", observed[0], observed[1])
		}
	}
	if acquired.admission != admission || acquired.poller.boilerThermal != nil {
		t.Fatal("a refused binding changed the admission or installed a publisher")
	}
	if err := acquired.BindBoilerThermal(0x31, 0x36, hub, handle, ""); err != nil {
		t.Fatal(err)
	}
	if acquired.admission != admission || admission.Err() != nil {
		t.Fatal("binding replaced the admission it follows")
	}
	publisher := acquired.poller.boilerThermal
	if publisher == nil || publisher.hub != hub || publisher.suspended == nil || publisher.suspended() {
		t.Fatalf("publisher after binding: %+v", publisher)
	}

	// The publisher ends with its admission even when the poller is released by other means.
	acquired.Suspend()
	acquired.poller.ResumeAcquisition()
	if admission.Err() == nil || !publisher.suspended() {
		t.Fatal("publisher outlived its admission")
	}
	if err := acquired.BindBoilerThermal(0x31, 0x36, hub, handle, ""); err == nil {
		t.Fatal("bound a suspended admission")
	}
	acquired.Admit(0x31, 0x36)
	if publisher.binding != nil || publisher.published != nil {
		t.Fatal("a newer admission kept the earlier binding")
	}
}

// A bind that is waiting for the task boundary meets the admission that was current when it ran, not
// the one it was called under: when another source was admitted meanwhile it is refused before it
// installs a publisher or clears the legacy flow scalar of the newer admission.
func TestAcquisitionBindBoilerThermalRefusesAnAdmissionThatChangedWhileWaiting(t *testing.T) {
	handle := recordingThermalHandle{source: "source:synthetic-boiler", epoch: "epoch:synthetic-boiler", generation: "1"}
	hub := &recordingThermalHub{}
	acquired := NewAcquisition(Config{}, Substrate{})
	acquired.Admit(0x31, 0x36)
	poller := acquired.poller
	poller.mu.Lock()
	poller.boilerFlowCached = true
	poller.mu.Unlock()

	poller.pollMu.Lock()
	done := make(chan error, 1)
	go func() { done <- acquired.BindBoilerThermal(0x31, 0x36, hub, handle, "") }()
	select {
	case err := <-done:
		poller.pollMu.Unlock()
		t.Fatalf("bind did not wait for the task boundary: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	acquired.bindAdmission(0x33, 0x38)
	poller.pollMu.Unlock()
	if err := <-done; err == nil {
		t.Fatal("bind accepted an admission that another source replaced")
	}
	poller.mu.Lock()
	cached, publisher := poller.boilerFlowCached, poller.boilerThermal
	poller.mu.Unlock()
	if publisher != nil || !cached {
		t.Fatalf("a refused bind touched the newer admission: publisher %v, flow cached %v", publisher, cached)
	}
}

// lockHookLocker runs one hook right before the next acquisition of the boiler publication lock, on
// the acquiring goroutine and outside every other lock: the point between a bind's first look at its
// admission and its install.
type lockHookLocker struct {
	sync.Locker
	before func()
}

func (l *lockHookLocker) Lock() {
	if before := l.before; before != nil {
		l.before = nil
		before()
	}
	l.Locker.Lock()
}

type lockHookedPublication struct {
	*vaillantSemanticPublication
	lock *lockHookLocker
}

func (p *lockHookedPublication) boilerPublishLock() sync.Locker { return p.lock }

// A suspension that lands after the bind checked its admission and before it installs wins: the bind
// is refused, no publisher is attached, no binding is stored and the retained flow value, its cache
// and the hub stay exactly as they were. A suspension after the install is an ordinary later one.
func TestAcquisitionBindBoilerThermalRefusesASuspensionBetweenTheCheckAndTheInstall(t *testing.T) {
	handle := recordingThermalHandle{source: "source:synthetic-boiler", epoch: "epoch:synthetic-boiler", generation: "1"}
	hub := &recordingThermalHub{}
	acquired := NewAcquisition(Config{}, Substrate{})
	poller := acquired.poller
	publication := publicationOwner(poller)
	lock := &lockHookLocker{Locker: publication.boilerPublishLock()}
	poller.publication = &lockHookedPublication{vaillantSemanticPublication: publication, lock: lock}
	acquired.Admit(0x31, 0x36)
	admission := acquired.admission

	celsius := 47.5
	observedAt := time.Date(2040, time.January, 1, 0, 0, 0, 0, time.UTC)
	poller.mu.Lock()
	poller.boiler = &vaillantBoilerSnapshot{FlowTemperatureC: &celsius}
	poller.boilerFlowCached = true
	poller.boilerFlowObservedAt = observedAt
	poller.mu.Unlock()

	suspended := 0
	lock.before = func() {
		suspended++
		acquired.Suspend()
	}
	err := acquired.BindBoilerThermal(0x31, 0x36, hub, handle, "")
	if err == nil {
		t.Fatal("bound an admission that was suspended before the install")
	}
	if suspended != 1 || admission.Err() == nil || acquired.admission != nil {
		t.Fatalf("suspension hook ran %d times, admission error %v, admission %v", suspended, admission.Err(), acquired.admission)
	}
	poller.mu.Lock()
	publisher, state, cached, at := poller.boilerThermal, poller.boiler, poller.boilerFlowCached, poller.boilerFlowObservedAt
	poller.mu.Unlock()
	if publisher != nil || acquired.boundThermal.Load() != nil {
		t.Fatalf("a refused bind left a publisher %v or a binding %v", publisher, acquired.boundThermal.Load())
	}
	if state == nil || state.FlowTemperatureC == nil || *state.FlowTemperatureC != celsius || !cached || !at.Equal(observedAt) {
		t.Fatalf("a refused bind changed the retained flow value: %+v cached %v at %v", state, cached, at)
	}
	if hub.snapshot != nil || hub.pending != nil || hub.sequence != 0 {
		t.Fatalf("a refused bind reached the hub: %+v", hub)
	}

	// With a live admission the same bind installs, and a later suspension ends it without a rejection.
	acquired.Admit(0x31, 0x36)
	if err := acquired.BindBoilerThermal(0x31, 0x36, hub, handle, ""); err != nil {
		t.Fatal(err)
	}
	installed := acquired.boundThermal.Load()
	if installed == nil || poller.boilerThermal == nil || poller.boilerThermal.suspended() {
		t.Fatal("the bind did not install a live publisher")
	}
	acquired.Suspend()
	if acquired.boundThermal.Load() != installed || !poller.boilerThermal.suspended() {
		t.Fatal("a suspension after the install did not end the publisher through its own check")
	}
}

// replaceThermalHub is a synthetic hub that counts the withdrawal and upsert batches it commits. It
// can refuse every transaction, or reject every withdrawal after the first one it committed.
type replaceThermalHub struct {
	recordingThermalHub
	refuse           bool
	rejectSecond     bool
	withdrawals, ups int
}

func (h *replaceThermalHub) Begin(handle BoilerThermalHandle, asset semreg.AssetID) (BoilerThermalTransaction, error) {
	if h.refuse {
		return nil, errors.New("hub refused the transaction")
	}
	tx, err := h.recordingThermalHub.Begin(handle, asset)
	return &replaceThermalTx{BoilerThermalTransaction: tx, hub: h}, err
}

type replaceThermalTx struct {
	BoilerThermalTransaction
	hub *replaceThermalHub
}

func (tx *replaceThermalTx) Apply(batch semreg.PublicationBatch, mono semreg.MonotonicPoint) error {
	withdrawing := len(batch.FactWithdrawals) > 0
	if withdrawing && tx.hub.rejectSecond && tx.hub.withdrawals >= 1 {
		return errors.New("hub rejected the withdrawal")
	}
	if err := tx.BoilerThermalTransaction.Apply(batch, mono); err != nil {
		return err
	}
	// A real hub reports a valid semantic revision for a snapshot that holds facts.
	tx.hub.pending.Revisions.Semantic = "1"
	if withdrawing {
		tx.hub.withdrawals++
	}
	tx.hub.ups += len(batch.FactUpserts)
	return nil
}

// unlockHookLocker runs one hook right after the next release of the boiler publication lock, on the
// releasing goroutine: the exact point where a readback that was waiting for the lock can run.
type unlockHookLocker struct {
	sync.Locker
	after func()
}

func (l *unlockHookLocker) Unlock() {
	l.Locker.Unlock()
	if after := l.after; after != nil {
		l.after = nil
		after()
	}
}

type hookedPublication struct {
	*vaillantSemanticPublication
	lock *unlockHookLocker
}

func (p *hookedPublication) boilerPublishLock() sync.Locker { return p.lock }

type replaceThermalFixture struct {
	t        *testing.T
	acquired *Acquisition
	poller   *vaillantSemanticPoller
	state    *retainedSemanticState
	hub      *replaceThermalHub
	lock     *unlockHookLocker
	source   byte
	tick     int64
}

func newReplaceThermalFixture(t *testing.T) *replaceThermalFixture {
	t.Helper()
	acquired := NewAcquisition(Config{}, Substrate{})
	poller := acquired.poller
	publication := publicationOwner(poller)
	f := &replaceThermalFixture{t: t, acquired: acquired, poller: poller, state: publication.state, hub: &replaceThermalHub{}, source: 0x31}
	f.lock = &unlockHookLocker{Locker: publication.boilerPublishLock()}
	poller.publication = &hookedPublication{vaillantSemanticPublication: publication, lock: f.lock}
	base := time.Date(2040, time.January, 1, 0, 0, 0, 0, time.UTC)
	poller.nowFn = func() time.Time { return base.Add(time.Duration(f.tick) * time.Second) }
	poller.mu.Lock()
	poller.boilerAddress = 0x08
	poller.mu.Unlock()
	return f
}

func replaceThermalQualification(t *testing.T, handle recordingThermalHandle, binding semreg.NativeBindingID, source byte) string {
	t.Helper()
	id := boilerThermalIdentity{
		Asset: "asset:synthetic-boiler", Source: handle.source, Epoch: handle.epoch, Generation: handle.generation,
		Binding: binding, Service: "service:synthetic-boiler", Product: "synthetic-boiler-family", Profile: "boiler.synthetic",
		Revision: "1", Codec: "DATA2c", ResponseForm: "operation_selector",
		Initiator: source, Target: 0x08, PB: 0xb5, SB: 9, Operation: 0x0d, Selector: [2]byte{0x18, 0},
	}
	basis := boilerThermalEvidence(&boilerThermalObservation{Identity: id, Request: []byte{0x0d, 0x18, 0}})
	encoded, err := json.Marshal(&boilerThermalBinding{Identity: id, Qualified: true, Basis: []semreg.EvidenceRef{basis}, Policy: semreg.FreshnessPolicy{
		PolicyID: "policy:synthetic-boiler", Version: "1.0.0", FreshForNS: "10000000000", RetainForNS: "20000000000", MaxWallUncertaintyNS: "0",
	}})
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// readback is a completed boiler flow read of the given raw value, followed by the publication that a
// bound readback triggers once its read lock is released.
func (f *replaceThermalFixture) readback(sixteenths uint16) {
	f.t.Helper()
	f.tick++
	request := protocol.Frame{FrameType: protocol.FrameTypeInitiatorTarget, Source: f.source, Target: 0x08, Primary: 0xb5, Secondary: 9, Data: []byte{0x0d, 0x18, 0}}
	f.poller.retainBoilerThermalRead(request, &protocol.Frame{Data: []byte{0x0d, 0x18, 0, byte(sixteenths), byte(sixteenths >> 8)}}, nil)
	f.poller.publishBoilerStatus(semanticSnapshotSourceLive)
}

// assertFlow checks that the hub holds exactly the one fact of binding, at the kelvin coefficient, and
// that the retained Celsius projection agrees with it. An empty binding means no fact and no projection.
func (f *replaceThermalFixture) assertFlow(binding, kelvin string, celsius float64) {
	f.t.Helper()
	snapshot, _ := f.hub.Snapshot("asset:synthetic-boiler")
	var got []string
	for _, envelope := range snapshot.Facts {
		for _, fact := range envelope.Candidates {
			got = append(got, string(fact.CandidateID)+"="+fact.Value.Quantity.Number.Coefficient)
		}
	}
	status := f.state.BoilerStatus()
	projected := status != nil && status.State.FlowTemperatureC != nil
	if binding == "" {
		if len(got) != 0 || projected {
			f.t.Fatalf("hub facts %v or projection %+v outlived the fact", got, status)
		}
		return
	}
	want := "candidate:boiler-flow:" + binding + "=" + kelvin
	if len(got) != 1 || got[0] != want || !projected || *status.State.FlowTemperatureC != celsius {
		f.t.Fatalf("hub facts = %v, projection = %+v, want [%s] and %g C", got, status, want, celsius)
	}
}

// A replacement of the boiler flow publisher is one locked operation: a competing readback that runs
// the moment the publication lock is released cannot republish the predecessor's fact, the hub sees
// exactly one withdrawal, and a hub that rejects a second withdrawal changes nothing. A refusal keeps
// the usable predecessor. Both entry points, a replacing bind and an admission, are exercised.
func TestAcquisitionReplacesTheBoilerFlowPublisherInOneOperation(t *testing.T) {
	first := recordingThermalHandle{source: "source:synthetic-boiler", epoch: "epoch:first", generation: "1"}
	second := recordingThermalHandle{source: "source:synthetic-boiler", epoch: "epoch:second", generation: "2"}
	for _, entry := range []struct {
		name    string
		source  byte
		replace func(*replaceThermalFixture) error
	}{
		{"replacing bind", 0x31, func(f *replaceThermalFixture) error {
			return f.acquired.BindBoilerThermal(0x31, 0x36, f.hub, second, replaceThermalQualification(f.t, second, "binding:second", 0x31))
		}},
		{"admission", 0x33, func(f *replaceThermalFixture) error { return f.acquired.AdmitChecked(0x33, 0x36, true) }},
	} {
		t.Run(entry.name, func(t *testing.T) {
			f := newReplaceThermalFixture(t)
			if err := f.acquired.AdmitChecked(0x31, 0x36, true); err != nil {
				t.Fatal(err)
			}
			if err := f.acquired.BindBoilerThermal(0x31, 0x36, f.hub, first, replaceThermalQualification(t, first, "binding:first", 0x31)); err != nil {
				t.Fatal(err)
			}
			f.readback(800)
			f.assertFlow("binding:first", "32315", 50)
			publisher, admission := f.poller.boilerThermal, f.acquired.admission

			// A hub that refuses the withdrawal leaves the usable predecessor exactly as it was.
			f.hub.refuse = true
			if err := entry.replace(f); err == nil {
				t.Fatal("replacement succeeded although the hub refused the withdrawal")
			}
			if f.poller.boilerThermal != publisher || f.acquired.admission != admission || admission.Err() != nil ||
				publisher.binding == nil || publisher.good == nil || publisher.published == nil || publisher.hub != f.hub {
				t.Fatalf("a refused replacement changed the predecessor: %+v", publisher)
			}
			if current, err := publisher.handle(); err != nil || current != first {
				t.Fatalf("a refused replacement changed the callbacks: %v, %v", current, err)
			}
			assertAcquisitionAddresses(t, f.poller, 0x31, 0x36)
			f.assertFlow("binding:first", "32315", 50)
			f.hub.refuse = false
			f.readback(832)
			f.assertFlow("binding:first", "32515", 52)

			// The retry succeeds while a readback runs at the first release of the publication lock,
			// and the hub rejects any second withdrawal: the single locked withdrawal is all it sees.
			f.hub.rejectSecond, f.hub.withdrawals, f.hub.ups = true, 0, 0
			fired := false
			f.lock.after = func() { fired = true; f.readback(848) }
			if err := entry.replace(f); err != nil {
				t.Fatalf("retried replacement = %v", err)
			}
			if !fired {
				t.Fatal("the competing readback never ran")
			}
			if f.hub.withdrawals != 1 || f.hub.ups != 0 {
				t.Fatalf("hub saw %d withdrawals and %d upserts, want exactly one withdrawal and no republication", f.hub.withdrawals, f.hub.ups)
			}
			f.assertFlow("", "", 0)
			f.source = entry.source
			if successor := f.poller.boilerThermal; successor != nil && (successor.good != nil || successor.attempt != nil || successor.published != nil ||
				successor.binding != nil && successor.binding.Identity.Binding != "binding:second") {
				t.Fatalf("the successor inherited predecessor data: %+v", successor)
			}

			// The successor publishes its own fact only, and the predecessor's never reappears.
			if entry.source != 0x31 {
				assertAcquisitionAddresses(t, f.poller, 0x33, 0x36)
				if err := f.acquired.BindBoilerThermal(0x33, 0x36, f.hub, second, replaceThermalQualification(t, second, "binding:second", 0x33)); err != nil {
					t.Fatal(err)
				}
			}
			f.readback(864)
			f.assertFlow("binding:second", "32715", 54)
		})
	}
}

// stageThermalHub blocks the host at one stage of a publication until the test releases it, and counts
// the upserts that reached the host's Commit.
type stageThermalHub struct {
	*replaceThermalHub
	stage            string
	entered, release chan struct{}
	commitErr        error
	applyErr         error
	commits, aborts  int
}

func (h *stageThermalHub) reach(stage string) {
	if h.stage == stage {
		h.entered <- struct{}{}
		<-h.release
	}
}

func (h *stageThermalHub) ReadAdmitted(asset semreg.AssetID) bool {
	h.reach("read")
	return h.replaceThermalHub.ReadAdmitted(asset)
}

func (h *stageThermalHub) Snapshot(asset semreg.AssetID) (semreg.Snapshot, error) {
	h.reach("snapshot")
	return h.replaceThermalHub.Snapshot(asset)
}

func (h *stageThermalHub) Begin(handle BoilerThermalHandle, asset semreg.AssetID) (BoilerThermalTransaction, error) {
	h.reach("begin")
	tx, err := h.replaceThermalHub.Begin(handle, asset)
	return &stageThermalTx{BoilerThermalTransaction: tx, hub: h}, err
}

type stageThermalTx struct {
	BoilerThermalTransaction
	hub    *stageThermalHub
	upsert bool
}

func (tx *stageThermalTx) Apply(batch semreg.PublicationBatch, mono semreg.MonotonicPoint) error {
	tx.hub.reach("apply")
	if tx.hub.applyErr != nil {
		return tx.hub.applyErr
	}
	tx.upsert = len(batch.FactUpserts) > 0
	return tx.BoilerThermalTransaction.Apply(batch, mono)
}

func (tx *stageThermalTx) Commit() error {
	tx.hub.reach("commit")
	err := tx.BoilerThermalTransaction.Commit()
	if tx.upsert {
		tx.hub.commits++
	}
	return errors.Join(err, tx.hub.commitErr)
}

func (tx *stageThermalTx) Abort() {
	tx.hub.aborts++
	tx.BoilerThermalTransaction.Abort()
}

// A fence that lands while a fresh reading waits in the host, at any stage before the host's Commit,
// commits no upsert, exposes no Celsius value and abort the open transaction; the previously published
// fact stays known and is withdrawn by the cleanup of exactly the generation the fence canceled. A
// Commit that was entered cannot be recalled: whatever it returns, the candidate stays known for the
// cleanup and no scalar is exposed. The readback and snapshot callbacks are checked again afterwards.
func TestAcquisitionBoilerFlowUpsertsStopAtAFenceBeforeTheHostCommits(t *testing.T) {
	first := recordingThermalHandle{source: "source:synthetic-boiler", epoch: "epoch:first", generation: "1"}
	for _, c := range []struct {
		stage      string
		previous   bool
		commitErr  error
		wantCommit int
	}{
		{"begin", false, nil, 0}, {"begin", true, nil, 1}, {"apply", false, nil, 0}, {"apply", true, nil, 1},
		{"commit", false, nil, 1}, {"commit", true, errors.New("ambiguous commit"), 2},
		{"read", false, nil, 1}, {"snapshot", false, nil, 1},
	} {
		name := c.stage
		if c.previous {
			name += "/previous"
		}
		t.Run(name, func(t *testing.T) {
			f := newReplaceThermalFixture(t)
			staged := &stageThermalHub{replaceThermalHub: f.hub, entered: make(chan struct{}, 1), release: make(chan struct{})}
			if err := f.acquired.AdmitChecked(0x31, 0x36, true); err != nil {
				t.Fatal(err)
			}
			if err := f.acquired.BindBoilerThermal(0x31, 0x36, staged, first, replaceThermalQualification(t, first, "binding:first", 0x31)); err != nil {
				t.Fatal(err)
			}
			if c.previous {
				f.readback(800)
				f.assertFlow("binding:first", "32315", 50)
			}
			generation := f.acquired.BoilerThermalAdmission()
			staged.stage, staged.commitErr = c.stage, c.commitErr
			published := make(chan struct{})
			go func() { f.readback(816); close(published) }()
			<-staged.entered
			fenced := make(chan context.Context, 1)
			go func() { fenced <- f.acquired.SuspendForFence() }()
			select {
			case got := <-fenced:
				if got != generation || generation.Err() == nil {
					t.Fatalf("the fence canceled %v, want the generation of the binding", got)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("the fence waited for the host")
			}
			close(staged.release)
			<-published
			if staged.commits != c.wantCommit {
				t.Fatalf("host committed %d upserts, want %d", staged.commits, c.wantCommit)
			}
			publisher := f.poller.boilerThermal
			if status := f.state.BoilerStatus(); status != nil && status.State.FlowTemperatureC != nil {
				t.Fatalf("an ended Celsius value %g is presented", *status.State.FlowTemperatureC)
			}
			if c.wantCommit != 0 && publisher.published == nil || c.wantCommit == 0 && publisher.published != nil {
				t.Fatalf("published candidate known = %v with %d commits", publisher.published != nil, staged.commits)
			}
			if c.stage != "commit" && c.stage != "read" && c.stage != "snapshot" && staged.aborts == 0 {
				t.Fatal("the uncommitted transaction was not aborted")
			}
			staged.commitErr = nil
			applied, err := f.acquired.WithdrawBoundBoilerThermal(generation)
			if c.wantCommit != 0 && (!applied || err != nil) {
				t.Fatalf("cleanup of the fenced generation = %v, %v", applied, err)
			}
			f.assertFlow("", "", 0)
		})
	}
}

// The fence returns the exact generation it canceled, captured with the suspension, and an already ended
// binding only while no admission is active; it never names an admission bound afterwards.
func TestAcquisitionSuspendForFenceReturnsTheCanceledGeneration(t *testing.T) {
	acquired := NewAcquisition(Config{}, Substrate{})
	if got := acquired.SuspendForFence(); got != nil {
		t.Fatalf("fence without any admission returned %v", got)
	}
	acquired.Admit(0x31, 0x36)
	active := acquired.admission
	if got := acquired.SuspendForFence(); got != active || active.Err() == nil || acquired.admission != nil {
		t.Fatalf("fence returned %v, canceled %v", got, active.Err())
	}
	acquired.Admit(0x33, 0x36)
	if next := acquired.admission; next == active || next.Err() != nil {
		t.Fatal("a later admission was identified by an earlier fence")
	}
}
