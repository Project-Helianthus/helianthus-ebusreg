package driver

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
)

func TestFactoryConfigurationWritersMatchGoldenResultsAndPublishOnce(t *testing.T) {
	built, sink, _ := startRetainedWriterFixture(t)
	golden := loadRetainedWriterGolden(t)
	view := built.acquired.RetainedView()
	ctx := context.Background()

	boiler, err := built.factory.SetBoilerConfig(built.key, ctx, "maximum_heating_flow_temperature_setpoint", "70")
	if want := golden["write_boiler_config"]; err != nil || boiler != (owner.ConfigWriteResult{Success: want.Success, Error: want.Error}) {
		t.Fatalf("boiler write = %+v, %v, want %+v", boiler, err, want)
	}
	sink.mu.Lock()
	calls := slices.Clone(sink.calls)
	sink.calls = nil
	sink.mu.Unlock()
	status := view.BoilerStatus()
	if status == nil || status.Config.FlowsetHcMaxC == nil || *status.Config.FlowsetHcMaxC != 70 ||
		!reflect.DeepEqual(calls, []hostSinkCall{{"SetBoilerStatus", status}, {"boiler", status}}) {
		t.Fatalf("boiler retained view and host delivery after write = %+v, %v", status, calls)
	}

	system, err := built.factory.SetSystemConfig(built.key, ctx, "room_humidity_limit_maximum", "55")
	if want := golden["write_system_config"]; err != nil || system != (owner.ConfigWriteResult{Success: want.Success, Error: want.Error}) {
		t.Fatalf("system write = %+v, %v, want %+v", system, err, want)
	}

	system, err = built.factory.SetSystemConfig(built.key, ctx, "installer_access_code", "27")
	if err != nil || !system.Success || system.Error != "" {
		t.Fatalf("system access code write = %+v, %v", system, err)
	}
	got := view.System()
	if got == nil || got.Config.InstallerMenuCode == nil || *got.Config.InstallerMenuCode != 27 {
		t.Fatalf("system retained view after access code write = %+v", got)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	var accessCodeCalls int
	for _, call := range sink.calls {
		if call.name == "SetSystem" && reflect.DeepEqual(call.value, got) {
			accessCodeCalls++
		}
	}
	if accessCodeCalls != 1 {
		t.Fatalf("host received the written access code %d times, want once", accessCodeCalls)
	}
}

func TestFactoryTimeProgramWritersMatchGoldenResultsAndPublishAfterReadback(t *testing.T) {
	built, sink, site := startRetainedWriterFixture(t)
	golden := loadRetainedWriterGolden(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	temperature := 20.5
	for _, tc := range []struct {
		step      string
		zone      int
		weekday   int
		kind      string
		slot      output.MCPTimeProgramSlot
		wantWrite string
	}{
		{"write_zone_time_program", 0, 2, "heating", output.MCPTimeProgramSlot{
			StartHour: 5, StartMinute: 30, EndHour: 21, TemperatureC: &temperature,
		}, "31>15 b555:a60000020001051e1500cd00"},
		{"write_dhw_time_program", 255, 6, "dhw", output.MCPTimeProgramSlot{
			StartHour: 7, EndHour: 9, EndMinute: 30,
		}, "31>15 b555:a6ff020600010700091effff"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			holdReadback := make(chan struct{})
			site.releaseReadback <- holdReadback
			var result *output.MCPTimeProgramWriteResult
			var err error
			slots := []output.MCPTimeProgramSlot{tc.slot}
			returned := make(chan struct{})
			go func() {
				defer close(returned)
				if tc.kind == "heating" {
					result, err = built.factory.SetZoneTimeProgram(built.key, ctx, tc.kind, tc.zone, tc.weekday, slots)
				} else {
					result, err = built.factory.SetDhwTimeProgram(built.key, ctx, tc.weekday, slots)
				}
			}()
			select {
			case holdReadback <- struct{}{}:
			case <-time.After(5 * time.Second):
				t.Fatal("the write did not read the program back")
			}
			select {
			case <-sink.schedules:
				t.Error("host received a schedule before its readback")
			case <-returned:
				t.Error("the write returned before its readback")
			default:
			}
			close(holdReadback)
			<-returned
			want := golden[tc.step]
			if err != nil || want.WriteError != nil || !reflect.DeepEqual(result, want.Result) {
				t.Fatalf("time program write = %+v, %v, want %+v, %v", result, err, want.Result, want.WriteError)
			}
			select {
			case published := <-sink.schedules:
				retained := built.acquired.RetainedView().Schedules()
				if !reflect.DeepEqual(retained, published) {
					t.Fatalf("host schedule = %+v, retained = %+v", published, retained)
				}
				assertWrittenSchedule(t, retained, tc.zone, tc.weekday, tc.kind, tc.slot)
			case <-time.After(5 * time.Second):
				t.Fatal("host did not receive the schedule readback")
			}
			if frames := retainedCallsFrames(built); !slices.Contains(frames, tc.wantWrite) {
				t.Fatalf("time program frames = %v, missing %s", frames, tc.wantWrite)
			}
		})
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	var scheduleCalls int
	for _, call := range sink.calls {
		if call.name == "SetSchedules" {
			scheduleCalls++
		}
	}
	if scheduleCalls != 2 {
		t.Fatalf("host received %d schedule publications, want 2", scheduleCalls)
	}
}

func assertWrittenSchedule(t *testing.T, status *output.ScheduleStatus, zone, weekday int, kind string, want output.MCPTimeProgramSlot) {
	t.Helper()
	for _, program := range status.Programs {
		if program.Zone != zone || program.HC != kind {
			continue
		}
		slots := program.Days[weekday].Slots
		if len(slots) != 1 {
			t.Fatalf("schedule %d/%s day %d holds %d slots", zone, kind, weekday, len(slots))
		}
		got := slots[0]
		if got.StartHour != want.StartHour || got.StartMinute != want.StartMinute ||
			got.EndHour != want.EndHour || got.EndMinute != want.EndMinute ||
			!reflect.DeepEqual(got.TemperatureC, want.TemperatureC) {
			t.Fatalf("schedule slot = %+v, want %+v", got, want)
		}
		return
	}
	t.Fatalf("schedule %d/%s missing", zone, kind)
}

func TestFactoryWritersKeepNativeValidationAndRejectUnavailableInstances(t *testing.T) {
	built, session, wire := constructSteppedPassFixture(t)
	steps := built.(*instance)
	factory := steps.factory
	ctx := context.Background()
	for _, key := range []semdriver.InstanceKey{"unknown", steps.key} {
		if _, err := factory.SetBoilerConfig(key, ctx, "", ""); err == nil {
			t.Errorf("SetBoilerConfig accepted %q", key)
		}
		if _, err := factory.SetSystemConfig(key, ctx, "", ""); err == nil {
			t.Errorf("SetSystemConfig accepted %q", key)
		}
		if _, err := factory.SetZoneTimeProgram(key, ctx, "heating", 0, 0, nil); err == nil {
			t.Errorf("SetZoneTimeProgram accepted %q", key)
		}
		if _, err := factory.SetDhwTimeProgram(key, ctx, 0, nil); err == nil {
			t.Errorf("SetDhwTimeProgram accepted %q", key)
		}
		if _, err := factory.SetCirculationTimeProgram(key, ctx, 0, nil); err == nil {
			t.Errorf("SetCirculationTimeProgram accepted %q", key)
		}
		if _, err := factory.SetSilentTimeProgram(key, ctx, 0, nil); err == nil {
			t.Errorf("SetSilentTimeProgram accepted %q", key)
		}
	}
	steps.HoldPolling()
	startSteppedPassFixture(t, built, session)
	result, err := factory.SetSystemConfig(steps.key, ctx, "installer_phone_number", "12a")
	want := owner.ConfigWriteResult{Error: "invalid character 'a' at position 2 (allowed: digits, +, (, ), space)"}
	if err != nil || result != want {
		t.Fatalf("invalid phone result = %+v, %v, want %+v", result, err, want)
	}
	if got := wire.drainRequests(); len(got) != 0 {
		t.Fatalf("refused writes sent %v", got)
	}
}

type retainedWriterGolden struct {
	Success    bool
	Error      string
	Result     *output.MCPTimeProgramWriteResult
	WriteError *string
}

func loadRetainedWriterGolden(t *testing.T) map[string]retainedWriterGolden {
	t.Helper()
	raw, err := os.ReadFile("vaillant/owner/testdata/full_site.golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var golden struct {
		Steps []struct {
			Step         string
			WriterResult json.RawMessage
		}
	}
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatal(err)
	}
	results := make(map[string]retainedWriterGolden)
	for _, step := range golden.Steps {
		if string(step.WriterResult) == "null" {
			continue
		}
		result := retainedWriterGolden{}
		switch step.Step {
		case "write_zone_time_program", "write_dhw_time_program":
			var decoded struct {
				Error  *string
				Result *struct {
					Success     bool
					Error       string
					SlotResults []struct {
						SlotIndex int
						Accepted  bool
						ErrorCode int
						ErrorDesc string
					}
				}
			}
			if err := json.Unmarshal(step.WriterResult, &decoded); err != nil || decoded.Result == nil {
				t.Fatalf("decode %s golden: %v", step.Step, err)
			}
			result.WriteError = decoded.Error
			result.Result = &output.MCPTimeProgramWriteResult{Success: decoded.Result.Success, Error: decoded.Result.Error}
			for _, slot := range decoded.Result.SlotResults {
				result.Result.SlotResults = append(result.Result.SlotResults, output.MCPTimeProgramSlotResult(slot))
			}
		default:
			if err := json.Unmarshal(step.WriterResult, &result); err != nil {
				t.Fatal(err)
			}
		}
		results[step.Step] = result
	}
	for _, name := range []string{"write_boiler_config", "write_system_config", "write_zone_time_program", "write_dhw_time_program"} {
		if _, ok := results[name]; !ok {
			t.Fatalf("missing WriterResult for %s", name)
		}
	}
	return results
}

type retainedWriterSink struct {
	steppedHostSink
	mu        sync.Mutex
	schedules chan *output.ScheduleStatus
}

func (s *retainedWriterSink) SetSchedules(status *output.ScheduleStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.steppedHostSink.SetSchedules(status)
	select {
	case s.schedules <- status:
	default:
	}
}

func startRetainedWriterFixture(t *testing.T) (*instance, *retainedWriterSink, *retainedWriterSite) {
	t.Helper()
	site := &retainedWriterSite{
		registers:       make(map[string][]byte),
		timers:          make(map[[3]byte][]byte),
		releaseReadback: make(chan (<-chan struct{}), 1),
	}
	factory := retainedCallsFactory(t, site.reply)
	built := constructRetainedCalls(t, factory, "writers", 0x31)
	sink := &retainedWriterSink{schedules: make(chan *output.ScheduleStatus, 4)}
	if err := factory.AttachHostSink(built.key, sink); err != nil {
		t.Fatal(err)
	}
	startSteppedPassFixture(t, built, newIndexedSession(built.key))
	seedCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ctx, release := built.acquired.AdmissionContext(seedCtx)
	if ctx == nil {
		t.Fatal("writer fixture did not admit its startup source")
	}
	defer release()
	for _, step := range []string{"discovery", "schedules"} {
		if err := built.RunRefreshStep(ctx, step); err != nil || ctx.Err() != nil {
			t.Fatalf("writer fixture %s: %v (context: %v)", step, err, ctx.Err())
		}
	}
	if len(sink.schedules) == 0 {
		t.Fatal("schedule refresh did not seed retained programs")
	}
	for len(sink.schedules) != 0 {
		<-sink.schedules
	}
	sink.calls = nil
	sink.published = nil
	retainedCallsFrames(built)
	return built, sink, site
}

type retainedWriterSite struct {
	registers       map[string][]byte
	timers          map[[3]byte][]byte
	releaseReadback chan (<-chan struct{})
}

func (s *retainedWriterSite) reply(frame protocol.Frame) []byte {
	data := frame.Data
	switch frame.Secondary {
	case 0x24:
		key := string(data[2:6])
		if data[1] == 1 {
			s.registers[key] = slices.Clone(data[6:])
			return []byte{1}
		}
		if value, ok := s.registers[key]; ok {
			return coherentRegisterReply(data, value...)
		}
		return coherentRegisterReply(data, 0, 0, 0, 0)
	case 0x09:
		key := string(data[1:3])
		if len(data) > 3 {
			s.registers[key] = slices.Clone(data[3:])
			return []byte{1}
		}
		if value, ok := s.registers[key]; ok {
			return append(slices.Clone(data), value...)
		}
		return append(slices.Clone(data), 0, 0)
	case 0x55:
		return s.scheduleReply(data)
	}
	return []byte{0}
}

func (s *retainedWriterSite) scheduleReply(data []byte) []byte {
	zone, hc := data[1], data[2]
	if (zone != 0 || hc != 0) && (zone != 0xff || hc != 2) {
		return []byte{3}
	}
	switch data[0] {
	case 0xa3:
		return []byte{0, 1, 10, 10, 1, 1, 5, 30, 0}
	case 0xa4:
		if len(s.timers) != 0 {
			select {
			case done := <-s.releaseReadback:
				<-done // the test learns that the read-back is held
				<-done
			default:
			}
		}
		reply := make([]byte, 10)
		for key := range s.timers {
			if key[0] == zone && key[1] == hc {
				reply[1+key[2]] = 1
			}
		}
		return reply
	case 0xa5:
		return append([]byte{0}, s.timers[[3]byte{zone, hc, data[3]}]...)
	case 0xa6:
		s.timers[[3]byte{zone, hc, data[3]}] = slices.Clone(data[6:])
		return []byte{0}
	}
	return []byte{3}
}

// siteRouterBus is the bus of the instance's router.
type siteRouterBus struct {
	*protocol.Bus
	site *methodSite
}

func (b siteRouterBus) Send(ctx context.Context, frame protocol.Frame) (*protocol.Frame, error) {
	if b.site.route != nil {
		b.site.route()
	}
	if b.site.routeContext != nil {
		b.site.routeContext(ctx)
	}
	return b.Bus.Send(ctx, frame)
}

// stopBeforeWithdrawal starts Stop and holds it right after the stopping signal, before it withdraws the
// source admission or resets the B503 session. The returned function lets it finish.
func (f *methodFixture) stopBeforeWithdrawal(t *testing.T) (finish func()) {
	t.Helper()
	built := f.built
	built.mu.Lock()
	unlock := sync.OnceFunc(built.mu.Unlock)
	t.Cleanup(unlock)
	reported := make(chan semdriver.CloseReport, 1)
	go func() { reported <- built.Stop(context.Background()) }()
	awaitMethodStep(t, "the stopping signal", built.run.stopping)
	return func() {
		t.Helper()
		if admission, cancel := built.acquired.AdmissionContext(context.Background()); admission == nil {
			t.Error("the admission was withdrawn before the call was checked")
		} else {
			cancel()
		}
		unlock()
		select {
		case <-reported:
		case <-time.After(steppedRefreshWatchdog):
			t.Error("the instance did not stop")
		}
	}
}

// A call that is bound to the source admission of an instance is held at each of its exchanges.
// The instance starts stopping, with its admission still in place. The call must not begin another exchange.
func TestInstanceMethodsBeginNoExchangeOnceTheInstanceStops(t *testing.T) {
	// A schedule write reads the program back after the write; the exchange held last is the write itself.
	exchanges := map[string]int{
		"set_boiler_config": 3, "set_system_config": 2, "set_circuit_config": 2, "set_zone_config": 2,
		"set_zone_time_program": 2, "set_dhw_time_program": 2,
		"set_circulation_time_program": 2, "set_silent_time_program": 2, "vaillant_errors_history": 5,
	}
	for _, tc := range busMethodCalls {
		for held := 1; held <= max(exchanges[tc.method], 1); held++ {
			t.Run(fmt.Sprintf("%s/exchange %d", tc.method, held), func(t *testing.T) {
				f := newMethodFixture(t, []byte{0x15}, "XCTL0")
				f.admit(t, 0x31, 0x36)
				releaseB503TestFence(t, f.built)
				waiting, resume := make(chan struct{}), make(chan struct{})
				release := sync.OnceFunc(func() { close(resume) })
				defer release()
				seen := 0
				f.site.hold = func(protocol.Frame) {
					if seen++; seen == held {
						close(waiting)
						<-resume
					}
				}
				outcome := f.callThroughTree(t, tc.method, tc.arguments)
				awaitMethodStep(t, "the held exchange", waiting)
				finish := f.stopBeforeWithdrawal(t)
				release()
				awaitMethodOutcome(t, outcome)
				if frames := retainedCallsFrames(f.built); len(frames) != held {
					t.Errorf("sent %v, want nothing after exchange %d", frames, held)
				}
				finish()
			})
		}
	}
}

// The routed writes are held after they were bound and before their request reaches the bus.
func TestInstanceRoutedWritesSendNothingOnceTheInstanceStops(t *testing.T) {
	for _, tc := range busMethodCalls {
		if tc.method != "invoke" && tc.method != "set_circuit_config" && tc.method != "set_zone_config" {
			continue
		}
		t.Run(tc.method, func(t *testing.T) {
			f := newMethodFixture(t, []byte{0x15}, "XCTL0")
			f.admit(t, 0x31, 0x36)
			bound, resume := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			defer release()
			enter := sync.OnceFunc(func() { close(bound) })
			f.site.route = func() {
				enter()
				<-resume
			}
			outcome := f.callThroughTree(t, tc.method, tc.arguments)
			awaitMethodStep(t, "the bound request", bound)
			finish := f.stopBeforeWithdrawal(t)
			release()
			result := awaitMethodOutcome(t, outcome).(map[string]any)
			if result["error"] == nil || result["success"] == true || result["ok"] == true {
				t.Errorf("returned %v, want a failure", result)
			}
			if frames := retainedCallsFrames(f.built); len(frames) != 0 {
				t.Errorf("the stopping instance sent %v", frames)
			}
			finish()
		})
	}
}

// A B503 call waits for the exchange of another one when the instance starts stopping.
func TestInstanceB503CallsSendNothingOnceTheInstanceStops(t *testing.T) {
	for _, tc := range busMethodCalls {
		if !strings.HasPrefix(tc.method, "vaillant_") {
			continue
		}
		t.Run(tc.method, func(t *testing.T) {
			f := newMethodFixture(t, []byte{0x15}, "XCTL0")
			f.admit(t, 0x31, 0x36)
			releaseB503TestFence(t, f.built)
			waiting, resume := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			defer release()
			enter := sync.OnceFunc(func() { close(waiting) })
			f.site.hold = func(protocol.Frame) {
				enter()
				<-resume
			}
			first := make(chan struct{})
			go func() {
				defer close(first)
				// This read does not belong to a root-node call, so it keeps the dispatcher until its reply.
				_, _ = f.built.acquired.ErrorsGet(context.Background(), 0x08)
			}()
			awaitMethodStep(t, "the other exchange", waiting)
			outcome := f.callThroughTree(t, tc.method, tc.arguments)
			for deadline := time.Now().Add(steppedRefreshWatchdog); f.built.acquired.DispatcherWaiting() == 0; time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the call did not wait for the dispatcher")
				}
			}
			finish := f.stopBeforeWithdrawal(t)
			if tc.method == "vaillant_live_monitor" {
				// The session manager holds this call. The watcher of the call resets it, after which it reads as idle.
				for deadline := time.Now().Add(steppedRefreshWatchdog); f.built.acquired.LiveMonitorSession(0x08).State != "Idle"; time.Sleep(time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatal("the session was not reset")
					}
				}
			}
			release()
			awaitMethodStep(t, "the end of the other exchange", first)
			result := fmt.Sprint(awaitMethodOutcome(t, outcome))
			if !strings.Contains(result, "TRANSPORT_DOWN") {
				t.Errorf("returned %s, want TRANSPORT_DOWN", result)
			}
			if frames := retainedCallsFrames(f.built); len(frames) != 1 {
				t.Errorf("sent %v, want only the other exchange", frames)
			}
			finish()
		})
	}
}
