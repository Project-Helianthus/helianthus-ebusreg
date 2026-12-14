package driver

import (
	"context"
	"encoding/json"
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
	zone, zoneErr := f.SetZoneTimeProgram(key, ctx, 0, 2, nil)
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
			zone, zoneErr := acquired.SetZoneTimeProgram(dispatch, 0, 2, []output.MCPTimeProgramSlot{{StartHour: 5, EndHour: 20, TemperatureC: &temperature}})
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
