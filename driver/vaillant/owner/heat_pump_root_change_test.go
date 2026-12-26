package owner

import (
	"context"
	"testing"

	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

// A heat-pump-rooted tree is current only while its heat pump is the root. Each
// case changes the root, within one epoch or across a host restart, and names
// the number of current refrigerant circuits of the new graph.
func TestHeatPumpTreeIsWithdrawnWhenTheRootChanges(t *testing.T) {
	boiler := func(p *vaillantSemanticPoller) {
		p.reg.Register(registry.DeviceInfo{Address: 0x18, Manufacturer: "Vaillant", DeviceID: "BAI00", SerialNumber: "late-boiler"})
		p.refreshBoilerAddress(context.Background())
	}
	controller := func(p *vaillantSemanticPoller) {
		p.reg.Register(registry.DeviceInfo{Address: 0x15, Manufacturer: "Vaillant", DeviceID: "controller-700", SerialNumber: "late-controller"})
		p.controller, p.controllerEverDiscovered = 0x15, true
	}
	for name, tc := range map[string]struct {
		restart, pumpRoot bool
		change            func(*vaillantSemanticPoller)
		pumps             int
	}{
		"late boiler":               {change: boiler, pumps: 1},
		"late controller":           {change: controller, pumps: 1},
		"boiler after restart":      {restart: true, change: boiler, pumps: 1},
		"controller after restart":  {restart: true, change: controller, pumps: 1},
		"replaced pump and restart": {restart: true, pumpRoot: true, change: replaceHeatPump, pumps: 1},
		"added pump and restart": {restart: true, pumpRoot: true, pumps: 2, change: func(p *vaillantSemanticPoller) {
			p.reg.Register(registry.DeviceInfo{Address: 0x09, Manufacturer: "Vaillant", DeviceID: "HMU00", SerialNumber: "earlier-pump"})
		}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			installation := life.Installation{
				Key: "pump.synthetic", Bridge: "pump.bridge", StateDir: t.TempDir(),
				Instances: []life.InstanceConfig{{Driver: "ebusreg", Instance: "synthetic", Enabled: true}},
			}
			poller, session, host := openHeatPumpHost(t, ctx, installation, nil)
			before := currentResources(captureThermalGraph(t, ctx, session))
			if len(before) != 4 {
				t.Fatalf("pump tree has %d resources, want 4", len(before))
			}
			if tc.restart {
				if err := host.Close(ctx); err != nil {
					t.Fatal(err)
				}
				poller, session, _ = openHeatPumpHost(t, ctx, installation, tc.change)
			} else {
				tc.change(poller)
			}
			// The startup tasks would mark the silent controller as missing.
			if tc.pumpRoot {
				refreshStartupTasks(ctx, poller)
			}
			for range 2 {
				if published, err := poller.publishThermalGraph(); err != nil || !published {
					t.Fatalf("publish the new root: published=%t error=%v", published, err)
				}
			}
			// Controller and boiler startup needs values this bus does not serve.
			if phase := publishedProvider(poller).StartupPhase(); tc.pumpRoot && phase != semanticStartupPhaseLiveReady {
				t.Errorf("phase = %s", phase)
			}

			after := captureThermalGraph(t, ctx, session)
			current := currentResources(after)
			kinds := kindsOf(current)
			for id := range current {
				if _, old := before[id]; old {
					t.Errorf("resource %s of the earlier tree is current", id)
				}
			}
			if kinds["resource.thermal_system"] != 1 || kinds["resource.refrigerant_circuit"] != tc.pumps || kinds["resource.compressor"] != tc.pumps {
				t.Errorf("current resources = %v", kinds)
			}
			for _, envelope := range after.Facts {
				for _, candidate := range envelope.Candidates {
					if id := semreg.ResourceID(*candidate.Key.Dimensions[0].Value.Text); current[id] == "" {
						t.Errorf("fact %s of a resource that is not current", candidate.Key.FactID)
					}
				}
			}
			for _, relation := range after.Relations {
				if current[relation.From] == "" || current[relation.To] == "" {
					t.Errorf("relation of a resource that is not current: %+v", relation)
				}
			}
		})
	}
}

func kindsOf(resources map[semreg.ResourceID]semreg.DefinitionID) map[semreg.DefinitionID]int {
	kinds := make(map[semreg.DefinitionID]int)
	for _, kind := range resources {
		kinds[kind]++
	}
	return kinds
}

func refreshStartupTasks(ctx context.Context, p *vaillantSemanticPoller) {
	for _, task := range p.pollSchedule().initial {
		task.refresh(ctx)
	}
}

func replaceHeatPump(p *vaillantSemanticPoller) {
	p.reg = newTestRegistry(registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant", DeviceID: "HMU00", SerialNumber: "new-pump"})
}

// openHeatPumpHost starts a host on the lone heat pump. A change is applied
// before the first publication of that host.
func openHeatPumpHost(t *testing.T, ctx context.Context, installation life.Installation, change func(*vaillantSemanticPoller)) (*vaillantSemanticPoller, semdriver.Session, *runtime.Runtime) {
	t.Helper()
	bus := &refrigerantBus{replies: map[string]string{evaporatingRequest: "0201a70e000080c0"}}
	poller := newLoneHeatPumpPoller("HMU00", bus, &pumpRecorder{})
	if change != nil {
		change(poller)
	}
	factory := &zoneTestFactory{poller: poller, started: make(chan semdriver.Session, 1), acquire: func(ctx context.Context) {
		if change == nil {
			refreshStartupTasks(ctx, poller)
		}
	}}
	session, host := startThermalTestHost(t, ctx, installation, factory)
	return poller, session, host
}

func currentResources(snapshot semreg.Snapshot) map[semreg.ResourceID]semreg.DefinitionID {
	current := make(map[semreg.ResourceID]semreg.DefinitionID)
	for _, resource := range snapshot.Resources {
		if resource.State == semreg.ResourceCurrent {
			current[resource.ResourceID] = resource.Kind
		}
	}
	return current
}
