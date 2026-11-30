package native

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/nativepoints"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

func TestNativeScope(t *testing.T) {
	if len(strings.Fields(scopeController)) != 403 || len(strings.Fields(scopeBoiler)) != 13 || len(strings.Fields(scopeHeatPump)) != 56 {
		t.Fatal("incomplete Vaillant selector inventory")
	}
	instances := make(map[RegisterGroup][]byte)
	for _, op := range []byte{2, 6} {
		for group := byte(0); group <= 0x0f; group++ {
			instances[RegisterGroup{op, group}] = []byte{1}
		}
	}
	nativeOnly := strings.Fields("0200009F 020000A0 02080005 02080006 02010006 0201000F 0203001B 02030002")
	assertNativeScopeBindings(t, nativeOnly)
	all := make(map[string]bool)
	for _, family := range []string{"controller-700", "controller-720"} {
		seen := make(map[string]RegisterRead)
		for _, read := range RegisterSweep(nativepoints.DeviceClassController, family, instances, nil) {
			key := read.Selector
			selector := fmt.Sprintf("%02X%02X%04X", key.Opcode, key.Group, key.Register)
			seen[selector] = read
			all[selector] = true
		}
		for _, key := range nativeOnly {
			if row := seen[key]; row.Name == "" {
				t.Errorf("%s %s native-only row = %+v", family, key, row)
			}
		}
	}
	for _, key := range strings.Fields(scopeController) {
		if !all[key] {
			t.Errorf("B524 missing %s", key)
		}
	}
	assertB509Scope(t, scopeBoiler, []nativepoints.DeviceClass{nativepoints.DeviceClassBoiler})
	assertB509Scope(t, scopeHeatPump, []nativepoints.DeviceClass{nativepoints.DeviceClassHeatPump, nativepoints.DeviceClassHeatPumpInterfaceUnit})

	profile := requireVendor(t, "0x19", "wolf")
	observation, matched, err := profile.Observe(protocol.Frame{Primary: 5, Secondary: 7, Data: []byte{0xaa, 42}})
	if err != nil || !matched || len(observation.Raw) != 2 || observation.Raw[1] != 42 || observation.Value == nil {
		t.Fatalf("Wolf 0507 = %+v, %v, %v", observation, matched, err)
	}
	if err := PublishVendorBinding(observation, true, func(semreg.DefinitionID, float64) error {
		t.Fatal("Wolf 0507 emitted an unscaled binding")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func assertB509Scope(t *testing.T, scope string, classes []nativepoints.DeviceClass) {
	t.Helper()
	seen := make(map[string]bool)
	for _, class := range classes {
		for _, read := range RegisterSweep(class, "", nil, nil) {
			payload := read.Request(0, 0).Data
			if read.Selector.Opcode == 0x0d {
				payload = payload[1:]
			}
			seen[fmt.Sprintf("%X", payload)] = true
		}
	}
	for _, key := range strings.Fields(scope) {
		if !seen[key] {
			t.Errorf("B509 %v missing %s", classes, key)
		}
	}
}

func assertNativeScopeBindings(t *testing.T, selectors []string) {
	t.Helper()
	codes := make(map[string]string)
	feeds := slices.Concat(heat.SystemFeeds(), heat.DhwFeeds(), heat.ZoneFeeds(), heat.CircuitFeeds(), heat.OverrunFeeds())
	for _, feed := range feeds {
		selector := fmt.Sprintf("02%02X%04X", feed.Group, feed.Register)
		if !slices.Contains(selectors, selector) {
			continue
		}
		if feed.Element != "" {
			t.Errorf("%s unexpectedly binds %s", selector, feed.Element)
		}
		for family, values := range feed.Codes {
			for _, value := range values {
				if value.Element != "" {
					codes[fmt.Sprintf("%s/%s/%d", selector, family, value.Value)] = value.Element
				}
			}
		}
	}
	// These independently established overrun bindings predate the native sweep.
	expected := map[string]string{
		"0203001B/controller-700/3":  "thermal.overrun.party",
		"0203001B/controller-700/10": "thermal.overrun.hvac_system_off",
		"0203001B/controller-720/10": "thermal.overrun.hvac_system_off",
		"0201000F/controller-700/3":  "thermal.overrun.party",
		"0201000F/controller-700/9":  "thermal.overrun.one_time_dhw",
		"0201000F/controller-700/10": "thermal.overrun.hvac_system_off",
		"0201000F/controller-720/3":  "thermal.overrun.party",
		"0201000F/controller-720/9":  "thermal.overrun.one_time_dhw",
		"0201000F/controller-720/10": "thermal.overrun.hvac_system_off",
	}
	if !maps.Equal(codes, expected) {
		t.Errorf("native-only selector bindings = %v, want existing bindings %v", codes, expected)
	}
}
