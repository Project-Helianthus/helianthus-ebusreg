package owner

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/input"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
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
