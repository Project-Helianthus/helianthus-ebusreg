package owner

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

// vetoController answers the quick veto state the way the candidate sequences
// expect: a duration or the start command starts it, the end command ends it.
func vetoController(width int) *settingBus {
	controller := newSettingBus(selectedZone)
	controller.values[zoneRegister(selectedZone, 0x1b)] = []byte{0, 0}[:width]
	controller.effect = func(b *settingBus, key settingRegister, payload []byte) {
		state := zoneRegister(key.instance, 0x1b)
		switch {
		case key.register == 0x26, key.register == 0x0e && payload[0] == 3:
			b.values[state] = []byte{4, 0}[:width]
		case key.register == 0x0e && payload[0] == 0:
			b.values[state] = []byte{0, 0}[:width]
		}
		b.values[key] = payload
	}
	return controller
}

var (
	vetoSetpoint = zoneRegister(selectedZone, 0x08)
	vetoDuration = zoneRegister(selectedZone, 0x26)
	vetoCommand  = zoneRegister(selectedZone, 0x0e)
	vetoState    = zoneRegister(selectedZone, 0x1b)
)

func holdState(token string) semreg.TypedField { return symbolField("thermal.hold.state", token) }

// holdDuration states hundreds of seconds; the decimal form has no trailing zero.
func holdDuration(hundreds string) semreg.TypedField {
	return quantityField("thermal.hold.duration", "unit.second", hundreds, 2)
}

func holdSetpoint(centikelvin string) semreg.TypedField {
	return quantityField("thermal.hold.setpoint", "unit.kelvin", centikelvin, -2)
}

func startHoldSession(t *testing.T, ctx context.Context, wire *zoneWire, poller *vaillantSemanticPoller, family string) semdriver.Session {
	t.Helper()
	poller.dhw = nil
	session, _ := startSettingFixture(t, ctx, wire, poller, func(ctx context.Context) {
		for _, register := range []uint16{zoneTargetTemp, zoneQuickVetoTemp, zoneQuickVetoDuration} {
			poller.readB524ValueLive(ctx, localZones.opcode, localZones.group, selectedZone, register)
		}
		sweepZoneStates(ctx, poller, family, []byte{selectedZone})
	})
	return session
}

func invokeHold(t *testing.T, controller *settingBus, family string, args ...semreg.TypedField) (semdriver.OperationResult, [][]byte, semdriver.Session, context.Context) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	wire := controller.wire()
	session := startHoldSession(t, ctx, wire, settingPoller(ctx, wire, family, selectedZone), family)
	result, frames := invokeHoldIn(t, ctx, session, wire, args...)
	return result, frames, session, ctx
}

// invokeHoldIn invokes the hold of an already started session and returns the
// frames that the invocation sent.
func invokeHoldIn(t *testing.T, ctx context.Context, session semdriver.Session, wire *zoneWire, args ...semreg.TypedField) (semdriver.OperationResult, [][]byte) {
	t.Helper()
	request, route := settingRequest(t, ctx, session, "thermal.operation.set_hold", -1, args...)
	if route.Limits != nil {
		t.Fatalf("hold route states limits for its state argument: %+v", route)
	}
	before := len(wire.sentFrames())
	result, err := session.ScopedOperations().Invoke(ctx, request)
	if err != nil {
		t.Fatalf("hold %+v, error %v", result, err)
	}
	return result, wire.sentFrames()[before:]
}

func checkHoldFacts(t *testing.T, ctx context.Context, session semdriver.Session, state, setpoint, duration string) {
	t.Helper()
	cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[semreg.DefinitionID]string{"thermal.hold.state": state, "thermal.hold.setpoint": setpoint, "thermal.hold.duration": duration} {
		var expected []string
		if want != "" {
			expected = []string{want}
		}
		if got := capturedFactText(cut, id); !slices.Equal(got, expected) {
			t.Fatalf("%s fact %v, want %v", id, got, expected)
		}
	}
}

