package driver

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
)

// A Commit that was entered and failed with an error the owner cannot judge may have landed while the
// admission is still live. The refresh finishes, no Celsius value is presented, and the candidate stays
// known: Stop confirms only when the fact is gone, a refused withdrawal is reported and kept for the
// explicit retry, and the fence cleanup withdraws it as well.
func TestOwnedBoilerFlowAmbiguousCommitWhileLiveIsWithdrawnAtStopAndFence(t *testing.T) {
	setup := func(t *testing.T, key string) (*ownedFlowStoppedFixtureLive, *ownedFlowHost) {
		factory := newOwnedFlowFactory(t)
		run := factory.construct(key)
		if err := run.built.Start(context.Background(), newIndexedSession(run.built.key)); err != nil {
			t.Fatal(err)
		}
		// The test judges its own stop; the cleanup only releases the instance.
		t.Cleanup(func() { run.built.Stop(context.Background()) })
		receiveAdmissionEvent(t, run.notices, admissionNotice{0x31, 0, "explicit_validate_only"})
		receiveAdmissionEvent(t, run.transitions, admissionTransition{"active", 0x31, 0, "explicit_validate_only"})
		built, wire := run.built, factory.wire(0)
		handle := ownedFlowHandle("epoch:first", "1")
		host := newOwnedFlowHost(handle)
		assertSteppedRefresh(t, built.RunRefreshStep, "discovery")
		wire.drainRequests()
		flow := openOwnedFlow(t, run)
		wire.replyMode.Store(2)
		if err := host.bind(flow, 0x31, 0, handle, lentFlowQualification(handle, "binding:first", 0x31)); err != nil {
			t.Fatal(err)
		}
		// The commit lands in the hub and then reports an error; it is not held.
		gate := &ownedFlowGate{entered: make(chan struct{}, 16), release: make(chan struct{})}
		gate.open()
		host.stage, host.commitErr, host.stageGate = "commit", errors.New("ambiguous commit"), gate
		admission := built.acquired.BoilerThermalAdmission()
		assertSteppedRefresh(t, built.RunRefreshStep, "boiler_fast")
		if admission == nil || admission.Err() != nil {
			t.Fatal("the admission ended; the refresh must finish while it is live")
		}
		if len(host.hub.batches) != 1 || len(host.hub.state.Facts) != 1 {
			t.Fatalf("the ambiguous commit did not land: %+v", host.hub.batches)
		}
		if status := built.acquired.RetainedView().BoilerStatus(); status != nil && status.State.FlowTemperatureC != nil {
			t.Fatalf("a Celsius value %g is presented after a commit error", *status.State.FlowTemperatureC)
		}
		host.stage, host.commitErr, host.stageGate = "", nil, nil
		return &ownedFlowStoppedFixtureLive{factory: factory, run: run, flow: flow, handle: handle, live: built.ownedFlow.hub.Load()}, host
	}

	t.Run("stop confirms only when the fact is gone", func(t *testing.T) {
		x, host := setup(t, "ambiguous-live-stop")
		built := x.run.built
		host.hub.beginErr = errors.New("hub rejected the withdrawal")
		if report := built.Stop(context.Background()); report.Confirmed || !errors.Is(report.Err, host.hub.beginErr) {
			t.Fatalf("Stop = %+v, want the refused withdrawal reported", report)
		}
		if len(host.hub.state.Facts) != 1 || x.live.retired.Load() {
			t.Fatal("a refused withdrawal forgot the landed fact or retired its callbacks")
		}
		host.hub.beginErr = nil
		batches := len(host.hub.batches)
		if err := x.flow.Withdraw(); err != nil {
			t.Fatalf("explicit retry = %v", err)
		}
		if len(host.hub.batches) != batches+1 || !equalCandidates(host.hub.batches[batches].FactWithdrawals, "candidate:boiler-flow:binding:first") {
			t.Fatalf("the retry did not withdraw the landed fact: %+v", host.hub.batches[batches:])
		}
		assertLentFlowAbsent(t, built, host.hub)
	})
	t.Run("stop withdraws the landed fact", func(t *testing.T) {
		x, host := setup(t, "ambiguous-live-stop-ok")
		built := x.run.built
		if report := built.Stop(context.Background()); !report.Confirmed || report.Err != nil {
			t.Fatalf("Stop = %+v", report)
		}
		assertLentFlowAbsent(t, built, host.hub)
	})
	t.Run("fence withdraws the landed fact", func(t *testing.T) {
		x, host := setup(t, "ambiguous-live-fence")
		built := x.run.built
		within(t, "FenceWithdrawal", built.FenceWithdrawal)
		built.waitFenceCleanups()
		assertLentFlowAbsent(t, built, host.hub)
		if report := built.Stop(context.Background()); !report.Confirmed || report.Err != nil {
			t.Fatalf("Stop = %+v", report)
		}
	})
}

