package driver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type admissionTransition struct {
	state             string
	source, companion byte
	reason            string
}

type admissionNotice struct {
	source, companion byte
	method            string
}

func observeAdmissionFlow(t *testing.T, built *instance) (chan admissionTransition, chan admissionNotice) {
	t.Helper()
	transitions := make(chan admissionTransition, 4)
	notices := make(chan admissionNotice, 4)
	if err := built.factory.AttachAdmissionTransition(built.key, func(state string, source, companion byte, reason string) {
		transitions <- admissionTransition{state, source, companion, reason}
	}); err != nil {
		t.Fatal(err)
	}
	if err := built.factory.AttachAdmittedSourceNotifier(built.key, func(source, companion byte, method string) {
		notices <- admissionNotice{source, companion, method}
	}); err != nil {
		t.Fatal(err)
	}
	return transitions, notices
}

func receiveAdmissionEvent[T comparable](t *testing.T, events <-chan T, want T) {
	t.Helper()
	select {
	case got := <-events:
		if got != want {
			t.Fatalf("admission event = %+v, want %+v", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("missing admission event %+v", want)
	}
}

func constructAdmissionFlow(t *testing.T, endpoint, options string, stream transport.RawTransport, reply func(protocol.Frame) []byte) *instance {
	t.Helper()
	wire := &retainedCallsWire{reply: reply}
	devices := registry.NewDeviceRegistry(nil)
	// Retained inventory lets the scan resolve a failed active pass without discovering a device.
	devices.Register(registry.DeviceInfo{Address: 0x26, Manufacturer: "Synthetic"})
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{
			Bus:       protocol.NewBus(wire, protocol.BusConfig{}, 0),
			Transport: wire, Registry: devices, PassiveTransport: stream,
		}, nil
	})
	plans, err := factory.Plan(semdriver.Config{
		Instance: "flow", Enabled: true, Transport: json.RawMessage(endpoint), Options: json.RawMessage(options),
	})
	if err != nil || len(plans) != 1 {
		t.Fatalf("Plan: %v, %v", plans, err)
	}
	built := constructHeld(t, factory, plans[0])
	built.HoldPolling()
	built.SetPollTiming(nil, func(context.Context, time.Duration) bool { return true })
	t.Cleanup(func() { assertSubstrateStop(t, built) })
	return built
}

