package owner

import (
	"context"
	"errors"
	"fmt"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/productids"
	"strings"
	"testing"
)

// Each case varies one input of the condition. Inputs and the production
// mutation each one catches:
//   - heat-pump identity, device-ID family (EHP, HMU, VWL, VWS, VWZ): a family
//     dropped from or misspelt in heatPumpDeviceIDFamilies;
//   - heat-pump identity, catalog role: the catalog-role branch removed,
//     the manufacturer or catalog-availability check removed, or a role other
//     than "Heat Pump" accepted;
//   - unknown identity: any identity treated as heat-pump class;
//   - boiler-class identity: boiler precedence in the predicate removed;
//   - B524 root (controller): the root check removed;
//   - boiler-class heat source (boiler address): the boiler check removed;
//   - root discovered earlier: the controllerEverDiscovered guard removed;
//   - regulator capability PRESENT: the capability guard removed;
//   - routing address: the lowest heat-pump-class address not reported;
//   - serial number: a heat pump that can root the thermal graph still
//     reported, or one without a serial number not reported.
//
// rooted is the graph root of the listed pumps. It is the observable of the
// cases whose pump has a serial number.
func TestVaillantOwnerHeatSourcePathReasonCondition(t *testing.T) {
	heatPumpSerial := controllerlessSerial(controllerlessCatalogPart(t, "Heat Pump"))
	boilerSerial := controllerlessSerial(controllerlessCatalogPart(t, "Boiler"))
	vaillant := func(address byte, deviceID, serial string) registry.DeviceInfo {
		return registry.DeviceInfo{Address: address, Manufacturer: "Vaillant", DeviceID: deviceID, SerialNumber: serial}
	}
	for _, tc := range []struct {
		name           string
		devices        []registry.DeviceInfo
		controller     byte
		boilerAddress  byte
		everDiscovered bool
		capability     productids.ControllerCapability
		catalogErr     error
		wantAddress    byte // 0: no reason
		rooted         bool
	}{
		{name: "device-ID family EHP", devices: []registry.DeviceInfo{vaillant(0x08, "EHP00", "")}, wantAddress: 0x08},
		{name: "device-ID family HMU", devices: []registry.DeviceInfo{vaillant(0x08, "HMU00", "")}, wantAddress: 0x08},
		{name: "device-ID family VWL", devices: []registry.DeviceInfo{vaillant(0x08, "VWL00", "")}, wantAddress: 0x08},
		{name: "device-ID family VWS", devices: []registry.DeviceInfo{vaillant(0x08, "VWS00", "")}, wantAddress: 0x08},
		{name: "device-ID family VWZ", devices: []registry.DeviceInfo{vaillant(0x76, "VWZIO", "")}, wantAddress: 0x76},
		{name: "lowest heat-pump-class address", devices: []registry.DeviceInfo{vaillant(0x76, "VWZIO", ""), vaillant(0x08, "HMU00", "")}, wantAddress: 0x08},
		{name: "device-ID family without the catalog", devices: []registry.DeviceInfo{vaillant(0x08, "EHP00", "")}, catalogErr: errors.New("synthetic"), wantAddress: 0x08},
		{name: "catalog role heat pump", devices: []registry.DeviceInfo{vaillant(0x08, "XYZ00", heatPumpSerial)}, rooted: true},
		{name: "device-ID family with a serial", devices: []registry.DeviceInfo{vaillant(0x08, "EHP00", heatPumpSerial)}, rooted: true},
		{name: "one of two heat pumps has a serial", devices: []registry.DeviceInfo{vaillant(0x08, "HMU00", ""), vaillant(0x76, "VWZIO", heatPumpSerial)}, rooted: true},
		{name: "catalog role heat pump, catalog unavailable", devices: []registry.DeviceInfo{vaillant(0x08, "XYZ00", heatPumpSerial)}, catalogErr: errors.New("synthetic")},
		{name: "catalog role heat pump, other manufacturer", devices: []registry.DeviceInfo{{Address: 0x08, Manufacturer: "Other", DeviceID: "XYZ00", SerialNumber: heatPumpSerial}}},
		{name: "catalog role boiler, unknown device ID", devices: []registry.DeviceInfo{vaillant(0x08, "XYZ00", boilerSerial)}},
		{name: "unknown identity", devices: []registry.DeviceInfo{vaillant(0x08, "XYZ00", "")}},
		{name: "boiler-class device ID with a heat-pump part", devices: []registry.DeviceInfo{vaillant(0x08, "BAI00", heatPumpSerial)}},
		{name: "empty inventory"},
		{name: "B524 root", devices: []registry.DeviceInfo{vaillant(0x08, "EHP00", heatPumpSerial)}, controller: 0x15},
		{name: "boiler-class heat source", devices: []registry.DeviceInfo{vaillant(0x08, "EHP00", heatPumpSerial)}, boilerAddress: 0x1F},
		{name: "root discovered earlier", devices: []registry.DeviceInfo{vaillant(0x08, "EHP00", heatPumpSerial)}, everDiscovered: true},
		{name: "regulator capability present", devices: []registry.DeviceInfo{vaillant(0x08, "EHP00", heatPumpSerial)}, capability: productids.ControllerPresent},
		{name: "regulator capability none", devices: []registry.DeviceInfo{vaillant(0x08, "EHP00", "")}, capability: productids.ControllerNone, wantAddress: 0x08},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newHeatSourcePathPoller(t, tc.devices...)
			p.catalogErr = tc.catalogErr
			p.controller, p.boilerAddress = tc.controller, tc.boilerAddress
			p.controllerEverDiscovered, p.regulatorCapability = tc.everDiscovered, tc.capability
			lines := captureHeatSourcePathLog(t, p.refreshHeatSourcePathReason)

			wantReason, wantLines := "", []string(nil)
			if tc.wantAddress != 0 {
				wantReason = semanticStartupReasonNoSupportedHeatSourcePath
				wantLines = []string{fmt.Sprintf(heatSourcePathSetLine, tc.wantAddress)}
			}
			if got := publishedProvider(p).StartupReason(); got != wantReason {
				t.Errorf("StartupReason() = %q; want %q", got, wantReason)
			}
			if strings.Join(lines, "\n") != strings.Join(wantLines, "\n") {
				t.Errorf("log lines = %q; want %q", lines, wantLines)
			}
			if tc.controller == 0 && tc.boilerAddress == 0 && !tc.everDiscovered && tc.capability != productids.ControllerPresent {
				if got := heat.PumpRooted(heat.Statement{HeatPumps: p.heatPumps(p.catalog, p.catalogErr)}); got != tc.rooted {
					t.Errorf("heat pump roots the graph = %t; want %t", got, tc.rooted)
				}
			}
			if got := publishedProvider(p).StartupPhase(); got != semanticStartupPhaseBootInit {
				t.Errorf("phase = %s; want BOOT_INIT (the reason is not a phase)", got)
			}
			// A second evaluation of an unchanged state logs nothing.
			if again := captureHeatSourcePathLog(t, p.refreshHeatSourcePathReason); len(again) != 0 {
				t.Errorf("repeated evaluation logged %q; want nothing", again)
			}
		})
	}
}

