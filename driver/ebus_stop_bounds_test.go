package driver

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestStopBoundsDrainAndCloseProof(t *testing.T) {
	t.Run("stalled drain and close", func(t *testing.T) {
		closeEntered, closeRelease := make(chan struct{}), make(chan struct{})
		releaseClose := sync.OnceFunc(func() { close(closeRelease) })
		built, _ := startStopBoundsFixture(t, func() error {
			close(closeEntered)
			<-closeRelease
			return nil
		})
		releaseBus := holdStopBoundsBus(t, built.substrate.Bus)
		defer func() {
			releaseBus()
			releaseClose()
			waitStartupSignal(t, built.run.joined, "shutdown completion")
		}()

		start := time.Now()
		stop := stopInBackground(built)
		waitStartupSignal(t, closeEntered, "transport close after drain timeout")
		if elapsed := time.Since(start); elapsed < 1900*time.Millisecond {
			t.Fatalf("close began before the drain bound: %s", elapsed)
		}
		report := receiveStopReport(t, stop)
		if elapsed := time.Since(start); elapsed < 3900*time.Millisecond || elapsed > 6*time.Second {
			t.Fatalf("Stop took %s, want about four seconds", elapsed)
		}
		if report.Confirmed || !errors.Is(report.Err, context.DeadlineExceeded) ||
			!strings.Contains(report.Err.Error(), "work did not drain") ||
			!strings.Contains(report.Err.Error(), "transport close was not proven") {
			t.Fatalf("Stop after both deadlines = %+v", report)
		}
	})

	t.Run("closing transport and independent callers", func(t *testing.T) {
		var closes atomic.Int32
		built, _ := startStopBoundsFixture(t, func() error { closes.Add(1); return nil })
		releaseBus := holdStopBoundsBus(t, built.substrate.Bus)
		defer releaseBus()

		stop := stopInBackground(built)
		waitStartupSignal(t, built.runCtx.Done(), "instance cancellation")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if report := built.Stop(ctx); report.Confirmed || !errors.Is(report.Err, context.Canceled) {
			t.Fatalf("cancelled caller returned %+v", report)
		}
		select {
		case report := <-stop:
			t.Fatalf("Stop returned with the bus still blocked: %+v", report)
		default:
		}
		if closes.Load() != 0 {
			t.Fatal("close began while the bus was still draining")
		}
		releaseBus()
		if report := receiveStopReport(t, stop); !report.Confirmed || report.Err != nil {
			t.Fatalf("Stop after release = %+v", report)
		}
		if !scanSignalClosed(built.substrate.Bus.Done()) || !scanSignalClosed(built.run.joined) {
			t.Fatal("Stop confirmed before the instance and bus joined")
		}
		if report := built.Stop(context.Background()); !report.Confirmed || report.Err != nil || closes.Load() != 1 {
			t.Fatalf("repeat Stop = %+v, close calls = %d", report, closes.Load())
		}
	})
}

func TestRebuildStartsOnlyAfterTheOldInstanceStopped(t *testing.T) {
	built, plan := startStopBoundsFixture(t, nil)
	releaseBus := holdStopBoundsBus(t, built.substrate.Bus)
	defer releaseBus()
	stop := stopInBackground(built)
	waitStartupSignal(t, built.runCtx.Done(), "old instance cancellation")
	report := receiveStopReport(t, stop)
	if report.Confirmed || !errors.Is(report.Err, context.DeadlineExceeded) {
		t.Fatalf("Stop with outstanding bus work = %+v", report)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if replacement, err := built.factory.Construct(ctx, plan); replacement != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Construct during old bus work = %v, %v", replacement, err)
	}
	if current, err := built.factory.admissionInstance(built.key); err != nil || current != built {
		t.Fatalf("factory replaced the draining instance: %p, %v", current, err)
	}
	releaseBus()
	ctx, cancelJoined := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelJoined()
	replacement, err := built.factory.Construct(ctx, plan)
	if err != nil || replacement == built || !scanSignalClosed(built.substrate.Bus.Done()) {
		t.Fatalf("Construct after old bus exited = %v, %v", replacement, err)
	}
}