func TestStartupAdmissionSelectsAndProbesBeforeBinding(t *testing.T) {
	for _, tc := range []struct {
		name              string
		hint              bool
		source, companion byte
	}{
		{"default on observed bus", false, 0x7f, 0x84},
		{"available hint", true, 0x77, 0x7c},
		{"zero source hint", true, 0x00, 0x05},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stream := newPassiveFixtureStream()
			t.Cleanup(func() { _ = stream.Close() })
			built := constructAdmissionFlow(t, `{"protocol":"tcp-plain","scan_source_auto":true}`,
				`{"broadcast_listen":true,"scan":true,"startup_probe_targets":[8]}`, stream, func(frame protocol.Frame) []byte {
					return []byte{1, 'D', 'E', 'V', '0', '8', 1, 0, 1, 0}
				})
			built.listenWarmup = testListenWarmup
			hintRead := make(chan struct{})
			hint := func() (byte, bool) {
				close(hintRead)
				return tc.source, tc.hint
			}
			if err := built.factory.AttachStartupSourceHint(built.key, hint); err != nil {
				t.Fatal(err)
			}
			transitions, notices := observeAdmissionFlow(t, built)
			rebuilding, resume := make(chan struct{}), make(chan struct{})
			released := false
			defer func() {
				if !released {
					close(resume)
				}
			}()
			if err := built.factory.AttachStartupScanRebuild(built.key, func() error {
				close(rebuilding)
				<-resume
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			started := make(chan error, 1)
			go func() { started <- built.Start(ctx, newIndexedSession(built.key)) }()
			waitStartupSignal(t, hintRead, "startup warmup hint")
			tick := time.NewTicker(50 * time.Millisecond)
			defer tick.Stop()
		warmup:
			for {
				select {
				case err := <-started:
					if err != nil {
						t.Fatal(err)
					}
					break warmup
				case <-tick.C:
					stream.exchange(t, protocol.Frame{Source: 0x10, Target: 0x08, Primary: 7, Secondary: 4}, []byte{0x11})
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			receiveAdmissionEvent(t, transitions, admissionTransition{"pending", tc.source, tc.companion, "active_probe_pending"})
			waitStartupSignal(t, rebuilding, "probe result held at rebuild")
			assertStartupAdmissionRefusesCalls(t, built)
			signals, err := built.factory.StartupScanSignals(built.key)
			if err != nil || scanSignalClosed(signals.SemanticBootstrapReady) || len(notices) != 0 {
				t.Fatalf("startup cleared before probe signal: %+v, %v", signals, err)
			}
			close(resume)
			released = true
			receiveAdmissionEvent(t, transitions, admissionTransition{"active", tc.source, tc.companion, "active_probe_passed"})
			receiveAdmissionEvent(t, notices, admissionNotice{tc.source, tc.companion, "source_selection_warmup"})
			assertScanFinished(t, signals, true, false)
			frames := retainedCallsFrames(built)
			if want := fmt.Sprintf("%02x>08 0704:", tc.source); len(frames) == 0 || frames[0] != want {
				t.Fatalf("startup requests = %v, want first probe %s", frames, want)
			}
			if _, err := built.factory.ConfirmB524Coherent(built.key, ctx, 0x15); err != nil {
				t.Fatalf("admitted instance refused capability probe: %v", err)
			}
			assertSubstrateStop(t, built)
			if len(notices) != 0 || len(transitions) != 0 {
				t.Fatal("startup admission was reported more than once")
			}
		})
	}
}

func TestStartupAdmissionDegradesWhenTheDirectedProbeFails(t *testing.T) {
	built := constructAdmissionFlow(t, `{"protocol":"tcp-plain","scan_source_auto":true}`,
		`{"scan":true,"startup_probe_targets":[8],"scan_interval":"1ms"}`, nil, func(protocol.Frame) []byte { return nil })
	transitions, notices := observeAdmissionFlow(t, built)
	startSteppedPassFixture(t, built, newIndexedSession(built.key))
	receiveAdmissionEvent(t, transitions, admissionTransition{"pending", 0x7f, 0x84, "active_probe_pending"})
	receiveAdmissionEvent(t, transitions, admissionTransition{"degraded", 0x7f, 0x84, "active_probe_failed"})
	assertScanFinished(t, built.scanSignals, false, true)
	if frames := retainedCallsFrames(built); len(frames) == 0 || frames[0] != "7f>08 0704:" {
		t.Fatalf("failure did not run the selected source's directed probe: %v", frames)
	}
	assertStartupAdmissionRefusesCalls(t, built)
	if frames := retainedCallsFrames(built); len(frames) != 0 || len(notices) != 0 {
		t.Fatalf("degraded source sent frames %v or notified admission", frames)
	}
}

func TestStartupAdmissionBindsOverrideAndStaticFallbackBeforeStartReturns(t *testing.T) {
	for _, tc := range []struct {
		name, endpoint, options, method string
		source, companion               byte
	}{
		{"override", `{"protocol":"ens","scan_source_auto":true,"companion_target":54}`,
			`{"scan":true,"startup_source_override":49,"startup_probe_targets":[8]}`, "explicit_validate_only", 0x31, 0x36},
		{"fallback", `{"protocol":"ebusd-tcp","scan_source_auto":true,"companion_target":245}`,
			`{"scan":true,"startup_probe_targets":[8]}`, "ebusd-tcp-fallback", 0xf0, 0xf5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			var first sync.Once
			built := constructAdmissionFlow(t, tc.endpoint, tc.options, nil, func(protocol.Frame) []byte {
				first.Do(func() { close(started) })
				<-release
				return []byte{1, 'D', 'E', 'V', '0', '8', 1, 0, 1, 0}
			})
			defer close(release)
			transitions, notices := observeAdmissionFlow(t, built)
			startSteppedPassFixture(t, built, newIndexedSession(built.key))
			select {
			case got := <-notices:
				if want := (admissionNotice{tc.source, tc.companion, tc.method}); got != want {
					t.Fatalf("synchronous notification = %+v, want %+v", got, want)
				}
			default:
				t.Fatal("Start returned before notifying admission")
			}
			receiveAdmissionEvent(t, transitions, admissionTransition{"active", tc.source, tc.companion, tc.method})
			waitStartupSignal(t, started, "blocked startup request")
			if scanSignalClosed(built.scanSignals.ActiveProbePassed) || len(notices) != 0 || len(transitions) != 0 {
				t.Fatal("synchronous admission depended on the active probe or repeated a callback")
			}
			if err := built.factory.EnqueueDiscoveryRefresh(built.key); err != nil {
				t.Fatalf("immediately admitted instance refused discovery: %v", err)
			}
		})
	}
}

func TestFactoryMutationAndDiscoveryCallsRequireAdmission(t *testing.T) {
	built := constructRetainedCalls(t, retainedCallsFactory(t, retainedDiscoveryReply), "refusals", 0x31)
	awaitFactoryAdmission(t, built)
	startSteppedPassFixture(t, built, newIndexedSession(built.key))
	assertStartupAdmissionRefusesCalls(t, built)
	admitFactoryInstance(t, built, 0x31, 0x36)
	if err := built.factory.Withdraw(built.key); err != nil {
		t.Fatal(err)
	}
	assertStartupAdmissionRefusesCalls(t, built)
	if frames := retainedCallsFrames(built); len(frames) != 0 {
		t.Fatalf("calls made outside admission sent frames: %v", frames)
	}
}

func assertStartupAdmissionRefusesCalls(t *testing.T, built *instance) {
	t.Helper()
	ctx := context.Background()
	f, key := built.factory, built.key
	boiler, boilerErr := f.SetBoilerConfig(key, ctx, "maximum_heating_flow_temperature_setpoint", "70")
	system, systemErr := f.SetSystemConfig(key, ctx, "room_humidity_limit_maximum", "55")
	zone, zoneErr := f.SetZoneTimeProgram(key, ctx, "heating", 0, 2, nil)
	dhw, dhwErr := f.SetDhwTimeProgram(key, ctx, 6, nil)
	confirmed, confirmErr := f.ConfirmB524Coherent(key, ctx, 0x15)
	for _, err := range []error{boilerErr, systemErr, zoneErr, dhwErr, confirmErr, f.EnqueueDiscoveryRefresh(key), f.EnqueueAddressIdentityProbe(key, 0x08)} {
		if want := fmt.Sprintf("instance %q is not running", key); err == nil || err.Error() != want {
			t.Errorf("call outside admission returned %v, want %q", err, want)
		}
	}
	if boiler != (owner.ConfigWriteResult{}) || system != (owner.ConfigWriteResult{}) || zone != nil || dhw != nil || confirmed {
		t.Fatal("call outside admission returned a native outcome")
	}
}

func TestFactoryDispatchesCannotSendAcrossReadmission(t *testing.T) {
	for _, tc := range []struct {
		name              string
		source, companion byte
	}{
		{"same addresses", 0x31, 0x36},
		{"source changed", 0x33, 0x36},
		{"companion changed", 0x31, 0x38},
	} {
		t.Run(tc.name, func(t *testing.T) {
			built, _, _ := startRetainedWriterFixture(t)
			f, key := built.factory, built.key
			admitFactoryInstance(t, built, 0x31, 0x36)
			// The fixture has seeded the writers. Its queued priming belongs to the startup admission.
			drainRetainedCalls(t, built)
			if frames := retainedCallsFrames(built); len(frames) != 0 {
				t.Fatalf("startup priming sent after admission changed: %d frames, first %s", len(frames), frames[0])
			}
			acquired, dispatch, cancel, err := f.admittedAcquisition(key, context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer cancel()
			if err := f.EnqueueDiscoveryRefresh(key); err != nil {
				t.Fatal(err)
			}
			if err := f.EnqueueAddressIdentityProbe(key, 0x15); err != nil {
				t.Fatal(err)
			}
			if err := f.Withdraw(key); err != nil {
				t.Fatal(err)
			}
			admitFactoryInstance(t, built, tc.source, tc.companion)
			boiler := acquired.SetBoilerConfig(dispatch, "maximum_heating_flow_temperature_setpoint", "70")
			system := acquired.SetSystemConfig(dispatch, "room_humidity_limit_maximum", "55")
			temperature := 20.5
			zone, zoneErr := acquired.SetZoneTimeProgram(dispatch, "heating", 0, 2, []output.MCPTimeProgramSlot{{StartHour: 5, EndHour: 20, TemperatureC: &temperature}})
			dhw, dhwErr := acquired.SetDhwTimeProgram(dispatch, 2, []output.MCPTimeProgramSlot{{StartHour: 5, EndHour: 20}})
			if boiler.Success || system.Success || zoneErr != nil || zone == nil || zone.Success || dhwErr != nil || dhw == nil || dhw.Success ||
				acquired.ConfirmB524Coherent(dispatch, 0x15) {
				t.Fatalf("stale dispatch completed: %+v %+v %+v/%v %+v/%v", boiler, system, zone, zoneErr, dhw, dhwErr)
			}
			drainRetainedCalls(t, built)
			if frames := retainedCallsFrames(built); len(frames) != 0 {
				t.Fatalf("stale dispatch sent across readmission: %v", frames)
			}
			if err := f.EnqueueAddressIdentityProbe(key, 0x15); err != nil {
				t.Fatal(err)
			}
			drainRetainedCalls(t, built)
			if frames := retainedCallsFrames(built); len(frames) == 0 || !strings.HasPrefix(frames[0], fmt.Sprintf("%02x>15 0704:", tc.source)) {
				t.Fatalf("readmission did not permit a fresh identity probe: %v", frames)
			}
		})
	}
}

// A bind whose publisher is installed, and whose poll published, before a fence runs ends with the
// fence even when the fence cleanup runs after the bind returned: the fact is withdrawn.
func TestOwnedBoilerFlowFenceDuringBindWithdrawsTheInstalledFact(t *testing.T) {
	factory := newOwnedFlowFactory(t)
	run := factory.start("fence-during-bind")
	built, wire := run.built, factory.wire(0)
	handle := ownedFlowHandle("epoch:first", "1")
	host := newOwnedFlowHost(handle)
	assertSteppedRefresh(t, built.RunRefreshStep, "discovery")
	wire.drainRequests()
	flow := openOwnedFlow(t, run)
	wire.replyMode.Store(2)

	var cleanup func()
	built.ownedFlow.afterInstall = func() {
		assertLentFlowRead(t, built, wire)
		assertLentFlowFact(t, built, host.hub, handle, "binding:first", 50, "32315")
		cleanup = built.fenceWithdrawal()
	}
	if err := host.bind(flow, 0x31, 0, handle, lentFlowQualification(handle, "binding:first", 0x31)); err != nil {
		t.Fatal(err)
	}
	built.ownedFlow.afterInstall = nil
	if cleanup == nil {
		t.Fatal("fence of an owning instance returned no cleanup")
	}
	cleanup()
	assertLentFlowAbsent(t, built, host.hub)
	if built.ownedFlow.hub.Load() != nil {
		t.Fatal("the fenced binding stayed live")
	}
}

// ownedFlowStoppedFixture is a started, bound and published owning instance whose hub the test controls.
type ownedFlowStoppedFixture struct {
	factory   *ownedFlowFactory
	run       *ownedFlowRun
	host      *ownedFlowHost
	flow      OwnedBoilerFlow
	handle    *lentFlowHandle
	live      *ownedBoilerFlowHub
	admission context.Context
}

func newOwnedFlowStoppedFixture(t *testing.T, key string) *ownedFlowStoppedFixture {
	t.Helper()
	factory := newOwnedFlowFactory(t)
	run := factory.construct(key)
	if err := run.built.Start(context.Background(), newIndexedSession(run.built.key)); err != nil {
		t.Fatal(err)
	}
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
	assertLentFlowRead(t, built, wire)
	assertLentFlowFact(t, built, host.hub, handle, "binding:first", 50, "32315")
	return &ownedFlowStoppedFixture{
		factory: factory, run: run, host: host, flow: flow, handle: handle,
		live: built.ownedFlow.hub.Load(), admission: built.acquired.BoilerThermalAdmission(),
	}
}

// assertSettled checks that the fact is gone, the binding retired, the key constructible without a
// Withdraw and the predecessor's start unable to affect anything afterwards.
func (x *ownedFlowStoppedFixture) assertSettled(t *testing.T) {
	t.Helper()
	built, host := x.run.built, x.host
	assertLentFlowAbsent(t, built, host.hub)
	if !x.live.retired.Load() || built.ownedFlow.hub.Load() != nil {
		t.Fatal("the withdrawn binding stayed live")
	}
	batches := len(host.hub.batches)
	successor := x.factory.successor(x.run)
	x.factory.startRun(successor)
	if err := x.flow.Withdraw(); err == nil {
		t.Fatal("the predecessor's start withdrew through its successor")
	}
	if err := host.bind(x.flow, 0x31, 0, x.handle, lentFlowQualification(x.handle, "binding:first", 0x31)); err == nil {
		t.Fatal("the predecessor's start bound through its successor")
	}
	if len(host.hub.batches) != batches || host.calls.Load() == 0 {
		t.Fatalf("a stale operation reached the hub: %+v", host.hub.batches[batches:])
	}
}

// A fence cleanup that withdraws the fact and retires the binding at any point of an overlapping Stop
// whose own withdrawal the hub rejected leaves nothing to retry: the transient hub error must not become
// a permanent cleanup error or a pending withdrawal that blocks the key. The Stop report, true when it
// was given, stays as it was.
func TestFactoryStopsWithPublishedMeasuredBoilerFlow(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fenced bool
	}{
		{name: "live session withdraws the fact"},
		{name: "host-fenced session confirms stop", fenced: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := startMeasuredFlowReplay(t, "synthetic-generator", "1")
			reply := []byte{0x0d, 0x18, 0, 0x20, 0x03}
			run.step(t, 0, reply, 1)
			run.fact(t, "32315", reply)
			if tc.fenced {
				run.session.kernel.Fence()
			}
			report := run.built.Stop(context.Background())
			if !report.Confirmed || report.Err != nil {
				t.Fatalf("stop confirmed = %t, error = %v", report.Confirmed, report.Err)
			}
			if !tc.fenced {
				run.noFact(t)
			}
		})
	}
}

