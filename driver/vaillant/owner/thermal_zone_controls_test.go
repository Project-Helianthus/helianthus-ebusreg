package owner

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

// The cases of one family share a session: they differ only in the starting
// register and in what the controller does with the write. The readback that
// verifies nothing withdraws the route, so its case is the last.
func TestSetZoneModeThroughHost(t *testing.T) {
	for _, family := range []string{"controller-700", "controller-720"} {
		cases := []struct {
			token, effect string
			start, code   byte
			outcome       operation.Outcome
			shows         []string
		}{
			{"off", "unchanged", 1, 0, operation.OutcomeConflict, []string{"auto"}},
			{"off", "matching", 1, 0, operation.OutcomeApplied, []string{"off"}},
			{"auto", "matching", 0, 1, operation.OutcomeApplied, []string{"auto"}},
			{"off", "missing", 1, 0, operation.OutcomeIndeterminate, []string{"auto"}},
		}
		t.Run(family, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			key := zoneRegister(selectedZone, 0x06)
			controller := newSettingBus(selectedZone)
			controller.values[key] = []byte{cases[0].start, 0}
			wire := controller.wire()
			session := startZoneModeSession(t, ctx, wire, family, selectedZone)
			cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{})
			if err != nil {
				t.Fatal(err)
			}
			for _, tc := range cases {
				t.Run(fmt.Sprintf("%s/%s/from-%d", tc.token, tc.effect, tc.start), func(t *testing.T) {
					wire.mu.Lock()
					initial := controller.values[key]
					controller.effect = func(b *settingBus, written settingRegister, payload []byte) {
						switch tc.effect {
						case "matching":
							b.values[written] = payload
						case "missing":
							delete(b.values, written)
						}
					}
					wire.mu.Unlock()
					if !bytes.Equal(initial, []byte{tc.start, 0}) {
						t.Fatalf("initial mode register %x, want %02x00", initial, tc.start)
					}
					request, route := settingRequestFromCut(t, cut, "thermal.operation.set_zone_mode", -1, symbolField("thermal.mode.zone", tc.token))
					if route.Limits != nil {
						t.Fatalf("zone mode route states limits: %+v", route)
					}
					before := len(wire.sentFrames())
					result, err := session.ScopedOperations().Invoke(ctx, request)
					frames := wire.sentFrames()[before:]
					if err != nil || result.KernelOutcome != tc.outcome || result.Delivery != operation.DeliverySent {
						t.Fatalf("result %+v, error %v, frames %x", result, err, frames)
					}
					write := writeFrameBytes(key, tc.code, 0)
					if tc.effect == "missing" {
						if len(frames) < 2 || !bytes.Equal(frames[0], write) {
							t.Fatalf("frames %x", frames)
						}
						return
					}
					checkFrames(t, frames, write, readFrame(key))
					cut, err = session.SemanticInput().Capture(ctx, semdriver.Filter{})
					if err != nil {
						t.Fatal(err)
					}
					if got := capturedFactText(cut, "thermal.mode.zone"); !slices.Equal(got, tc.shows) {
						t.Fatalf("mode fact %v, want %v", got, tc.shows)
					}
					if tc.effect == "matching" {
						native := nativeWrites(t, family, "set_zone_config",
							fmt.Sprintf(`{"index":%d,"field":"heating_zone_operating_mode","value":%q}`, selectedZone, tc.token))
						checkFrames(t, writeFramesOf(frames), native...)
					}
				})
			}
		})
	}
}

// A mode code without a graph word leaves the zone without a mode fact, and the
// capability has to record one, so such a zone offers no mode setting.
func TestZoneInModeWithoutGraphWordOffersNoModeSetting(t *testing.T) {
	for _, tc := range []struct {
		family, mode string
		code         byte
	}{{"controller-700", "day", 2}, {"controller-700", "setback", 3}, {"controller-720", "manual", 2}} {
		t.Run(tc.family+"/"+tc.mode, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			controller := newSettingBus(selectedZone)
			controller.values[zoneRegister(selectedZone, 0x06)] = []byte{tc.code, 0}
			session := startZoneModeSession(t, ctx, controller.wire(), tc.family, selectedZone)
			cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{})
			if err != nil {
				t.Fatal(err)
			}
			for _, route := range cut.SettingRoutes {
				if route.Operation.ID == "thermal.operation.set_zone_mode" {
					t.Fatalf("zone in mode %s offers %+v", tc.mode, route)
				}
			}
		})
	}
}

func TestSetZoneModeRefusesModesWithoutCounterpart(t *testing.T) {
	for _, family := range []string{"controller-700", "controller-720"} {
		t.Run(family, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			wire := newSettingBus(selectedZone).wire()
			session := startZoneModeSession(t, ctx, wire, family, selectedZone)
			// A refused request sends nothing, so one session serves every mode.
			for _, token := range []string{"comfort", "eco", "on"} {
				t.Run(token, func(t *testing.T) {
					request, _ := settingRequest(t, ctx, session, "thermal.operation.set_zone_mode", -1, symbolField("thermal.mode.zone", token))
					before := len(wire.sentFrames())
					result, err := session.ScopedOperations().Invoke(ctx, request)
					if err != nil || result.KernelOutcome != operation.OutcomeFailedNoContact || len(wire.sentFrames()) != before {
						t.Fatalf("mode %s: result %+v, error %v, frames %x", token, result, err, wire.sentFrames()[before:])
					}
				})
			}
		})
	}
}