// ownedFlowStoppedFixtureLive is the part of a started and bound owning instance the ambiguous commit
// test needs.
type ownedFlowStoppedFixtureLive struct {
	factory *ownedFlowFactory
	run     *ownedFlowRun
	flow    OwnedBoilerFlow
	handle  *lentFlowHandle
	live    *ownedBoilerFlowHub
}

// The retained boiler status of the public views stops presenting the flow value in the instant the
// fence cancels its admission, before the cleanup reaches the hub: the withdrawing hub is still blocked
// in Begin and still holds the fact. The cleanup then announces and withdraws it as before, and a fresh
// admission's flow is visible at once.
func TestOwnedBoilerFlowRetainedReadEndsWithTheFenceBeforeTheHubReturns(t *testing.T) {
	x := newOwnedFlowStoppedFixture(t, "retained-fence")
	built, host, wire, clock := x.run.built, x.host, x.factory.wire(0), x.factory.clock
	gate := host.armBeginGate()
	t.Cleanup(gate.open)

	within(t, "FenceWithdrawal", built.FenceWithdrawal)
	receiveWithin(t, gate.entered, "the cleanup worker reaching the hub")
	if len(host.hub.state.Facts) != 1 {
		t.Fatal("the hub fact was withdrawn while the hub was blocked")
	}
	within(t, "retained read", func() {
		if status := built.acquired.RetainedView().BoilerStatus(); status != nil && status.State.FlowTemperatureC != nil {
			t.Errorf("the retained read still presents %g C for an ended admission", *status.State.FlowTemperatureC)
		}
		provider, mcp, err := built.SteppedPublicViews()
		if err != nil {
			t.Error(err)
			return
		}
		if status, _ := provider["BoilerStatus"].(*output.BoilerStatus); status != nil && status.State.FlowTemperatureC != nil {
			t.Errorf("the GraphQL view still presents %g C", *status.State.FlowTemperatureC)
		}
		if status, _ := mcp["BoilerStatus"].(*output.MCPBoilerStatus); status != nil && status.State.FlowTemperatureC != nil {
			t.Errorf("the MCP view still presents %g C", *status.State.FlowTemperatureC)
		}
	})

	gate.open()
	built.waitFenceCleanups()
	assertLentFlowAbsent(t, built, host.hub)

	if err := built.factory.Admit(built.key, 0x33, 0x36); err != nil {
		t.Fatalf("Admit = %v", err)
	}
	second := ownedFlowHandle("epoch:second", "2")
	host.hub.current = second
	if err := host.bind(x.flow, 0x33, 0x36, second, lentFlowQualification(second, "binding:second", 0x33)); err != nil {
		t.Fatal(err)
	}
	assertSteppedRefresh(t, built.RunRefreshStep, "discovery")
	wire.drainRequests()
	clock.Add(int64(time.Hour))
	assertLentFlowRead(t, built, wire)
	assertLentFlowFact(t, built, host.hub, second, "binding:second", 50, "32315")
}