func TestOwnedBoilerFlowStopSettlesAFenceCleanupThatRemovedTheFact(t *testing.T) {
	const (
		beforeTheStopAsksAgain = iota
		betweenTheStopsReadsOfTheSlot
		beforeTheStopRecords
		afterTheStopRecorded
	)
	for _, mode := range []int{beforeTheStopAsksAgain, betweenTheStopsReadsOfTheSlot, beforeTheStopRecords, afterTheStopRecorded} {
		t.Run(fmt.Sprintf("mode %d", mode), func(t *testing.T) {
			x := newOwnedFlowStoppedFixture(t, "stop-fence-overlap")
			built, host := x.run.built, x.host
			hubDown := errors.New("hub rejected the withdrawal")
			host.hub.beginErr = hubDown
			cleaned := 0
			clean := func() {
				// The hub has recovered and the fence cleanup of the same admission completes.
				host.hub.beginErr = nil
				built.withdrawFenced(built.acquired, x.admission)
				cleaned++
			}
			switch mode {
			case beforeTheStopAsksAgain:
				built.ownedFlow.afterStopWithdraw = clean
			case betweenTheStopsReadsOfTheSlot:
				built.ownedFlow.afterStopBound = clean
			case beforeTheStopRecords:
				built.ownedFlow.beforeStopRecord = clean
			}
			report := built.Stop(context.Background())
			built.ownedFlow.afterStopWithdraw, built.ownedFlow.afterStopBound, built.ownedFlow.beforeStopRecord = nil, nil, nil
			if mode == afterTheStopRecorded {
				if report.Confirmed || !errors.Is(report.Err, hubDown) {
					t.Fatalf("Stop = %+v, want the rejected withdrawal reported", report)
				}
				if _, err := x.factory.Construct(context.Background(), x.run.plan); !errors.Is(err, hubDown) {
					t.Fatalf("same-key construction before the cleanup = %v, want the pending withdrawal", err)
				}
				if len(host.hub.state.Facts) != 1 || x.live.retired.Load() {
					t.Fatal("the fact or its callbacks were lost before the cleanup")
				}
				clean()
			}
			if cleaned != 1 {
				t.Fatalf("the overlapping fence cleanup ran %d times", cleaned)
			}
			switch {
			case mode == beforeTheStopAsksAgain && (!report.Confirmed || report.Err != nil):
				t.Fatalf("Stop = %+v, want the transient withdrawal error settled by the fence cleanup", report)
			case mode == betweenTheStopsReadsOfTheSlot && (report.Confirmed || !errors.Is(report.Err, hubDown)):
				t.Fatalf("Stop = %+v, want the report it gave", report)
			case mode == beforeTheStopRecords && (report.Confirmed || !errors.Is(report.Err, hubDown)):
				t.Fatalf("Stop = %+v, want the report it gave", report)
			}
			x.assertSettled(t)
		})
	}
}

