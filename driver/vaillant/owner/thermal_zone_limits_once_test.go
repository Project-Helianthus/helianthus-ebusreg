package owner

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestZoneSetpointLimitsAskedOncePerStart(t *testing.T) {
	for _, tc := range []struct {
		name             string
		withoutLimits    bool
		missFirst        bool
		firstDescribed   int
		laterDescribed   int
		firstStartCounts [2]int
	}{
		{name: "answer without description", withoutLimits: true, firstStartCounts: [2]int{1, 1}},
		{name: "first exchange fails", missFirst: true, firstDescribed: 1, laterDescribed: 2, firstStartCounts: [2]int{2, 1}},
		{name: "described immediately", firstDescribed: 2, laterDescribed: 2, firstStartCounts: [2]int{1, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			wire := &zoneWire{respond: zoneLimitsReply(tc.withoutLimits, tc.missFirst)}
			factory := newZoneLimitsTestFactory(ctx, wire)
			factory.poller.configInterval = time.Minute
			installation := life.Installation{
				Key: "thermal.synthetic", Bridge: "thermal.bridge", StateDir: t.TempDir(),
				Instances: []life.InstanceConfig{{Driver: "ebusreg", Instance: "synthetic", Enabled: true}},
			}
			session, host := startThermalTestHost(t, ctx, installation, factory)
			assertZoneLimitsSettings(t, ctx, session, tc.firstDescribed)
			assertZoneDescriptionCounts(t, wire, 1, [2]int{1, 1})
			// An unanswered question is due again; an answered one is not.
			ageZoneDescriptionQuestions(factory.poller, time.Minute)
			for publication := 2; publication <= 3; publication++ {
				publishZoneLimitsGraph(t, factory.poller)
				assertZoneLimitsSettings(t, ctx, session, tc.laterDescribed)
				if tc.missFirst {
					assertZoneDescriptionCounts(t, wire, publication, tc.firstStartCounts)
				}
			}
			assertZoneDescriptionCounts(t, wire, 3, tc.firstStartCounts)
			if err := host.Close(ctx); err != nil {
				t.Fatal(err)
			}
			factory.poller.RegisterThermalPublisher(&heat.Publisher{})
			session, _ = startThermalTestHost(t, ctx, installation, factory)
			restartedCounts := [2]int{tc.firstStartCounts[0] + 1, tc.firstStartCounts[1] + 1}
			assertZoneLimitsSettings(t, ctx, session, tc.laterDescribed)
			assertZoneDescriptionCounts(t, wire, 1, restartedCounts)
			publishZoneLimitsGraph(t, factory.poller)
			assertZoneLimitsSettings(t, ctx, session, tc.laterDescribed)
			assertZoneDescriptionCounts(t, wire, 2, restartedCounts)
		})
	}
}

func newZoneLimitsTestFactory(ctx context.Context, wire *zoneWire) *zoneTestFactory {
	bus := protocol.NewBus(wire, protocol.BusConfig{}, 8)
	bus.Run(ctx)
	poller := &vaillantSemanticPoller{
		reg: newTestRegistry(registry.DeviceInfo{
			Address: zoneTestTarget, Manufacturer: "Vaillant", DeviceID: "controller-700", SerialNumber: "synthetic-controller",
		}),
		controller: zoneTestTarget, source: zoneTestSource,
		bus: bus, scheduler: engine.NewSemanticReadScheduler(), requestTimeout: time.Second, dhwStaleTTL: 15 * time.Minute,
		thermalGraph: &heat.Publisher{}, zones: map[byte]*vaillantZoneSnapshot{
			selectedZone:     {Instance: selectedZone, Present: true},
			selectedZone + 1: {Instance: selectedZone + 1, Present: true},
		},
	}
	return &zoneTestFactory{
		poller: poller, started: make(chan semdriver.Session, 1),
		acquire: func(ctx context.Context) {
			for zone := byte(selectedZone); zone <= selectedZone+1; zone++ {
				poller.readB524ValueLive(ctx, localZones.opcode, localZones.group, zone, zoneTargetTemp)
			}
		},
	}
}