func TestZoneSettingRoutesAddressTheirOwnZone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	wire := newSettingBus(selectedZone, otherZone).wire()
	session := startZoneModeSession(t, ctx, wire, "controller-720", selectedZone, otherZone)
	for _, zone := range []byte{otherZone, selectedZone} {
		request, _ := settingRequest(t, ctx, session, "thermal.operation.set_zone_mode", int(zone), symbolField("thermal.mode.zone", "off"))
		before := len(wire.sentFrames())
		result, err := session.ScopedOperations().Invoke(ctx, request)
		if err != nil || result.KernelOutcome != operation.OutcomeApplied {
			t.Fatalf("zone %d: result %+v, error %v", zone, result, err)
		}
		key := zoneRegister(zone, 0x06)
		checkFrames(t, wire.sentFrames()[before:], writeFrameBytes(key, 0, 0), readFrame(key))
	}
}

// Cases of one family whose controller states the same limits share a session:
// they differ only in the request and in what the controller does with the
// write.
func TestSetDHWTemperatureThroughHost(t *testing.T) {
	key := settingRegister{1, 0, 4}
	// The limit table describes the hot-water target at instance 0xff.
	described := settingRegister{1, 0xff, 4}
	type temperatureCase struct {
		name, kelvin string
		celsius      float32
		effect       string
		outcome      operation.Outcome
	}
	within := temperatureCase{name: "within limits", kelvin: "32815", celsius: 55, outcome: operation.OutcomeApplied}
	for _, shared := range []struct {
		family string
		stated bool
		cases  []temperatureCase
	}{
		{"controller-700", true, []temperatureCase{within}},
		{"controller-720", true, []temperatureCase{
			// These leave the setpoint at its starting value.
			{name: "below the limits", kelvin: "30715", celsius: 34, effect: "refused"},
			{name: "above the limits", kelvin: "33915", celsius: 66, effect: "refused"},
			{name: "unchanged", kelvin: "32815", celsius: 55, effect: "unchanged", outcome: operation.OutcomeConflict},
			{name: "rejected", kelvin: "32815", celsius: 55, effect: "rejected", outcome: operation.OutcomeNoEffect},
			within,
		}},
		{"controller-720", true, []temperatureCase{
			{name: "at the maximum", kelvin: "33815", celsius: 65, outcome: operation.OutcomeApplied},
		}},
		{"controller-720", false, []temperatureCase{
			{name: "without stated limits", kelvin: "35315", celsius: 80, outcome: operation.OutcomeApplied},
		}},
	} {
		name := shared.family
		if len(shared.cases) == 1 {
			name += " " + shared.cases[0].name
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			controller := newSettingBus()
			initial := controller.values[key]
			if shared.stated {
				controller.ranges[described] = [3]float32{35, 65, 1}
			}
			wire := controller.wire()
			session, _ := startDhwTargetSession(t, ctx, wire, shared.family)
			for _, tc := range shared.cases {
				t.Run(tc.name, func(t *testing.T) {
					wire.mu.Lock()
					start := controller.values[key]
					controller.effect, controller.nack = nil, settingRegister{}
					switch tc.effect {
					case "unchanged":
						controller.effect = func(*settingBus, settingRegister, []byte) {}
					case "rejected":
						controller.nack = key
					}
					wire.mu.Unlock()
					if !bytes.Equal(start, initial) {
						t.Fatalf("initial setpoint register %x, want %x", start, initial)
					}
					request, route := settingRequest(t, ctx, session, "thermal.operation.set_dhw_temperature", -1,
						quantityField("thermal.setpoint.dhw_temperature_setpoint", "unit.kelvin", tc.kelvin, -2))
					if (route.Limits != nil) != shared.stated {
						t.Fatalf("route limits %+v, stated %t", route.Limits, shared.stated)
					}
					before := len(wire.sentFrames())
					result, err := session.ScopedOperations().Invoke(ctx, request)
					frames := wire.sentFrames()[before:]
					if tc.effect == "refused" {
						if err != nil || result.Delivery == operation.DeliverySent || result.KernelOutcome == operation.OutcomeApplied || len(frames) != 0 {
							t.Fatalf("refusal %+v, error %v, frames %x", result, err, frames)
						}
						return
					}
					if err != nil || result.KernelOutcome != tc.outcome || result.Delivery != operation.DeliverySent {
						t.Fatalf("result %+v, error %v, frames %x", result, err, frames)
					}
					write := writeFrameBytes(key, float32Bytes(tc.celsius)...)
					if tc.effect == "rejected" {
						checkFrames(t, writeFramesOf(frames), write)
						return
					}
					checkFrames(t, frames, write, readFrame(key))
					shown := tc.kelvin
					if tc.effect == "unchanged" {
						shown = "31815"
					}
					if got, want := factText(t, ctx, session, "thermal.setpoint.dhw_temperature_setpoint"), []string{shown + "e-2 unit.kelvin"}; !slices.Equal(got, want) {
						t.Fatalf("setpoint fact %v, want %v", got, want)
					}
					if tc.effect == "" {
						native := nativeWrites(t, shared.family, "ebusreg.operation.dhw_temperature_setpoint",
							fmt.Sprintf(`{"value":"%se-2"}`, tc.kelvin))
						checkFrames(t, writeFramesOf(frames), native...)
					}
				})
			}
		})
	}
}