// The reason follows the discovery passes: set by a pass without a root,
// cleared by a pass that adopts the heat-pump-class unit as root (root
// discovery is unchanged and still probes the heat-source address), and kept
// clear afterwards because a root was discovered once.
func TestVaillantOwnerHeatSourcePathReasonFollowsDiscoveryPasses(t *testing.T) {
	p := newHeatSourcePathPoller(t, registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant", DeviceID: "EHP00"})
	rootAt := byte(0)
	p.b524ProbeFn = func(_ context.Context, target, _, _, _ byte, _ uint16) bool { return rootAt != 0 && target == rootAt }

	lines := captureHeatSourcePathLog(t, func() { p.refreshDiscovery(context.Background()) })
	if got := publishedProvider(p).StartupReason(); got != semanticStartupReasonNoSupportedHeatSourcePath {
		t.Fatalf("StartupReason() after a pass without a root = %q; want the reason", got)
	}
	if want := []string{"semantic_startup_reason reason=no_supported_heat_source_path state=set heat_source=0x08"}; strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("log lines = %q; want %q", lines, want)
	}

	// The heat-pump-class unit answers the root probe coherently. The startup
	// priming of a first root (a wall-clock retry budget) is not under test.
	rootAt = 0x08
	p.mu.Lock()
	p.startupSemanticPrimed = true
	p.mu.Unlock()
	lines = captureHeatSourcePathLog(t, func() { p.refreshDiscovery(context.Background()) })
	p.mu.Lock()
	controller := p.controller
	p.mu.Unlock()
	if controller != 0x08 {
		t.Fatalf("controller = 0x%02x; want the heat-pump-class unit adopted as root at 0x08", controller)
	}
	if got := publishedProvider(p).StartupReason(); got != "" {
		t.Fatalf("StartupReason() with a root = %q; want empty", got)
	}
	if want := []string{"semantic_startup_reason reason=no_supported_heat_source_path state=cleared controller=0x08 boiler=0x00"}; strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("log lines = %q; want %q", lines, want)
	}

	// The root stops answering: a failing read, not a bus without a path.
	rootAt = 0
	lines = captureHeatSourcePathLog(t, func() { p.refreshDiscovery(context.Background()) })
	if got := publishedProvider(p).StartupReason(); got != "" || len(lines) != 0 {
		t.Fatalf("after losing a discovered root: StartupReason() = %q, log %q; want empty and no line", got, lines)
	}
}