// A fence cleanup the hub rejects settles nothing: the Stop's pending withdrawal stays, in either order,
// until the start's Withdraw removes the fact.
func TestOwnedBoilerFlowStopKeepsTheRetryWhenTheFenceCleanupIsRejected(t *testing.T) {
	for _, beforeRecord := range []bool{true, false} {
		t.Run(fmt.Sprintf("cleanup before the stop records %v", beforeRecord), func(t *testing.T) {
			x := newOwnedFlowStoppedFixture(t, "stop-fence-rejected")
			built, host := x.run.built, x.host
			hubDown := errors.New("hub rejected the withdrawal")
			host.hub.beginErr = hubDown
			if beforeRecord {
				built.ownedFlow.beforeStopRecord = func() { built.withdrawFenced(built.acquired, x.admission) }
			}
			report := built.Stop(context.Background())
			built.ownedFlow.beforeStopRecord = nil
			if !beforeRecord {
				built.withdrawFenced(built.acquired, x.admission)
			}
			if report.Confirmed || !errors.Is(report.Err, hubDown) {
				t.Fatalf("Stop = %+v", report)
			}
			if x.live.retired.Load() || built.ownedFlow.hub.Load() != x.live || len(host.hub.state.Facts) != 1 {
				t.Fatal("a rejected cleanup changed the binding")
			}
			if _, err := x.factory.Construct(context.Background(), x.run.plan); !errors.Is(err, hubDown) {
				t.Fatalf("same-key construction with the fact still published = %v", err)
			}
			if err := x.flow.Withdraw(); !errors.Is(err, hubDown) {
				t.Fatalf("retry while the hub is down = %v", err)
			}
			host.hub.beginErr = nil
			if err := x.flow.Withdraw(); err != nil {
				t.Fatalf("retry after the hub recovered = %v", err)
			}
			x.assertSettled(t)
		})
	}
}

// A fence cleanup of another admission, or one that applied to nothing, never settles a Stop's pending
// withdrawal of the fact that is still published.
func TestOwnedBoilerFlowStopIgnoresAFenceCleanupOfAnotherAdmission(t *testing.T) {
	x := newOwnedFlowStoppedFixture(t, "stop-fence-other")
	built, host := x.run.built, x.host
	hubDown := errors.New("hub rejected the withdrawal")
	host.hub.beginErr = hubDown
	if report := built.Stop(context.Background()); report.Confirmed || !errors.Is(report.Err, hubDown) {
		t.Fatalf("Stop = %+v", report)
	}
	host.hub.beginErr = nil
	stale, cancel := context.WithCancel(context.Background())
	cancel()
	built.withdrawFenced(built.acquired, stale)
	if x.live.retired.Load() || len(host.hub.state.Facts) != 1 {
		t.Fatal("a cleanup of another admission withdrew the fact")
	}
	if _, err := x.factory.Construct(context.Background(), x.run.plan); !errors.Is(err, hubDown) {
		t.Fatalf("same-key construction after a stale cleanup = %v, want the pending withdrawal", err)
	}
	if err := x.flow.Withdraw(); err != nil {
		t.Fatal(err)
	}
	x.assertSettled(t)
}