func TestSetHoldStartsQuickVetoWithDuration(t *testing.T) {
	for _, width := range []int{1, 2} {
		t.Run(fmt.Sprintf("state-width-%d", width), func(t *testing.T) {
			t.Parallel()
			controller := vetoController(width)
			controller.ranges[vetoSetpoint] = [3]float32{5, 30, 0.5}
			controller.ranges[vetoDuration] = [3]float32{0.5, 12, 0.5}
			result, frames, session, ctx := invokeHold(t, controller, "controller-720",
				holdDuration("54"), holdSetpoint("29415"), holdState("on"))
			if result.KernelOutcome != operation.OutcomeApplied || result.Delivery != operation.DeliverySent {
				t.Fatalf("result %+v, frames %x", result, frames)
			}
			setpoint := writeFrameBytes(vetoSetpoint, float32Bytes(21)...)
			duration := writeFrameBytes(vetoDuration, float32Bytes(1.5)...)
			checkFrames(t, frames, describeFrameBytes(vetoSetpoint), describeFrameBytes(vetoDuration),
				setpoint, duration, readFrame(vetoSetpoint), readFrame(vetoDuration), readFrame(vetoState))
			checkHoldFacts(t, ctx, session, "on", "29415e-2 unit.kelvin", "54e2 unit.second")
			native := slices.Concat(
				nativeWrites(t, "controller-720", "set_zone_config", fmt.Sprintf(`{"index":%d,"field":"zone_room_temperature_setpoint_at_quick_veto","value":"21"}`, selectedZone)),
				nativeWrites(t, "controller-720", "set_zone_config", fmt.Sprintf(`{"index":%d,"field":"zone_quick_veto_time","value":"1.5"}`, selectedZone)))
			checkFrames(t, writeFramesOf(frames), native...)
		})
	}
}

func TestSetHoldUsesReportedSetpointAndDuration(t *testing.T) {
	result, frames, session, ctx := invokeHold(t, vetoController(2), "controller-720", holdState("on"))
	if result.KernelOutcome != operation.OutcomeApplied {
		t.Fatalf("result %+v, frames %x", result, frames)
	}
	checkFrames(t, frames, readFrame(vetoSetpoint), readFrame(vetoDuration),
		writeFrameBytes(vetoSetpoint, float32Bytes(19)...), writeFrameBytes(vetoDuration, float32Bytes(3)...),
		readFrame(vetoSetpoint), readFrame(vetoDuration), readFrame(vetoState))
	checkHoldFacts(t, ctx, session, "on", "29215e-2 unit.kelvin", "108e2 unit.second")
}

func TestSetHoldStartsQuickVetoWithModeCommand(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []semreg.TypedField
		celsius float32
		shows   string
	}{
		{"requested setpoint", []semreg.TypedField{holdSetpoint("29415"), holdState("on")}, 21, "29415e-2 unit.kelvin"},
		{"reported setpoint", []semreg.TypedField{holdState("on")}, 19, "29215e-2 unit.kelvin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			result, frames, session, ctx := invokeHold(t, vetoController(1), "controller-700", tc.args...)
			if result.KernelOutcome != operation.OutcomeApplied {
				t.Fatalf("result %+v, frames %x", result, frames)
			}
			want := [][]byte{readFrame(vetoSetpoint)}
			if len(tc.args) == 2 {
				want = [][]byte{describeFrameBytes(vetoSetpoint)}
			}
			// The mode command has no native method; its bytes are stated here.
			want = append(want, readFrame(vetoCommand), writeFrameBytes(vetoSetpoint, float32Bytes(tc.celsius)...),
				writeFrameBytes(vetoCommand, 3), readFrame(vetoSetpoint), readFrame(vetoState))
			checkFrames(t, frames, want...)
			checkHoldFacts(t, ctx, session, "on", tc.shows, "")
		})
	}
}

func TestSetHoldEndsQuickVeto(t *testing.T) {
	for _, family := range []string{"controller-700", "controller-720"} {
		t.Run(family, func(t *testing.T) {
			t.Parallel()
			controller := vetoController(2)
			controller.values[vetoState] = []byte{4, 0}
			result, frames, session, ctx := invokeHold(t, controller, family, holdState("off"))
			if result.KernelOutcome != operation.OutcomeApplied {
				t.Fatalf("result %+v, frames %x", result, frames)
			}
			checkFrames(t, frames, readFrame(vetoCommand), writeFrameBytes(vetoCommand, 0), readFrame(vetoState))
			if got := factText(t, ctx, session, "thermal.hold.state"); !slices.Equal(got, []string{"off"}) {
				t.Fatalf("hold state %v", got)
			}
		})
	}
}