// A boiler-class heat source that appears later clears the reason on the
// registry-only boiler refresh of the state and configuration ticks.
func TestVaillantOwnerHeatSourcePathReasonClearedByBoilerClassHeatSource(t *testing.T) {
	p := newHeatSourcePathPoller(t, registry.DeviceInfo{Address: 0x76, Manufacturer: "Vaillant", DeviceID: "VWZIO"})
	p.refreshBoilerAddress(context.Background())
	if got := publishedProvider(p).StartupReason(); got != semanticStartupReasonNoSupportedHeatSourcePath {
		t.Fatalf("StartupReason() = %q; want the reason", got)
	}
	p.reg.Register(registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant", DeviceID: "BAI00"})
	lines := captureHeatSourcePathLog(t, func() { p.refreshBoilerAddress(context.Background()) })
	if got := publishedProvider(p).StartupReason(); got != "" {
		t.Fatalf("StartupReason() with a boiler-class heat source = %q; want empty", got)
	}
	if want := []string{"semantic_startup_reason reason=no_supported_heat_source_path state=cleared controller=0x00 boiler=0x08"}; strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("log lines = %q; want %q", lines, want)
	}
}

// The serial number of the heat pump arrives after the first evaluation: the
// pump can then root the thermal graph and the reason is cleared.
func TestVaillantOwnerHeatSourcePathReasonClearedByHeatPumpSerial(t *testing.T) {
	p := newHeatSourcePathPoller(t, registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant", DeviceID: "EHP00"})
	p.refreshRegulatorCapability(context.Background())
	if got := publishedProvider(p).StartupReason(); got != semanticStartupReasonNoSupportedHeatSourcePath {
		t.Fatalf("StartupReason() without a serial = %q; want the reason", got)
	}
	p.reg.Register(registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant", DeviceID: "EHP00",
		SerialNumber: controllerlessSerial(controllerlessCatalogPart(t, "Heat Pump"))})
	p.refreshRegulatorCapability(context.Background())
	if got := publishedProvider(p).StartupReason(); got != "" {
		t.Fatalf("StartupReason() with a serial = %q; want empty", got)
	}
}

// A registry entry enriched with a serial the catalog classifies as a
// controller clears the reason at the next regulator capability recheck, with
// an unchanged device count (no discovery pass is queued). Mutation caught:
// the reason evaluation removed from refreshRegulatorCapability.
func TestVaillantOwnerHeatSourcePathReasonClearedByCapabilityRecheck(t *testing.T) {
	regulatorSerial := controllerlessSerial(controllerlessCatalogPartWith(t, "Regulator", productids.ControllerPresent))
	p := newHeatSourcePathPoller(t,
		registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant", DeviceID: "EHP00"},
		registry.DeviceInfo{Address: 0x15, Manufacturer: "Vaillant", DeviceID: "BASV"},
	)
	p.refreshRegulatorCapability(context.Background())
	if got := publishedProvider(p).StartupReason(); got != semanticStartupReasonNoSupportedHeatSourcePath {
		t.Fatalf("StartupReason() before enrichment = %q; want the reason", got)
	}
	p.reg.Register(registry.DeviceInfo{Address: 0x15, Manufacturer: "Vaillant", DeviceID: "BASV", SerialNumber: regulatorSerial})
	p.refreshRegulatorCapability(context.Background())
	if got := publishedProvider(p).StartupReason(); got != "" {
		t.Fatalf("StartupReason() after a controller serial = %q; want empty", got)
	}
}