func zoneLimitsReply(withoutLimits, missFirst bool) func([]byte) []byte {
	return func(frame []byte) []byte {
		for zone := byte(selectedZone); zone <= selectedZone+1; zone++ {
			switch {
			case bytes.Equal(frame, zoneDescriptionRequest(zone)):
				if missFirst && zone == selectedZone {
					missFirst = false
					return nil
				}
				if withoutLimits {
					return []byte{0}
				}
				reply := []byte{3, 0x22, 0}
				for _, span := range []float32{13 + float32(zone), 25, 0.5} {
					reply = binary.LittleEndian.AppendUint32(reply, math.Float32bits(span))
				}
				return reply
			case bytes.Equal(frame, []byte{zoneTestSource, zoneTestTarget, 0xb5, 0x24, 6, 2, 0, 3, zone, 0x22, 0}):
				return binary.LittleEndian.AppendUint32([]byte{2, 3, 0x22, 0}, math.Float32bits(20))
			}
		}
		return nil
	}
}

func zoneDescriptionRequest(zone byte) []byte {
	return []byte{zoneTestSource, zoneTestTarget, 0xb5, 0x24, 5, 1, 3, zone, 0x22, 0}
}

func assertZoneDescriptionCounts(t *testing.T, wire *zoneWire, publication int, want [2]int) {
	t.Helper()
	var got [2]int
	for _, frame := range wire.sentFrames() {
		for i := range got {
			if bytes.Equal(frame, zoneDescriptionRequest(byte(selectedZone+i))) {
				got[i]++
			}
		}
	}
	if got != want {
		t.Fatalf("description questions after publication %d = %v, want %v", publication, got, want)
	}
}

func publishZoneLimitsGraph(t *testing.T, poller *vaillantSemanticPoller) {
	t.Helper()
	if published, err := poller.publishThermalGraph(); err != nil || !published {
		t.Fatalf("thermal publication: published=%t error=%v", published, err)
	}
}

// ageZoneDescriptionQuestions moves every unanswered question into the past.
func ageZoneDescriptionQuestions(p *vaillantSemanticPoller, age time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for zone, observation := range p.controllerThermal.zoneLimits {
		if !observation.unansweredAt.IsZero() {
			observation.unansweredAt = observation.unansweredAt.Add(-age)
			p.controllerThermal.zoneLimits[zone] = observation
		}
	}
}

// availableSettingRoutes leaves out the routes of a withdrawn capability, which
// the session keeps when other limits replace them.
func availableSettingRoutes(cut semdriver.SemanticCut) []semdriver.SettingRoute {
	var routes []semdriver.SettingRoute
	for _, route := range cut.SettingRoutes {
		for _, snapshot := range cut.Snapshots {
			if slices.ContainsFunc(snapshot.Capabilities, func(capability semreg.CapabilityInstance) bool {
				return capability.InstanceID == route.Route.CapabilityInstance && capability.Availability == semreg.AvailabilityAvailable
			}) {
				routes = append(routes, route)
			}
		}
	}
	return routes
}

// assertZoneLimitsSettings expects a setting for both zones, with limits for
// described of them.
func assertZoneLimitsSettings(t *testing.T, ctx context.Context, session semdriver.Session, described int) {
	t.Helper()
	cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	routes := availableSettingRoutes(cut)
	if len(routes) != 2 {
		t.Fatalf("published %d settings, want 2", len(routes))
	}
	zones := make(map[string]semreg.ResourceID)
	for _, snapshot := range cut.Snapshots {
		for _, resource := range snapshot.Resources {
			if resource.Kind == "resource.zone" && resource.Anchor.Slot != nil {
				zones[*resource.Anchor.Slot] = resource.ResourceID
			}
		}
	}
	first, second := zones["02/03/02"], zones["02/03/03"]
	if first == "" || second == "" || first == second {
		t.Fatalf("expected two published zones, got %v", zones)
	}
	minimums := make(map[semreg.ResourceID]string)
	if described == 2 {
		minimums[first] = "28815"
	}
	if described >= 1 {
		minimums[second] = "28915"
	}
	for _, route := range routes {
		if route.Operation.ID != "thermal.operation.set_temperature" {
			t.Fatalf("unexpected setting route: %+v", route)
		}
		zone := route.For.Subject.ID
		if minimums[zone] == "" {
			if route.Limits != nil {
				t.Fatalf("zone %s without a description has limits %+v", zone, route.Limits)
			}
			continue
		}
		if route.Limits == nil || route.Limits.Min == nil {
			t.Fatalf("zone %s has no limits: %+v", zone, route)
		}
		minimum := semreg.Quantity{Number: semreg.Decimal{Coefficient: minimums[zone], Exponent10: -2}, Unit: "unit.kelvin"}
		if *route.Limits.Min != minimum {
			t.Fatalf("zone %s minimum = %+v, want %+v", zone, route.Limits.Min, minimum)
		}
		delete(minimums, zone)
	}
}
