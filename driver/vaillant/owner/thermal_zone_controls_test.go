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

func TestSetZoneModeThroughHost(t *testing.T) {
	for _, family := range []string{"controller-700", "controller-720"} {
		for _, tc := range []struct {
			token, effect string
			start, code   byte
			outcome       operation.Outcome
			shows         []string
		}{
			{"off", "matching", 1, 0, operation.OutcomeApplied, []string{"off"}},
			{"auto", "matching", 0, 1, operation.OutcomeApplied, []string{"auto"}},
			{"off", "unchanged", 1, 0, operation.OutcomeConflict, []string{"auto"}},
			{"off", "missing", 1, 0, operation.OutcomeIndeterminate, []string{"auto"}},
		} {
			t.Run(fmt.Sprintf("%s/%s/%s/from-%d", family, tc.token, tc.effect, tc.start), func(t *testing.T) {
				t.Parallel()
				ctx, cancel := context.WithCancel(context.Background())
				t.Cleanup(cancel)
				key := zoneRegister(selectedZone, 0x06)
				controller := newSettingBus(selectedZone)
				controller.values[key] = []byte{tc.start, 0}
				controller.effect = func(b *settingBus, written settingRegister, payload []byte) {
					switch tc.effect {
					case "matching":
						b.values[written] = payload
					case "missing":
						delete(b.values, written)
					}
				}
				wire := controller.wire()
				session := startSettingSession(t, ctx, wire, family, selectedZone)
				request, route := settingRequest(t, ctx, session, "thermal.operation.set_zone_mode", -1, symbolField("thermal.mode.zone", tc.token))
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
				if got := factText(t, ctx, session, "thermal.mode.zone"); !slices.Equal(got, tc.shows) {
					t.Fatalf("mode fact %v, want %v", got, tc.shows)
				}
				if tc.effect == "matching" {
					native := nativeWrites(t, family, "set_zone_config",
						fmt.Sprintf(`{"index":%d,"field":"heating_zone_operating_mode","value":%q}`, selectedZone, tc.token))
					checkFrames(t, writeFramesOf(frames), native...)
				}
			})
		}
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
			session := startSettingSession(t, ctx, controller.wire(), tc.family, selectedZone)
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
			session := startSettingSession(t, ctx, wire, family, selectedZone)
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
	session := startSettingSession(t, ctx, wire, "controller-720", selectedZone, otherZone)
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

func TestSetDHWTemperatureThroughHost(t *testing.T) {
	key := settingRegister{1, 0, 4}
	// The limit table describes the hot-water target at instance 0xff.
	described := settingRegister{1, 0xff, 4}
	for _, family := range []string{"controller-700", "controller-720"} {
		for _, tc := range []struct {
			name, kelvin string
			celsius      float32
			stated       bool
			effect       string
			outcome      operation.Outcome
		}{
			{name: "within limits", kelvin: "32815", celsius: 55, stated: true, outcome: operation.OutcomeApplied},
			{name: "at the maximum", kelvin: "33815", celsius: 65, stated: true, outcome: operation.OutcomeApplied},
			{name: "without stated limits", kelvin: "35315", celsius: 80, outcome: operation.OutcomeApplied},
			{name: "unchanged", kelvin: "32815", celsius: 55, stated: true, effect: "unchanged", outcome: operation.OutcomeConflict},
			{name: "rejected", kelvin: "32815", celsius: 55, stated: true, effect: "rejected", outcome: operation.OutcomeNoEffect},
			{name: "below the limits", kelvin: "30715", celsius: 34, stated: true, effect: "refused"},
			{name: "above the limits", kelvin: "33915", celsius: 66, stated: true, effect: "refused"},
		} {
			if family == "controller-700" && tc.name != "within limits" {
				continue
			}
			t.Run(family+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				ctx, cancel := context.WithCancel(context.Background())
				t.Cleanup(cancel)
				controller := newSettingBus(selectedZone)
				if tc.stated {
					controller.ranges[described] = [3]float32{35, 65, 1}
				}
				switch tc.effect {
				case "unchanged":
					controller.effect = func(*settingBus, settingRegister, []byte) {}
				case "rejected":
					controller.nack = key
				}
				wire := controller.wire()
				session := startSettingSession(t, ctx, wire, family, selectedZone)
				request, route := settingRequest(t, ctx, session, "thermal.operation.set_dhw_temperature", -1,
					quantityField("thermal.setpoint.dhw_temperature_setpoint", "unit.kelvin", tc.kelvin, -2))
				if (route.Limits != nil) != tc.stated {
					t.Fatalf("route limits %+v, stated %t", route.Limits, tc.stated)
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
					native := nativeWrites(t, family, "ebusreg.operation.dhw_temperature_setpoint",
						fmt.Sprintf(`{"value":"%se-2"}`, tc.kelvin))
					checkFrames(t, writeFramesOf(frames), native...)
				}
			})
		}
	}
}

// The capability of the hot-water target records the observed value, so each
// change of the value, requested or polled, publishes its next revision.
func TestSetDHWTemperaturePublishesSuccessiveValues(t *testing.T) {
	t.Parallel()
	key := settingRegister{1, 0, 4}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	controller := newSettingBus(selectedZone)
	wire := controller.wire()
	session, poller := startSettingOwner(t, ctx, wire, "controller-720", selectedZone)
	shows := func(kelvin string) {
		t.Helper()
		if got, want := factText(t, ctx, session, "thermal.setpoint.dhw_temperature_setpoint"), []string{kelvin + "e-2 unit.kelvin"}; !slices.Equal(got, want) {
			t.Fatalf("setpoint fact %v, want %v", got, want)
		}
	}
	set := func(kelvin string) {
		t.Helper()
		request, _ := settingRequest(t, ctx, session, "thermal.operation.set_dhw_temperature", -1,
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
	for _, tc := range []struct {
		operation semreg.DefinitionID
		argument  semreg.TypedField
	}{
		{"thermal.operation.set_dhw_temperature", quantityField("thermal.setpoint.dhw_temperature_setpoint", "unit.kelvin", "32815", -2)},
		{"thermal.operation.set_zone_mode", symbolField("thermal.mode.zone", "off")},
		{"thermal.operation.set_hold", symbolField("thermal.hold.state", "off")},
	} {
		t.Run(string(tc.operation), func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			wire := newSettingBus(selectedZone).wire()
			session, poller := startSettingOwner(t, ctx, wire, "controller-720", selectedZone)
			request, _ := settingRequest(t, ctx, session, tc.operation, -1, tc.argument)
			denied := map[string]semdriver.OperationRequest{}
			generation, epoch, binding := request, request, request
			generation.ExpectedDriverGeneration = "999"
			epoch.ExpectedSourceEpochID = "epoch.other"
			binding.BindingID = "binding.other"
			denied["generation"], denied["source epoch"], denied["binding"] = generation, epoch, binding
			check := func(name string, attempt semdriver.OperationRequest) {
				before := len(wire.sentFrames())
				result, err := session.ScopedOperations().Invoke(ctx, attempt)
				if result.KernelOutcome == operation.OutcomeApplied || result.Delivery == operation.DeliverySent || len(wire.sentFrames()) != before {
					t.Fatalf("%s: result %+v, error %v, frames %x", name, result, err, wire.sentFrames()[before:])
				}
			}
			for name, attempt := range denied {
				check(name, attempt)
			}
			poller.reg.Register(registry.DeviceInfo{Address: zoneTestTarget, Manufacturer: "Vaillant", DeviceID: "controller-720", SerialNumber: "synthetic-replacement"})
			check("controller serial", request)
		})
	}
}