// A refused request writes nothing, so the requests to one controller share a
// session.
func TestSetHoldRefusesBeforeWriting(t *testing.T) {
	nan := float32Bytes(float32(math.NaN()))
	type refusal struct {
		name string
		args []semreg.TypedField
	}
	for _, shared := range []struct {
		name, family string
		unknown      settingRegister
		cases        []refusal
	}{
		{name: "controller-700", family: "controller-700", cases: []refusal{
			{"duration on the family without one", []semreg.TypedField{holdDuration("36"), holdState("on")}},
			{"setpoint below the range", []semreg.TypedField{holdSetpoint("27765"), holdState("on")}},
		}},
		{name: "controller-720", family: "controller-720", cases: []refusal{
			{"ending with a setpoint", []semreg.TypedField{holdSetpoint("29415"), holdState("off")}},
			{"ending with a duration", []semreg.TypedField{holdDuration("36"), holdState("off")}},
			{"setpoint above the range", []semreg.TypedField{holdSetpoint("30415"), holdState("on")}},
			{"duration below the range", []semreg.TypedField{holdDuration("9"), holdState("on")}},
			{"duration above the range", []semreg.TypedField{holdDuration("468"), holdState("on")}},
		}},
		{name: "controller-700 with an unknown register", family: "controller-700", unknown: vetoSetpoint, cases: []refusal{{"unknown setpoint", []semreg.TypedField{holdState("on")}}}},
		{name: "controller-720 with an unknown register", family: "controller-720", unknown: vetoDuration, cases: []refusal{{"unknown duration", []semreg.TypedField{holdState("on")}}}},
	} {
		t.Run(shared.name, func(t *testing.T) {
			t.Parallel()
			controller := vetoController(2)
			controller.ranges[vetoSetpoint] = [3]float32{5, 30, 0.5}
			controller.ranges[vetoDuration] = [3]float32{0.5, 12, 0.5}
			if shared.unknown != (settingRegister{}) {
				controller.values[shared.unknown] = nan
			}
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			wire := controller.wire()
			session := startHoldSession(t, ctx, wire, settingPoller(ctx, wire, shared.family, selectedZone), shared.family)
			for _, tc := range shared.cases {
				t.Run(tc.name, func(t *testing.T) {
					result, frames := invokeHoldIn(t, ctx, session, wire, tc.args...)
					if result.KernelOutcome != operation.OutcomeFailedNoContact || len(writeFramesOf(frames)) != 0 {
						t.Fatalf("result %+v, frames %x", result, frames)
					}
				})
			}
		})
	}
}

func TestSetHoldSendsValuesWithoutStatedLimits(t *testing.T) {
	result, frames, _, _ := invokeHold(t, vetoController(2), "controller-720",
		quantityField("thermal.hold.duration", "unit.second", "72", 3), holdSetpoint("31315"), holdState("on"))
	if result.KernelOutcome != operation.OutcomeApplied {
		t.Fatalf("result %+v, frames %x", result, frames)
	}
	checkFrames(t, writeFramesOf(frames), writeFrameBytes(vetoSetpoint, float32Bytes(40)...), writeFrameBytes(vetoDuration, float32Bytes(20)...))
}