// An explicit Withdraw that entered while the start was live and succeeds after a Stop recorded its own
// rejected withdrawal removed the fact: the pending withdrawal is stale.
func TestOwnedBoilerFlowStopSettlesAnExplicitWithdrawThatEnteredWhileLive(t *testing.T) {
	x := newOwnedFlowStoppedFixture(t, "stop-withdraw-overlap")
	built, host := x.run.built, x.host
	hubDown := errors.New("hub rejected the withdrawal")
	var report semdriver.CloseReport
	built.ownedFlow.afterWithdrawLive = func() {
		host.hub.beginErr = hubDown
		report = built.Stop(context.Background())
		host.hub.beginErr = nil
	}
	if err := x.flow.Withdraw(); err != nil {
		t.Fatalf("Withdraw that entered while live = %v", err)
	}
	built.ownedFlow.afterWithdrawLive = nil
	if report.Confirmed || !errors.Is(report.Err, hubDown) {
		t.Fatalf("Stop = %+v, want the report it gave", report)
	}
	x.assertSettled(t)
}

// A fence during ordinary operation does not settle the start: a later admission whose fact a failing
// stop cannot withdraw stays retryable, and a refused withdrawal keeps its binding.
func TestOwnedBoilerFlowFenceBeforeStopDoesNotSettleALaterStop(t *testing.T) {
	x := newOwnedFlowStoppedFixture(t, "fence-then-readmit")
	built, host, wire, clock := x.run.built, x.host, x.factory.wire(0), x.factory.clock
	cleanup := built.fenceWithdrawal()
	if cleanup == nil {
		t.Fatal("fence of an owning instance returned no cleanup")
	}
	cleanup()
	assertLentFlowAbsent(t, built, host.hub)
	if !x.live.retired.Load() {
		t.Fatal("the fence cleanup left the binding live")
	}

	if err := built.factory.Admit(built.key, 0x33, 0x36); err != nil {
		t.Fatal(err)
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
	later := built.ownedFlow.hub.Load()

	hubDown := errors.New("hub rejected the withdrawal")
	host.hub.beginErr = hubDown
	if err := x.flow.Withdraw(); !errors.Is(err, hubDown) {
		t.Fatalf("withdrawal while the hub is down = %v", err)
	}
	if built.ownedFlow.hub.Load() != later || later.retired.Load() {
		t.Fatal("a refused withdrawal ended the binding")
	}
	if report := built.Stop(context.Background()); report.Confirmed || !errors.Is(report.Err, hubDown) {
		t.Fatalf("Stop = %+v, want the rejected withdrawal reported", report)
	}
	if _, err := x.factory.Construct(context.Background(), x.run.plan); !errors.Is(err, hubDown) {
		t.Fatalf("same-key construction with the later fact published = %v, want the pending withdrawal", err)
	}
	host.hub.beginErr = nil
	if err := x.flow.Withdraw(); err != nil {
		t.Fatalf("retry after the hub recovered = %v", err)
	}
	assertLentFlowAbsent(t, built, host.hub)
	if !later.retired.Load() {
		t.Fatal("the accepted retry left the binding live")
	}
	x.factory.startRun(x.factory.successor(x.run))
}

// A hub that rejects the withdrawal at Stop must not strand the fact: the start keeps the means to
// retry, the key cannot be reconstructed meanwhile, and once the hub accepts the withdrawal the fact is
// gone, the callbacks are retired and the same key can be constructed again.
func TestOwnedBoilerFlowStopKeepsTheWithdrawalRetryForTheStart(t *testing.T) {
	factory := newOwnedFlowFactory(t)
	run := factory.construct("stop-retry")
	if err := run.built.Start(context.Background(), newIndexedSession(run.built.key)); err != nil {
		t.Fatal(err)
	}
	// The test asserts the stop report itself, so no cleanup judges it.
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
	assertLentFlowRead(t, built, wire)
	assertLentFlowFact(t, built, host.hub, handle, "binding:first", 50, "32315")
	live := built.ownedFlow.hub.Load()

	hubDown := errors.New("hub rejected the withdrawal")
	host.hub.beginErr = hubDown
	if report := built.Stop(context.Background()); report.Confirmed || !errors.Is(report.Err, hubDown) {
		t.Fatalf("Stop = %+v, want the rejected withdrawal reported", report)
	}
	if len(host.hub.state.Facts) != 1 {
		t.Fatalf("the fact left the hub although its withdrawal failed: %+v", host.hub.state.Facts)
	}
	if built.ownedFlow.hub.Load() != live || live.retired.Load() {
		t.Fatal("Stop retired the callbacks while the fact was still published")
	}
	if _, err := factory.Construct(context.Background(), run.plan); !errors.Is(err, hubDown) {
		t.Fatalf("same-key construction before the withdrawal = %v, want the pending withdrawal", err)
	}
	// Only Withdraw is honoured by the stopped start; a bind is not.
	if err := host.bind(flow, 0x31, 0, handle, lentFlowQualification(handle, "binding:first", 0x31)); err == nil {
		t.Fatal("bound a stopped start")
	}
	if err := flow.Withdraw(); !errors.Is(err, hubDown) {
		t.Fatalf("retry while the hub is down = %v", err)
	}
	if live.retired.Load() || len(host.hub.state.Facts) != 1 {
		t.Fatal("a failed retry changed the binding")
	}

	host.hub.beginErr = nil
	if err := flow.Withdraw(); err != nil {
		t.Fatalf("retry after the hub recovered = %v", err)
	}
	assertLentFlowAbsent(t, built, host.hub)
	if !live.retired.Load() || built.ownedFlow.hub.Load() != nil {
		t.Fatal("the accepted retry left the binding live")
	}
	if err := flow.Withdraw(); err == nil {
		t.Fatal("a second withdraw reached a finished start")
	}
	successor := factory.successor(run)
	factory.startRun(successor)
	if err := flow.Withdraw(); err == nil {
		t.Fatal("the predecessor's start withdrew through its successor")
	}
}

// A Bind whose publisher is installed, and which published, before a Stop completes while the hub
// rejects the withdrawal must not lose the withdrawal: the stop sees the Bind's hub, the Bind keeps
// the callbacks instead of discarding the error, the key stays unusable, and the original Withdraw
// removes the fact once the hub accepts it. When the hub recovers before the Bind's own cleanup the
// cleanup removes the fact, and the Stop's rejection is stale whether the stop recorded it before or
// after that cleanup: the key is constructible again without a Withdraw, while the Stop report, which
// was true when it was given, stays as it was.
func TestOwnedBoilerFlowStopDuringBindKeepsTheWithdrawalRetry(t *testing.T) {
	const (
		hubStaysDown = iota
		recoversAfterStopReturned
		recoversBeforeStopRecords
	)
	for _, mode := range []int{hubStaysDown, recoversAfterStopReturned, recoversBeforeStopRecords} {
		t.Run(fmt.Sprintf("mode %d", mode), func(t *testing.T) {
			factory := newOwnedFlowFactory(t)
			run := factory.construct("stop-during-bind")
			if err := run.built.Start(context.Background(), newIndexedSession(run.built.key)); err != nil {
				t.Fatal(err)
			}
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

			hubDown := errors.New("hub rejected the withdrawal")
			var stopReport semdriver.CloseReport
			var installed *ownedBoilerFlowHub
			var settle func()
			batches := 0
			built.ownedFlow.afterInstall = func() {
				installed = built.ownedFlow.installing.Load()
				assertLentFlowRead(t, built, wire)
				assertLentFlowFact(t, built, host.hub, handle, "binding:first", 50, "32315")
				batches = len(host.hub.batches)
				host.hub.beginErr = hubDown
				if mode != recoversBeforeStopRecords {
					stopReport = built.Stop(context.Background())
					if mode == recoversAfterStopReturned {
						host.hub.beginErr = nil
					}
					return
				}
				// The stop has decided to keep the withdrawal; the Bind's cleanup runs before it records that.
				reached, release := make(chan struct{}), make(chan struct{})
				stopped := make(chan semdriver.CloseReport, 1)
				built.ownedFlow.beforeStopRecord = func() {
					close(reached)
					<-release
				}
				go func() { stopped <- built.Stop(context.Background()) }()
				<-reached
				host.hub.beginErr = nil
				settle = func() {
					close(release)
					stopReport = <-stopped
				}
			}
			err := host.bind(flow, 0x31, 0, handle, lentFlowQualification(handle, "binding:first", 0x31))
			built.ownedFlow.afterInstall = nil
			if settle != nil {
				settle()
			}
			built.ownedFlow.beforeStopRecord = nil
			if err == nil || (mode == hubStaysDown) != errors.Is(err, hubDown) {
				t.Fatalf("Bind after the stop = %v, want the rejected withdrawal reported only while the hub is down", err)
			}
			if stopReport.Confirmed || !errors.Is(stopReport.Err, hubDown) {
				t.Fatalf("Stop = %+v, want the rejected withdrawal reported", stopReport)
			}

			if mode != hubStaysDown {
				assertLentFlowAbsent(t, built, host.hub)
				if len(host.hub.batches) != batches+1 || !equalCandidates(host.hub.batches[batches].FactWithdrawals, "candidate:boiler-flow:binding:first") {
					t.Fatalf("the Bind's cleanup did not withdraw the fact exactly once: %+v", host.hub.batches[batches:])
				}
				if !installed.retired.Load() || built.ownedFlow.hub.Load() != nil {
					t.Fatal("the cleanup left the binding live")
				}
				successor := factory.successor(run)
				factory.startRun(successor)
				if err := flow.Withdraw(); err == nil || len(host.hub.batches) != batches+1 {
					t.Fatalf("the predecessor's start withdrew again or through its successor: %v", err)
				}
				return
			}

			if installed == nil || built.ownedFlow.hub.Load() != installed || installed.retired.Load() {
				t.Fatal("the callbacks needed to retry were retired")
			}
			if len(host.hub.state.Facts) != 1 {
				t.Fatalf("the fact left the hub although its withdrawal failed: %+v", host.hub.state.Facts)
			}
			if _, err := factory.Construct(context.Background(), run.plan); !errors.Is(err, hubDown) {
				t.Fatalf("same-key construction before the withdrawal = %v, want the pending withdrawal", err)
			}

			host.hub.beginErr = nil
			if err := flow.Withdraw(); err != nil {
				t.Fatalf("retry after the hub recovered = %v", err)
			}
			assertLentFlowAbsent(t, built, host.hub)
			if !installed.retired.Load() || built.ownedFlow.hub.Load() != nil {
				t.Fatal("the accepted retry left the binding live")
			}
			successor := factory.successor(run)
			factory.startRun(successor)
		})
	}
}

// A Stop that fails to withdraw while the first Bind is still installing, and whose Bind completes
// between the stop's first and any second look at the slot, must still find the binding: the callbacks
// stay live for the retry, the explicit Withdraw removes the fact once the hub recovered and the key is
// reusable at once.
func TestOwnedBoilerFlowStopSeesTheBindingThatCompletesAfterItsFirstRead(t *testing.T) {
	factory := newOwnedFlowFactory(t)
	run := factory.construct("stop-first-read")
	if err := run.built.Start(context.Background(), newIndexedSession(run.built.key)); err != nil {
		t.Fatal(err)
	}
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

	hubDown := errors.New("hub rejected the withdrawal")
	firstRead, bindDone := make(chan struct{}), make(chan struct{})
	stopped := make(chan semdriver.CloseReport, 1)
	var installed *ownedBoilerFlowHub
	var once sync.Once
	// The stop has taken its first look at the slot while the Bind still installs; the Bind completes
	// before the stop looks again, if it ever does.
	built.ownedFlow.afterBoundFirstRead = func() {
		once.Do(func() { close(firstRead) })
		<-bindDone
	}
	built.ownedFlow.afterInstall = func() {
		installed = built.ownedFlow.installing.Load()
		assertLentFlowRead(t, built, wire)
		assertLentFlowFact(t, built, host.hub, handle, "binding:first", 50, "32315")
		host.hub.beginErr = hubDown
		go func() { stopped <- built.Stop(context.Background()) }()
		<-firstRead
	}
	err := host.bind(flow, 0x31, 0, handle, lentFlowQualification(handle, "binding:first", 0x31))
	close(bindDone)
	report := <-stopped
	built.ownedFlow.afterInstall, built.ownedFlow.afterBoundFirstRead = nil, nil
	if !errors.Is(err, hubDown) {
		t.Fatalf("Bind after the stop = %v, want the rejected withdrawal", err)
	}
	if report.Confirmed || !errors.Is(report.Err, hubDown) {
		t.Fatalf("Stop = %+v, want the rejected withdrawal reported", report)
	}

	// The hub still holds the fact, so the callbacks that can remove it stay live.
	if installed == nil || built.ownedFlow.hub.Load() != installed || installed.retired.Load() {
		t.Fatal("the stop retired the callbacks of a fact the hub still holds")
	}
	if len(host.hub.state.Facts) != 1 {
		t.Fatalf("the fact left the hub although its withdrawal failed: %+v", host.hub.state.Facts)
	}
	if _, err := factory.Construct(context.Background(), run.plan); !errors.Is(err, hubDown) {
		t.Fatalf("same-key construction before the withdrawal = %v, want the pending withdrawal", err)
	}
	host.hub.beginErr = nil
	if err := flow.Withdraw(); err != nil {
		t.Fatalf("explicit Withdraw after the hub recovered = %v", err)
	}
	assertLentFlowAbsent(t, built, host.hub)
	if !installed.retired.Load() || built.ownedFlow.hub.Load() != nil {
		t.Fatal("the accepted Withdraw left the binding live")
	}
	factory.startRun(factory.successor(run))
}

// OwnedBoilerFlow is start-bound, so an admission of the same addresses within the same start needs no
// new flow, handle or token: the host binds again, with the handle its hub still honours, and a fresh
// reading publishes. Nothing of the earlier admission's observation is reused, a handle the hub has
// revoked cannot publish, and the revoked binding does not stop a valid handle from binding afterwards.
func TestOwnedBoilerFlowReadmissionOfTheSameAddresses(t *testing.T) {
	factory := newOwnedFlowFactory(t)
	run := factory.start("readmit-same")
	built, wire, clock := run.built, factory.wire(0), factory.clock
	first := ownedFlowHandle("epoch:first", "1")
	host := newOwnedFlowHost(first)
	assertSteppedRefresh(t, built.RunRefreshStep, "discovery")
	wire.drainRequests()
	wire.replyMode.Store(2)
	flow := openOwnedFlow(t, run)
	firstDoc := lentFlowQualification(first, "binding:first", 0x31)
	if err := host.bind(flow, 0x31, 0, first, firstDoc); err != nil {
		t.Fatal(err)
	}
	assertLentFlowRead(t, built, wire)
	assertLentFlowFact(t, built, host.hub, first, "binding:first", 50, "32315")

	// The same addresses are admitted again: the earlier admission's fact goes, and nothing publishes
	// until the host binds the new admission.
	batches := len(host.hub.batches)
	if err := built.factory.Admit(built.key, 0x31, 0); err != nil {
		t.Fatal(err)
	}
	assertLentFlowAbsent(t, built, host.hub)
	if len(host.hub.batches) != batches+1 || !equalCandidates(host.hub.batches[batches].FactWithdrawals, "candidate:boiler-flow:binding:first") {
		t.Fatalf("readmission did not withdraw the earlier fact once: %+v", host.hub.batches[batches:])
	}
	batches++

	// The still-current handle binds the readmitted source through the same flow; the bind reads nothing
	// and republishes nothing of the earlier admission.
	calls := host.calls.Load()
	if err := host.bind(flow, 0x31, 0, first, firstDoc); err != nil {
		t.Fatalf("rebind of the readmitted addresses with the current handle = %v", err)
	}
	assertSteppedRefresh(t, built.RunRefreshStep, "discovery")
	assertSteppedRefresh(t, built.RunRefreshStep, "boiler_fast")
	if got := lentFlowReadCount(wire.drainRequests()); got != 0 {
		t.Fatalf("the rebind caused %d reads", got)
	}
	if host.calls.Load() != calls || len(host.hub.batches) != batches {
		t.Fatalf("a predecessor observation reached the hub: %+v", host.hub.batches[batches:])
	}
	assertLentFlowAbsent(t, built, host.hub)
	clock.Add(int64(time.Hour))
	assertLentFlowRead(t, built, wire)
	assertLentFlowFact(t, built, host.hub, first, "binding:first", 50, "32315")
	if len(host.hub.batches) != batches+1 {
		t.Fatalf("the fresh reading published %d batches", len(host.hub.batches)-batches)
	}
	batches++

	// The hub revokes the handle: readmission withdraws the fact while the hub still honours it, then
	// the revoked handle binds the new admission but can never publish through it.
	if err := built.factory.Admit(built.key, 0x31, 0); err != nil {
		t.Fatal(err)
	}
	batches++
	assertLentFlowAbsent(t, built, host.hub)
	second := ownedFlowHandle("epoch:second", "2")
	host.hub.current = second
	if err := host.bind(flow, 0x31, 0, first, firstDoc); err != nil {
		t.Fatalf("binding the revoked handle = %v; the owner cannot know the hub revoked it", err)
	}
	assertSteppedRefresh(t, built.RunRefreshStep, "discovery")
	wire.drainRequests()
	clock.Add(int64(time.Hour))
	assertLentFlowRead(t, built, wire)
	if len(host.hub.batches) != batches {
		t.Fatalf("a revoked handle published: %+v", host.hub.batches[batches:])
	}
	assertLentFlowAbsent(t, built, host.hub)

	// The valid handle replaces the revoked binding on the same admission and publishes a fresh reading
	// only: the revoked binding's observation is not carried over.
	if err := host.bind(flow, 0x31, 0, second, lentFlowQualification(second, "binding:second", 0x31)); err != nil {
		t.Fatalf("binding the valid handle after the revoked one = %v", err)
	}
	assertSteppedRefresh(t, built.RunRefreshStep, "boiler_fast")
	if got := lentFlowReadCount(wire.drainRequests()); got != 0 || len(host.hub.batches) != batches {
		t.Fatalf("the replacing bind read %d times or published %d batches", got, len(host.hub.batches)-batches)
	}
	clock.Add(int64(time.Hour))
	assertLentFlowRead(t, built, wire)
	assertLentFlowFact(t, built, host.hub, second, "binding:second", 50, "32315")
}

// A fence whose cleanup runs only after a newer admission was bound must leave that binding's fact.
func TestOwnedBoilerFlowLateFenceCleanupLeavesTheNewerAdmission(t *testing.T) {
	factory := newOwnedFlowFactory(t)
	run := factory.start("late-fence")
	built, wire, clock := run.built, factory.wire(0), factory.clock
	first := ownedFlowHandle("epoch:first", "1")
	host := newOwnedFlowHost(first)
	assertSteppedRefresh(t, built.RunRefreshStep, "discovery")
	wire.drainRequests()
	flow := openOwnedFlow(t, run)
	wire.replyMode.Store(2)
	if err := host.bind(flow, 0x31, 0, first, lentFlowQualification(first, "binding:first", 0x31)); err != nil {
		t.Fatal(err)
	}
	assertLentFlowRead(t, built, wire)
	assertLentFlowFact(t, built, host.hub, first, "binding:first", 50, "32315")

	// The fence has released the instance lock; its cleanup has not run yet.
	cleanup := built.fenceWithdrawal()
	if cleanup == nil {
		t.Fatal("fence of an owning instance returned no cleanup")
	}
	if err := built.factory.Admit(built.key, 0x33, 0x36); err != nil {
		t.Fatal(err)
	}
	second := ownedFlowHandle("epoch:second", "2")
	host.hub.current = second
	if err := host.bind(flow, 0x33, 0x36, second, lentFlowQualification(second, "binding:second", 0x33)); err != nil {
		t.Fatal(err)
	}
	assertSteppedRefresh(t, built.RunRefreshStep, "discovery")
	wire.drainRequests()
	clock.Add(int64(time.Hour))
	assertLentFlowRead(t, built, wire)
	assertLentFlowFact(t, built, host.hub, second, "binding:second", 50, "32315")
	live := built.ownedFlow.hub.Load()
	batches := len(host.hub.batches)

	cleanup()
	if len(host.hub.batches) != batches || built.ownedFlow.hub.Load() != live || live.retired.Load() {
		t.Fatalf("the late fence cleanup reached the newer binding: %+v", host.hub.batches[batches:])
	}
	assertLentFlowFact(t, built, host.hub, second, "binding:second", 50, "32315")
	clock.Add(int64(time.Hour))
	assertLentFlowRead(t, built, wire)
	assertLentFlowFact(t, built, host.hub, second, "binding:second", 50, "32315")
}

// A fence taken while no source is admitted has nothing of a later generation to clean up: its late
// cleanup must not match the binding of an admission bound afterwards, whose own Stop the hub rejected.
func TestOwnedBoilerFlowLateFenceWithoutAdmissionNeverReachesAFutureGeneration(t *testing.T) {
	x := newOwnedFlowStoppedFixture(t, "late-fence-no-admission")
	built, host, wire, clock := x.run.built, x.host, x.factory.wire(0), x.factory.clock
	if err := x.flow.Withdraw(); err != nil {
		t.Fatal(err)
	}
	assertLentFlowAbsent(t, built, host.hub)
	// The first fence ends the admission with nothing bound; the second one finds no admission at all.
	built.FenceWithdrawal()
	built.waitFenceCleanups()
	cleanup := built.fenceWithdrawal()
	if cleanup == nil {
		t.Fatal("fence of an owning instance returned no cleanup")
	}
	if err := built.factory.Admit(built.key, 0x33, 0x36); err != nil {
		t.Fatal(err)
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
	live := built.ownedFlow.hub.Load()

	// The later generation's Stop cancels it and the hub rejects the withdrawal of its fact.
	hubDown := errors.New("hub rejected the withdrawal")
	host.hub.beginErr = hubDown
	if report := built.Stop(context.Background()); report.Confirmed || !errors.Is(report.Err, hubDown) {
		t.Fatalf("Stop = %+v, want the rejected withdrawal reported", report)
	}
	host.hub.beginErr = nil
	batches, calls := len(host.hub.batches), host.calls.Load()

	cleanup()
	if len(host.hub.batches) != batches || host.calls.Load() != calls {
		t.Fatalf("the late fence cleanup reached the hub for a later generation: %+v", host.hub.batches[batches:])
	}
	if live.retired.Load() || built.ownedFlow.hub.Load() != live || len(host.hub.state.Facts) != 1 {
		t.Fatal("the late fence cleanup took the later generation's fact or callbacks")
	}
	if _, err := x.factory.Construct(context.Background(), x.run.plan); !errors.Is(err, hubDown) {
		t.Fatalf("same-key construction after the late cleanup = %v, want the pending withdrawal", err)
	}
	if err := x.flow.Withdraw(); err != nil {
		t.Fatalf("explicit retry = %v", err)
	}
	if len(host.hub.batches) != batches+1 || !equalCandidates(host.hub.batches[batches].FactWithdrawals, "candidate:boiler-flow:binding:second") {
		t.Fatalf("retry did not withdraw the later fact: %+v", host.hub.batches[batches:])
	}
	x.assertSettled(t)
}

// A fence taken when no source is admitted but an ended binding still holds its rejected withdrawal
// does clean up that very binding.
func TestOwnedBoilerFlowLateFenceCleansAnAlreadyEndedBinding(t *testing.T) {
	x := newOwnedFlowStoppedFixture(t, "late-fence-ended")
	built, host := x.run.built, x.host
	hubDown := errors.New("hub rejected the withdrawal")
	host.hub.beginErr = hubDown
	batches := len(host.hub.batches)
	built.FenceWithdrawal()
	built.waitFenceCleanups()
	if x.live.retired.Load() || len(host.hub.state.Facts) != 1 || len(host.hub.batches) != batches {
		t.Fatal("a rejected fence withdrawal lost the fact or its callbacks")
	}
	// No admission is current any more; the earlier binding is still there.
	cleanup := built.fenceWithdrawal()
	if cleanup == nil {
		t.Fatal("fence of an owning instance returned no cleanup")
	}
	host.hub.beginErr = nil
	cleanup()
	if len(host.hub.batches) != batches+1 || !equalCandidates(host.hub.batches[batches].FactWithdrawals, "candidate:boiler-flow:binding:first") {
		t.Fatalf("the second fence did not withdraw the pending fact: %+v", host.hub.batches[batches:])
	}
	if report := built.Stop(context.Background()); !report.Confirmed || report.Err != nil {
		t.Fatalf("Stop after the cleanup = %+v", report)
	}
	x.assertSettled(t)
}