func TestFenceWithdrawalFencesProxyBeforeStateChange(t *testing.T) {
	var built *instance
	proxyReady := true
	fences := 0
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{FenceTransport: func() {
			proxyReady = false
			fences++
			if !stopBoundsAdmissionActive(built) {
				t.Error("owner was suspended before proxy fencing")
			}
			if !built.acquired.History().IsOwned() {
				t.Error("B503 ownership was dropped before proxy fencing")
			}
		}}, nil
	})
	built = constructHeld(t, factory, planInstance(t, factory, "proxy", 0x31, time.Hour))
	awaitFactoryAdmission(t, built)
	startSteppedPassFixture(t, built, newIndexedSession(built.key))
	admitFactoryInstance(t, built, 0x31, 0x15)
	releaseB503TestFence(t, built)
	if _, err := built.acquired.History().Enable(context.Background()); err != nil {
		t.Fatal(err)
	}
	built.FenceWithdrawal()
	admitted := stopBoundsAdmissionActive(built)
	if proxyReady || fences != 1 || admitted {
		t.Fatalf("after withdrawal: proxy ready %v, fences %d, admitted %v", proxyReady, fences, admitted)
	}
	if built.acquired.History().IsOwned() {
		t.Fatal("B503 owner remained active after withdrawal")
	}
}

func TestStopEndsPassiveReads(t *testing.T) {
	stream := &stopBoundsPassiveStream{
		passiveFixtureStream: newPassiveFixtureStream(),
		entered:              make(chan struct{}),
		returned:             make(chan struct{}),
	}
	defer func() { _ = stream.Close() }()
	f := constructPassiveFixture(t, passiveStateOptions, passiveFixtureTransport, stream)
	f.built.HoldPolling()
	f.built.listenWarmup = testListenWarmup
	startSteppedPassFixture(t, f.built, f.session)
	waitStartupSignal(t, stream.entered, "passive read")
	f.stop(t)
	if !scanSignalClosed(stream.returned) || stream.closes.Load() != 1 {
		t.Fatalf("Stop left a passive read active, close calls %d", stream.closes.Load())
	}
	if scanSignalClosed(f.built.substrate.Bus.Done()) || f.built.busDone != nil {
		t.Fatal("Stop joined a bus the instance did not run")
	}
	assertPassiveWorkersStopped(t)
}

type stopBoundsPassiveStream struct {
	*passiveFixtureStream
	entered, returned chan struct{}
	first             sync.Once
}

func (s *stopBoundsPassiveStream) ReadEvent() (transport.StreamEvent, error) {
	first := false
	s.first.Do(func() { first = true; close(s.entered) })
	event, err := s.passiveFixtureStream.ReadEvent()
	if first {
		close(s.returned)
	}
	return event, err
}