// The capability of the hot-water target records the observed value, so each
// change of the value, requested or polled, publishes its next revision.
func TestSetDHWTemperaturePublishesSuccessiveValues(t *testing.T) {
	t.Parallel()
	key := settingRegister{1, 0, 4}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	controller := newSettingBus()
	wire := controller.wire()
	session, poller := startDhwTargetSession(t, ctx, wire, "controller-720")
	cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	shows := func(kelvin string) {
		t.Helper()
		var err error
		cut, err = session.SemanticInput().Capture(ctx, semdriver.Filter{})
		if err != nil {
			t.Fatal(err)
		}
		if got, want := capturedFactText(cut, "thermal.setpoint.dhw_temperature_setpoint"), []string{kelvin + "e-2 unit.kelvin"}; !slices.Equal(got, want) {
			t.Fatalf("setpoint fact %v, want %v", got, want)
		}
	}
	set := func(kelvin string) {
		t.Helper()
		// The same committed cut supplies the preceding assertion and
		// the revisions for the next write.
		request, _ := settingRequestFromCut(t, cut, "thermal.operation.set_dhw_temperature", -1,
			quantityField("thermal.setpoint.dhw_temperature_setpoint", "unit.kelvin", kelvin, -2))
		result, err := session.ScopedOperations().Invoke(ctx, request)
		if err != nil || result.KernelOutcome != operation.OutcomeApplied {
			t.Fatalf("set %s: result %+v, error %v", kelvin, result, err)
		}
		shows(kelvin)
	}
	// The controller's own panel changes the register, and a poll reads it.
	poll := func(celsius float32, kelvin string) {
		t.Helper()
		controller.values[key] = float32Bytes(celsius)
		poller.readB524ValueWithMaxAge(ctx, localDHW.opcode, localDHW.group, dhwInstance, dhwTargetTemp, 0)
		if published, err := poller.publishThermalGraph(); !published || err != nil {
			t.Fatalf("publish %s: published %t, error %v", kelvin, published, err)
		}
		shows(kelvin)
	}
	set("32815")
	set("33015")
	set("31815")
	poll(50, "32315")
	poll(52, "32515")
	poll(45, "31815")
	set("32815")
}

// Every setting is bound to one owner: a request that names another generation,
// source epoch or binding, and a controller replaced by one with another serial
// number, send nothing.
func TestSettingsRefuseAnotherOwner(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	wire := newSettingBus(selectedZone).wire()
	session, poller := startSettingOwner(t, ctx, wire, "controller-720", selectedZone)
	check := func(t *testing.T, name string, attempt semdriver.OperationRequest) {
		t.Helper()
		before := len(wire.sentFrames())
		result, err := session.ScopedOperations().Invoke(ctx, attempt)
		if result.KernelOutcome == operation.OutcomeApplied || result.Delivery == operation.DeliverySent || len(wire.sentFrames()) != before {
			t.Fatalf("%s: result %+v, error %v, frames %x", name, result, err, wire.sentFrames()[before:])
		}
	}
	settings := []struct {
		operation semreg.DefinitionID
		argument  semreg.TypedField
	}{
		{"thermal.operation.set_dhw_temperature", quantityField("thermal.setpoint.dhw_temperature_setpoint", "unit.kelvin", "32815", -2)},
		{"thermal.operation.set_zone_mode", symbolField("thermal.mode.zone", "off")},
		{"thermal.operation.set_hold", symbolField("thermal.hold.state", "off")},
	}
	for _, tc := range settings {
		t.Run(string(tc.operation), func(t *testing.T) {
			request, _ := settingRequest(t, ctx, session, tc.operation, -1, tc.argument)
			generation, epoch, binding := request, request, request
			generation.ExpectedDriverGeneration = "999"
			epoch.ExpectedSourceEpochID = "epoch.other"
			binding.BindingID = "binding.other"
			check(t, "generation", generation)
			check(t, "source epoch", epoch)
			check(t, "binding", binding)
		})
	}
	// Current requests, so that only the replaced controller can refuse them.
	current := make([]semdriver.OperationRequest, len(settings))
	for index, tc := range settings {
		request, _ := settingRequest(t, ctx, session, tc.operation, -1, tc.argument)
		current[index] = request
	}
	poller.reg.Register(registry.DeviceInfo{Address: zoneTestTarget, Manufacturer: "Vaillant", DeviceID: "controller-720", SerialNumber: "synthetic-replacement"})
	for index, tc := range settings {
		t.Run(string(tc.operation)+"/controller serial", func(t *testing.T) {
			check(t, "controller serial", current[index])
		})
	}
}