// Stop is a terminal transition of the start however long its drain waits. A fresh reading is blocked in
// the host while a concurrent Admit holds the admission lock and waits for that reading, so the drain
// cannot reach its own withdrawal and Stop reports an unconfirmed timeout. The synchronous close of the
// start's stopping channel already ends the publisher: once the host is released nothing is committed
// and no Celsius value is presented, whichever host call the reading was held in.
func TestOwnedBoilerFlowStopEndsAPublisherWhileAnAdmissionWaitsForIt(t *testing.T) {
	for _, stage := range []string{"begin", "apply"} {
		t.Run(stage, func(t *testing.T) {
			x := newOwnedFlowStoppedFixture(t, "stop-behind-admit-"+stage)
			built, host := x.run.built, x.host
			run := built.run
			upserts := func() int {
				count := 0
				for _, batch := range host.hub.batches {
					if len(batch.FactUpserts) != 0 {
						count++
					}
				}
				return count
			}
			if upserts() != 1 {
				t.Fatalf("fixture upserts = %d, want 1", upserts())
			}
			var gate *ownedFlowGate
			if stage == "begin" {
				gate = host.armBeginGate()
			} else {
				gate = &ownedFlowGate{entered: make(chan struct{}, 16), release: make(chan struct{})}
				host.stage, host.stageGate = stage, gate
			}
			t.Cleanup(gate.open)
			// The earlier reading is stale: the next one is fresh and would be upserted.
			x.factory.clock.Add(int64(time.Hour))
			stepped := make(chan error, 1)
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), steppedRefreshWatchdog)
				defer cancel()
				stepped <- built.RunRefreshStep(ctx, "boiler_fast")
			}()
			receiveWithin(t, gate.entered, "the reading reaching the host")

			admitted := make(chan error, 1)
			go func() { admitted <- built.factory.Admit(built.key, 0x33, 0x36) }()
			deadline := time.Now().Add(30 * time.Second)
			for built.admitMu.TryLock() {
				built.admitMu.Unlock()
				if time.Now().After(deadline) {
					t.Fatal("the admission never took its lock")
				}
				time.Sleep(time.Millisecond)
			}
			select {
			case err := <-admitted:
				t.Fatalf("the admission finished while the reading was held: %v", err)
			default:
			}

			stopCtx, cancelStop := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancelStop()
			report := built.Stop(stopCtx)
			if report.Confirmed || !errors.Is(report.Err, context.DeadlineExceeded) {
				t.Fatalf("Stop = %+v, want the unconfirmed timeout", report)
			}
			select {
			case <-run.stopping:
			default:
				t.Fatal("Stop reported before the start's stopping signal closed")
			}
			select {
			case <-run.joined:
				t.Fatal("the drain joined while the admission still held its lock")
			default:
			}

			gate.open()
			_ = receiveWithin(t, stepped, "the reading finishing")
			_ = receiveWithin(t, admitted, "the admission finishing")
			receiveWithin(t, run.joined, "the stop joining")
			if got := upserts(); got != 1 {
				t.Fatalf("the host committed %d upserts after Stop began, want none beyond the first", got-1)
			}
			assertLentFlowAbsent(t, built, host.hub)
		})
	}
}

// The start's own terminal signals end its publisher: the stopping channel and the run context, read
// without a lock, whichever of the two fired first.
func TestOwnedBoilerFlowStartEndedSignal(t *testing.T) {
	runCtx, cancel := context.WithCancel(context.Background())
	run := &instanceRun{stopping: make(chan struct{})}
	ended := (&ownedBoilerFlowStart{run: run, runCtx: runCtx}).endedSignal()
	if ended() {
		t.Fatal("a running start reported ended")
	}
	cancel()
	if !ended() {
		t.Fatal("a canceled run context did not end the start")
	}
	stopping := make(chan struct{})
	ended = (&ownedBoilerFlowStart{run: &instanceRun{stopping: stopping}, runCtx: context.Background()}).endedSignal()
	close(stopping)
	if !ended() {
		t.Fatal("a closed stopping channel did not end the start")
	}
}