func TestRebuildRetainsStartRegistrationsByKey(t *testing.T) {
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{}, nil
	})
	manualPlan := planInstance(t, factory, "manual", 0x31, time.Hour)
	autoPlan := planInstance(t, factory, "automatic", 0x33, time.Hour)
	unregisteredPlan := planInstance(t, factory, "unregistered", 0x35, time.Hour)
	manual, auto := constructStopTestInstance(t, factory, manualPlan), constructStopTestInstance(t, factory, autoPlan)
	awaitFactoryAdmission(t, manual)
	manual.HoldPolling()
	auto.HoldPolling()
	sink := &steppedHostSink{}
	if err := factory.AttachHostSink(manual.key, sink); err != nil {
		t.Fatal(err)
	}
	var attempts recordedAttempts
	if err := factory.AttachAttemptObserver(manual.key, &attempts); err != nil {
		t.Fatal(err)
	}
	transitions, notices := observeAdmissionFlow(t, auto)
	if err := factory.AttachStartupSourceHint(auto.key, func() (byte, bool) { return 0x77, true }); err != nil {
		t.Fatal(err)
	}

	for generation := 1; generation <= 2; generation++ {
		if generation == 2 {
			manual = constructStopTestInstance(t, factory, manualPlan)
			auto = constructStopTestInstance(t, factory, autoPlan)
		}
		if !manual.awaitAdmission || auto.awaitAdmission || !manual.stepped.enabled || !auto.stepped.enabled {
			t.Fatalf("wrong start options at generation %d", generation)
		}
		control := constructStopTestInstance(t, factory, unregisteredPlan)
		if control.awaitAdmission || control.stepped.enabled {
			t.Fatal("start options leaked to an unregistered key")
		}
		startSteppedPassFixture(t, manual, newIndexedSession(manual.key))
		startSteppedPassFixture(t, auto, newIndexedSession(auto.key))
		if stopBoundsAdmissionActive(manual) {
			t.Fatal("manual generation started with automatic or retained admission")
		}
		admitFactoryInstance(t, manual, 0x10, 0x15)
		if len(sink.calls) != generation || sink.calls[generation-1].name != "SetAdapterHardwareInfo" {
			t.Fatalf("manual sink after generation %d: %v", generation, sink.calls)
		}
		if manual.sourceHooks.hint != nil || auto.sourceHooks.hint == nil {
			t.Fatal("startup hint was lost or assigned to the wrong key")
		}
		if source, ok := auto.sourceHooks.hint(); source != 0x77 || !ok {
			t.Fatalf("startup hint = %x, %v", source, ok)
		}
		method := string(StartupSourceExplicitValidateOnly)
		receiveAdmissionEvent(t, transitions, admissionTransition{"active", 0x33, 0, method})
		receiveAdmissionEvent(t, notices, admissionNotice{0x33, 0, method})
		assertSubstrateStop(t, manual)
		assertSubstrateStop(t, auto)
	}
	attempts.require(t, recordedAttempt{kind: "started", generation: 1}, recordedAttempt{kind: "started", generation: 2})
}

func startStopBoundsFixture(t *testing.T, closeGate func() error) (*instance, semdriver.InstancePlan) {
	t.Helper()
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		raw := newSimulatedTransport()
		return owner.Substrate{
			Bus: protocol.NewBus(raw, protocol.BusConfig{}, 0), Transport: raw,
			Observability: engine.NewBusObservabilityStore(engine.DefaultConfig()),
			CloseTransport: func() error {
				if closeGate != nil {
					return errors.Join(closeGate(), raw.Close())
				}
				return raw.Close()
			},
		}, nil
	})
	plan := planInstance(t, factory, "drain", 0x31, time.Hour)
	built := constructHeld(t, factory, plan)
	awaitFactoryAdmission(t, built)
	if err := built.Start(context.Background(), newIndexedSession(built.key)); err != nil {
		t.Fatal(err)
	}
	return built, plan
}

func constructStopTestInstance(t *testing.T, factory *Factory, plan semdriver.InstancePlan) *instance {
	t.Helper()
	built, err := factory.Construct(context.Background(), plan)
	if err != nil {
		t.Fatal(err)
	}
	return built.(*instance)
}

func stopBoundsAdmissionActive(built *instance) bool {
	admission, cancel := built.acquired.AdmissionContext(context.Background())
	if admission == nil {
		return false
	}
	defer cancel()
	return admission.Err() == nil
}

func holdStopBoundsBus(t *testing.T, bus *protocol.Bus) func() {
	t.Helper()
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)
	go func() {
		_ = bus.RawTransportOp(context.Background(), func(transport.RawTransport) error {
			close(entered)
			<-release
			return nil
		})
	}()
	waitStartupSignal(t, entered, "owned bus operation")
	return unblock
}

func stopInBackground(built *instance) <-chan semdriver.CloseReport {
	out := make(chan semdriver.CloseReport, 1)
	go func() { out <- built.Stop(context.Background()) }()
	return out
}

func receiveStopReport(t *testing.T, stopped <-chan semdriver.CloseReport) semdriver.CloseReport {
	t.Helper()
	select {
	case report := <-stopped:
		return report
	case <-time.After(6 * time.Second):
		t.Fatal("Stop exceeded its shutdown bounds")
		return semdriver.CloseReport{}
	}
}