func TestSetHoldReadbackDecidesTheOutcome(t *testing.T) {
	type scenario struct {
		name    string
		change  func(*settingBus)
		outcome operation.Outcome
		writes  int
	}
	// The first two cases leave the controller unchanged. The last can
	// change the setpoint, so it ends the shared session.
	shared := []scenario{
		{"first write rejected", func(b *settingBus) { b.nack = vetoSetpoint }, operation.OutcomeNoEffect, 1},
		{"state unchanged", func(b *settingBus) { b.effect = func(*settingBus, settingRegister, []byte) {} }, operation.OutcomeConflict, 2},
		{"second write rejected", func(b *settingBus) { b.nack = vetoDuration }, operation.OutcomeIndeterminate, 2},
	}
	independent := []scenario{
		{"away state", func(b *settingBus) {
			b.effect = func(b *settingBus, _ settingRegister, _ []byte) { b.values[vetoState] = []byte{7, 0} }
		}, operation.OutcomeIndeterminate, 2},
		{"state unreadable", func(b *settingBus) {
			b.effect = func(b *settingBus, _ settingRegister, _ []byte) { delete(b.values, vetoState) }
		}, operation.OutcomeIndeterminate, 2},
		{"setpoint not taken", func(b *settingBus) {
			b.effect = func(b *settingBus, key settingRegister, payload []byte) {
				if key == vetoDuration {
					b.values[vetoState] = []byte{4, 0}
					b.values[key] = payload
				}
			}
		}, operation.OutcomeIndeterminate, 2},
	}
	run := func(t *testing.T, cases []scenario) {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		controller := vetoController(2)
		wire := controller.wire()
		session := startHoldSession(t, ctx, wire, settingPoller(ctx, wire, "controller-720", selectedZone), "controller-720")
		applyWrite := controller.effect
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				wire.mu.Lock()
				controller.effect, controller.nack = applyWrite, settingRegister{}
				tc.change(controller)
				wire.mu.Unlock()
				result, frames := invokeHoldIn(t, ctx, session, wire, holdDuration("36"), holdSetpoint("29415"), holdState("on"))
				// A state that is neither running nor none leaves no hold fact.
				if got := factText(t, ctx, session, "thermal.hold.state"); tc.name == "away state" && len(got) != 0 {
					t.Fatalf("hold state %v", got)
				}
				// A rejected frame may be repeated by the transport.
				writes := slices.CompactFunc(writeFramesOf(frames), bytes.Equal)
				if result.KernelOutcome != tc.outcome || len(writes) != tc.writes {
					t.Fatalf("result %+v, frames %x", result, frames)
				}
			})
		}
	}
	t.Run("unchanged initial state", func(t *testing.T) {
		t.Parallel()
		run(t, shared)
	})
	for _, tc := range independent {
		t.Run(tc.name+" session", func(t *testing.T) {
			t.Parallel()
			run(t, []scenario{tc})
		})
	}
}

// The state poll keeps the hold offered after the reading of the acquisition
// and of the register sweep has passed its own freshness.
func TestSetHoldStaysOfferedAcrossStatePolls(t *testing.T) {
	for _, family := range []string{"controller-700", "controller-720"} {
		t.Run(family, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			controller := vetoController(2)
			wire := controller.wire()
			poller := settingPoller(ctx, wire, family, selectedZone)
			poller.stateInterval = time.Minute
			// The simulated clock stays behind the clock of the host.
			start := time.Now().Add(-10 * time.Minute)
			var elapsed time.Duration
			poller.nowFn = func() time.Time { return start.Add(elapsed) }
			session := startHoldSession(t, ctx, wire, poller, family)
			for poll := 1; poll <= 4; poll++ {
				elapsed = time.Duration(poll) * poller.stateInterval
				before := len(wire.sentFrames())
				poller.refreshState(ctx)
				if !slices.ContainsFunc(wire.sentFrames()[before:], func(frame []byte) bool { return bytes.Equal(frame, readFrame(vetoState)) }) {
					t.Fatalf("poll %d did not read the hold state", poll)
				}
				// The next poll may be late by most of an interval.
				for _, late := range []time.Duration{0, 59 * time.Second} {
					elapsed = time.Duration(poll)*poller.stateInterval + late
					if published, err := poller.publishThermalGraph(); !published || err != nil {
						t.Fatalf("publication %v, error %v", published, err)
					}
					if !holdAvailable(t, ctx, session) {
						t.Fatalf("hold not offered at %v", elapsed)
					}
				}
			}
		})
	}
}

func holdAvailable(t *testing.T, ctx context.Context, session semdriver.Session) bool {
	t.Helper()
	cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, snap := range cut.Snapshots {
		for _, capability := range snap.Capabilities {
			if capability.Definition.ID == "thermal.capability.set_hold" && capability.Availability == semreg.AvailabilityAvailable {
				return true
			}
		}
	}
	return false
}
