package heat

import (
	"context"
	"testing"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

// Root inputs, and the production mutation each case catches:
//   - pump serial: the lowest usable one anchors the root. Taking the first
//     listed pump, or keeping an unusable serial, roots another resource.
//   - ControllerPresent: a controller, with or without a usable serial, keeps
//     a heat pump from being the root.
//   - ControllerMissing: a controller that stopped answering keeps it too.
//     Ignoring it re-roots a system with a controller.
//   - GeneratorPresent: a boiler, with or without a usable serial, keeps it
//     too. Ignoring it re-roots a system with a boiler.
//   - GeneratorSerial: the boiler root keeps the identity of that serial.
func TestHeatPumpRootsTheGraphOnlyWithoutControllerAndBoiler(t *testing.T) {
	pumps := []Pump{{Serial: "pump-b"}, {Serial: ""}, {Serial: "bad\nserial"}, {Serial: "pump-a"}}
	pumpRoot := testID("generator", "", "pump-a")
	for _, tc := range []struct {
		name      string
		statement Statement
		root      semreg.ResourceID
		rooted    bool
	}{
		{name: "heat pump alone", statement: Statement{HeatPumps: pumps}, root: pumpRoot, rooted: true},
		{name: "no usable serial", statement: Statement{HeatPumps: pumps[1:3]}},
		{name: "controller", statement: Statement{ControllerPresent: true, ControllerSerial: "serial-alpha", HeatPumps: pumps},
			root: testID("controller", "", "serial-alpha")},
		{name: "controller without serial", statement: Statement{ControllerPresent: true, HeatPumps: pumps}},
		{name: "controller missing", statement: Statement{ControllerMissing: true, HeatPumps: pumps}},
		{name: "boiler", statement: Statement{GeneratorPresent: true, GeneratorSerial: "generator-serial", HeatPumps: pumps},
			root: testID("generator", "", "generator-serial")},
		{name: "boiler without serial", statement: Statement{GeneratorPresent: true, HeatPumps: pumps}},
		{name: "controller missing beside a boiler", statement: Statement{ControllerMissing: true, GeneratorPresent: true,
			GeneratorSerial: "generator-serial", HeatPumps: pumps}, root: testID("generator", "", "generator-serial")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := chooseRoot(tc.statement); got.ok != (tc.root != "") || got.ok && resourceID(got.role, "", got.slot) != tc.root {
				t.Fatalf("root = %+v, want %q", got, tc.root)
			}
			if got := PumpRooted(tc.statement); got != tc.rooted {
				t.Fatalf("PumpRooted = %t", got)
			}
		})
	}
}

func TestHeatPumpRootIsAHeatGeneratorButNotABoiler(t *testing.T) {
	statement := Statement{HeatPumps: []Pump{{Serial: "pump-b"}, {Serial: "pump-a"}}}
	publisher, session := &Publisher{}, &recordingSession{}
	if err := publisher.Publish(context.Background(), session, statement); err != nil {
		t.Fatal(err)
	}
	resources := resourcesByID(t, session.staged[len(session.staged)-1])
	root := testID("generator", "", "pump-a")
	parent := string(root)
	want := map[semreg.ResourceID]semreg.DefinitionID{
		root:                                     "resource.heat_generator",
		testID("system", parent, testSlot(0, 0)): "resource.thermal_system",
		testID("refrigerant", parent, "refrigerant/pump-a"): "resource.refrigerant_circuit",
		testID("compressor", parent, "compressor/pump-a"):   "resource.compressor",
		testID("refrigerant", parent, "refrigerant/pump-b"): "resource.refrigerant_circuit",
		testID("compressor", parent, "compressor/pump-b"):   "resource.compressor",
	}
	if len(resources) != len(want) {
		t.Fatalf("resources %+v", resources)
	}
	for id, kind := range want {
		if resources[id].Kind != kind {
			t.Errorf("resource %s = %+v, want %s", id, resources[id], kind)
		}
	}
	if published := publisher.PublishedResources(); published.Boiler != "" || published.System == "" {
		t.Fatalf("published %+v", published)
	}
	for _, controller := range []bool{true, false} {
		if id, kind, ok := DeviceResource(statement, controller); ok {
			t.Errorf("DeviceResource(controller=%t) = %s %s", controller, id, kind)
		}
	}
}