// The expiry of the write deadline is outstanding at the close step's timeout snapshot and finishes before the
// stop observes the close step again. The barrier releases the expiry between the two observations and waits
// for the close step to end, so the interleaving is exact. The report stays the one the snapshot decided: it
// names the expiry, is never a confirmation, and no confirmed report precedes the join.
func TestStopKeepsTheExpiryOfTheTimeoutSnapshotWhenTheCloseStepEndsLater(t *testing.T) {
	fixture, releaseDeadline := holdENHFenceDeadline(t)
	observedEnd := make(chan bool, 1)
	fixture.built.afterCloseOutcome = func(closed <-chan struct{}) {
		releaseDeadline()
		select {
		case <-closed:
			observedEnd <- true
		case <-time.After(5 * time.Second):
			observedEnd <- false
		}
	}

	report := receiveStopReport(t, stopInBackground(fixture.built))
	if !<-observedEnd {
		t.Fatal("the close step did not end between the snapshot and its second observation")
	}
	if report.Confirmed || report.Err == nil ||
		!errors.Is(report.Err, context.DeadlineExceeded) ||
		!strings.Contains(report.Err.Error(), "write deadline expiry") ||
		strings.Contains(report.Err.Error(), "transport close was not proven") {
		t.Fatalf("Stop with the expiry finishing after the snapshot = %+v", report)
	}
	waitStartupSignal(t, fixture.built.run.joined, "predecessor join")
	fixture.requireRetired(t)
}

// The close step times out, and the held write deadline call returns before the stop samples the shutdown, so
// the Close and the expiry have both finished at the sample. The barrier releases the held call between the
// timeout and the sample and waits for the shutdown to complete. The missed deadline stays in the report: it is
// unconfirmed, early (before the run joined), carries the deadline cause and the proof timeout, and claims
// neither operation is still running.
func TestStopKeepsTheMissedCloseDeadlineWhenTheOutcomeIsAlreadyComplete(t *testing.T) {
	fixture, releaseDeadline := holdENHFenceDeadline(t)
	// The Close already returned before the stop began; only the expiry runs past the deadline. The diagnostic
	// attributes the missed deadline to the combined proof and does not say that both finished late.
	waitStartupSignal(t, fixture.built.enh.closed, "close of the connection before the stop")
	bothDone := make(chan bool, 1)
	fixture.built.beforeCloseOutcome = func() {
		releaseDeadline()
		select {
		case <-fixture.built.enh.done:
			bothDone <- true
		case <-time.After(5 * time.Second):
			bothDone <- false
		}
	}

	report := receiveStopReport(t, stopInBackground(fixture.built))
	if !<-bothDone {
		t.Fatal("the shutdown did not complete between the timeout and the sample")
	}
	if report.Confirmed || report.Err == nil ||
		!errors.Is(report.Err, context.DeadlineExceeded) ||
		!strings.Contains(report.Err.Error(), "close proof missed its deadline") ||
		!strings.Contains(report.Err.Error(), "had both finished when it was observed") ||
		strings.Contains(report.Err.Error(), "finished after it") ||
		strings.Contains(report.Err.Error(), "did not finish") ||
		strings.Contains(report.Err.Error(), "transport close was not proven") {
		t.Fatalf("Stop with both operations done before the sample = %+v", report)
	}
	waitStartupSignal(t, fixture.built.run.joined, "predecessor join")
	fixture.requireRetired(t)
}

// The close step times out and the failing Close returns between the timeout snapshot and the stop's second
// observation. The barrier releases the stalled Close and waits for the close step to end, so the second
// observation sees the ended step. Both Stop reports, the one of the stop and a repeat after the join, keep
// the timeout and carry the concrete Close error; neither is a confirmation.
func TestStopKeepsTheCloseErrorWhenTheCloseStepEndsAfterTheTimeoutSnapshot(t *testing.T) {
	closeEntered, closeRelease := make(chan struct{}), make(chan struct{})
	releaseClose := sync.OnceFunc(func() { close(closeRelease) })
	closeErr := errors.New("stalled close failed")
	built, _ := startStopBoundsFixture(t, func() error {
		close(closeEntered)
		<-closeRelease
		return closeErr
	})
	t.Cleanup(releaseClose)
	observedEnd := make(chan bool, 1)
	built.afterCloseOutcome = func(closed <-chan struct{}) {
		releaseClose()
		select {
		case <-closed:
			observedEnd <- true
		case <-time.After(5 * time.Second):
			observedEnd <- false
		}
	}
	stop := stopInBackground(built)
	waitStartupSignal(t, closeEntered, "stalled transport close")
	report := receiveStopReport(t, stop)
	if !<-observedEnd {
		t.Fatal("the close step did not end between the snapshot and its second observation")
	}
	waitStartupSignal(t, built.run.joined, "predecessor join")
	repeat := built.Stop(context.Background())
	for name, got := range map[string]semdriver.CloseReport{"first": report, "repeat": repeat} {
		if got.Confirmed || !errors.Is(got.Err, closeErr) || !errors.Is(got.Err, context.DeadlineExceeded) ||
			!strings.Contains(got.Err.Error(), "transport close was not proven") {
			t.Fatalf("%s Stop with a failing close that ended after the snapshot = %+v", name, got)
		}
	}
}

