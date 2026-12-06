package owner

import (
	"context"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/input"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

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