// The close step times out while the transport's Close is held and the write deadline expiry is held too. The
// failing Close returns after the timeout snapshot, but the combined completion stays open because the expiry
// is still held, so only the Close outcome the shutdown published can carry its error. The barrier releases the
// Close and waits for the shutdown's own Close completion, and keeps the expiry held until the first report
// exists. The first Stop and a repeat after the join both carry the concrete Close error and the deadline.
func TestStopKeepsTheCloseErrorWhenOnlyTheExpiryKeepsTheCloseStepOpen(t *testing.T) {
	closeErr := errors.New("close failed after the snapshot")
	release := make(chan struct{})
	releaseClose := sync.OnceFunc(func() { close(release) })
	fixture, releaseDeadline := holdENHFenceDeadlineWith(t, func(c *countingENHConn) {
		c.closeErr, c.gate = closeErr, release
	})
	t.Cleanup(releaseClose)
	observed := make(chan bool, 1)
	fixture.built.afterCloseOutcome = func(closed <-chan struct{}) {
		releaseClose()
		select {
		case <-fixture.built.enh.closed:
			select {
			case <-closed:
				observed <- false
			default:
				observed <- true
			}
		case <-time.After(5 * time.Second):
			observed <- false
		}
	}

	report := receiveStopReport(t, stopInBackground(fixture.built))
	if !<-observed {
		t.Fatal("the Close did not return, with the expiry held, between the snapshot and the final observation")
	}
	releaseDeadline()
	waitStartupSignal(t, fixture.built.run.joined, "predecessor join")
	repeat := fixture.built.Stop(context.Background())
	for name, got := range map[string]semdriver.CloseReport{"first": report, "repeat": repeat} {
		if got.Confirmed || !errors.Is(got.Err, closeErr) || !errors.Is(got.Err, context.DeadlineExceeded) {
			t.Fatalf("%s Stop with a Close that failed after the snapshot, expiry held = %+v", name, got)
		}
	}
}

// closeStepError carries a Close that returned after the snapshot beside the timeout, once.
func TestCloseStepErrorCarriesALateCloseOutcome(t *testing.T) {
	late := errors.New("late close failed")
	got := closeStepError(context.DeadlineExceeded, nil, nil, false, nil, late)
	if !errors.Is(got, context.DeadlineExceeded) || !errors.Is(got, late) {
		t.Fatalf("late close outcome = %v", got)
	}
	if got := closeStepError(context.DeadlineExceeded, nil, nil, false, nil, nil); !errors.Is(got, context.DeadlineExceeded) {
		t.Fatalf("no late outcome = %v", got)
	}
}

// closeTimeoutOutcome never drops the deadline cause and carries the concrete Close error when one returned.
func TestCloseTimeoutOutcomeKeepsTheDeadline(t *testing.T) {
	deadline := context.DeadlineExceeded
	closeErr := errors.New("close failed")
	if wait, pub, expiry := closeTimeoutOutcome(deadline, false, nil, false); !errors.Is(wait, deadline) || pub != nil || expiry != nil {
		t.Fatalf("close still running = %v, %v, %v", wait, pub, expiry)
	}
	wait, pub, expiry := closeTimeoutOutcome(deadline, true, closeErr, true)
	if wait != nil || !errors.Is(pub, closeErr) || !errors.Is(expiry, deadline) || !strings.Contains(expiry.Error(), "write deadline expiry") {
		t.Fatalf("expiry running = %v, %v, %v", wait, pub, expiry)
	}
	wait, pub, expiry = closeTimeoutOutcome(deadline, true, closeErr, false)
	if wait != nil || !errors.Is(pub, closeErr) || !errors.Is(expiry, deadline) || strings.Contains(expiry.Error(), "did not finish") {
		t.Fatalf("both done = %v, %v, %v", wait, pub, expiry)
	}
	report := closeStepError(wait, pub, expiry, true, closeErr, nil)
	if !errors.Is(report, deadline) || !errors.Is(report, closeErr) {
		t.Fatalf("report with both done = %v", report)
	}
}

// The close step times out and the stalled close then returns on its own, independent of anything Stop does:
// the barrier releases it between the timeout snapshot and the composition of the report, waits until the
// transport close returned and gives its goroutine time to store the result, and never receives from the
// close step's channel itself. The barrier runs after the step's observation found it still running, so the
// report may read the result only after a receive that has not happened: under the race detector this fails
// if the result is read as an argument before such a receive.
func TestStopReadsTheCloseResultOnlyAfterTheCloseStepEnded(t *testing.T) {
	closeEntered, closeRelease, gateReturned := make(chan struct{}), make(chan struct{}), make(chan struct{})
	releaseClose := sync.OnceFunc(func() { close(closeRelease) })
	built, _ := startStopBoundsFixture(t, func() error {
		close(closeEntered)
		<-closeRelease
		close(gateReturned)
		return errors.New("stalled close failed")
	})
	t.Cleanup(releaseClose)
	built.afterCloseObservation = func() {
		releaseClose()
		select {
		case <-gateReturned:
		case <-time.After(5 * time.Second):
		}
		time.Sleep(100 * time.Millisecond)
	}
	stop := stopInBackground(built)
	waitStartupSignal(t, closeEntered, "stalled transport close")
	report := receiveStopReport(t, stop)
	waitStartupSignal(t, gateReturned, "release of the stalled close")
	if report.Confirmed || report.Err == nil ||
		!errors.Is(report.Err, context.DeadlineExceeded) ||
		!strings.Contains(report.Err.Error(), "transport close was not proven") {
		t.Fatalf("Stop with a close that returned after the timeout = %+v", report)
	}
	waitStartupSignal(t, built.run.joined, "shutdown completion")
}

// closeStepError decides the close part of the report from one observation with explicit outcomes.
func TestCloseStepErrorOutcomes(t *testing.T) {
	closeErr := errors.New("close failed")
	expiry := errors.New("expiry outstanding")
	notProven := errors.New("not proven")
	for _, tc := range []struct {
		name              string
		wait, pub, expiry error
		ended             bool
		closeErr          error
		want              []error
	}{
		{name: "expiry outstanding, step ended later", expiry: expiry, ended: true, want: []error{expiry}},
		{name: "expiry and close error, step ended later", pub: closeErr, expiry: expiry, ended: true, closeErr: closeErr, want: []error{closeErr, expiry}},
		{name: "expiry and close error, step running", pub: closeErr, expiry: expiry, want: []error{closeErr, expiry}},
		{name: "close not proven", wait: notProven, want: []error{notProven}},
		{name: "step ended clean", ended: true},
		{name: "step ended with close error", ended: true, closeErr: closeErr, want: []error{closeErr}},
		{name: "close returned, step not yet ended", pub: closeErr, want: []error{closeErr}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := closeStepError(tc.wait, tc.pub, tc.expiry, tc.ended, tc.closeErr, nil)
			if len(tc.want) == 0 {
				if got != nil {
					t.Fatalf("got %v, want nil", got)
				}
				return
			}
			for _, want := range tc.want {
				if !errors.Is(got, want) {
					t.Fatalf("got %v, want it to carry %v", got, want)
				}
			}
			if tc.wait == nil && tc.expiry != nil && strings.Contains(got.Error(), "not proven") {
				t.Fatalf("outstanding expiry reported as an unproven close: %v", got)
			}
		})
	}
}
