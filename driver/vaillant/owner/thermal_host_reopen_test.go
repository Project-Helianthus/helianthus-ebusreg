package owner

import (
	"context"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestThermalGraphReturnsAfterHostRestart(t *testing.T) {
	ctx := context.Background()
	installation := life.Installation{
		Key: "thermal.synthetic", Bridge: "thermal.bridge", StateDir: t.TempDir(),
		Instances: []life.InstanceConfig{{Driver: "ebusreg", Instance: "synthetic", Enabled: true}},
	}
	first, _, firstHost := openThermalGraph(t, ctx, installation, false, time.Unix(100, 0))
	before := captureThermalGraph(t, ctx, first)
	if err := firstHost.Close(ctx); err != nil {
		t.Fatal(err)
	}
	second, secondFactory, secondHost := openThermalGraph(t, ctx, installation, true, time.Unix(200, 0))
	after := captureThermalGraph(t, ctx, second)
	assertReopenedThermalGraph(t, before, after, "1", "2")
	if published, err := secondFactory.poller.publishThermalGraph(); err != nil || !published {
		t.Fatalf("repeat thermal publication: published=%t error=%v", published, err)
	}
	repeated := captureThermalGraph(t, ctx, second)
	if !reflect.DeepEqual(after.Resources, repeated.Resources) ||
		!reflect.DeepEqual(after.Relations, repeated.Relations) ||
		!reflect.DeepEqual(after.IdentityLinks, repeated.IdentityLinks) {
		t.Fatal("unchanged publication in the same epoch changed the graph")
	}
	if err := secondHost.Close(ctx); err != nil {
		t.Fatal(err)
	}
	third, _, _ := openThermalGraph(t, ctx, installation, true, time.Unix(200, 0))
	assertReopenedThermalGraph(t, after, captureThermalGraph(t, ctx, third), "2", "3")
	t.Logf("8 resources, 8 relations and 5 current source links restored at each restart. Native resource revisions were 1, 2, 3 across epochs and stable on same-epoch republication.")
}

func TestHeatPumpSerialEnrichmentWithdrawsPreviousTree(t *testing.T) {
	ctx := context.Background()
	poller := newLoneHeatPumpPoller("VWL00", &refrigerantBus{}, &pumpRecorder{})
	factory := &zoneTestFactory{
		poller: poller, started: make(chan semdriver.Session, 1),
		acquire: func(context.Context) {},
	}
	session, _ := startThermalTestHost(t, ctx, life.Installation{
		Key: "pump.synthetic", Bridge: "pump.bridge", StateDir: t.TempDir(),
		Instances: []life.InstanceConfig{{Driver: "ebusreg", Instance: "synthetic", Enabled: true}},
	}, factory)
	before := captureThermalGraph(t, ctx, session)
	poller.reg.Register(registry.DeviceInfo{Address: 0x09, Manufacturer: "Vaillant", DeviceID: "VWL00", SerialNumber: "earlier-pump"})
	if published, err := poller.publishThermalGraph(); err != nil || !published {
		t.Fatalf("publish enriched pump graph: published=%t error=%v", published, err)
	}
	after := captureThermalGraph(t, ctx, session)

	assertReplacedPumpResources(t, before, after)
	oldEdges := make(map[[2]semreg.ResourceID]bool)
	for _, edge := range before.Relations {
		oldEdges[[2]semreg.ResourceID{edge.From, edge.To}] = true
	}
	for _, edge := range after.Relations {
		key := [2]semreg.ResourceID{edge.From, edge.To}
		if oldEdges[key] {
			t.Errorf("previous relation %v remains %s", key, edge.State)
		}
	}
	if len(after.Relations) != 3 {
		t.Errorf("new tree has %d relations, want 3", len(after.Relations))
	}
	if published, err := poller.publishThermalGraph(); err != nil || !published {
		t.Fatalf("repeat enriched pump graph: published=%t error=%v", published, err)
	}
	repeated := captureThermalGraph(t, ctx, session)
	if !reflect.DeepEqual(after.Resources, repeated.Resources) || !reflect.DeepEqual(after.Relations, repeated.Relations) {
		t.Fatal("repeating the enriched inventory changed the graph")
	}
}

func assertReplacedPumpResources(t *testing.T, before, after semreg.Snapshot) {
	t.Helper()
	oldResources := make(map[semreg.ResourceID]bool)
	for _, resource := range before.Resources {
		oldResources[resource.ResourceID] = true
	}
	current := make(map[semreg.DefinitionID]int)
	for _, resource := range after.Resources {
		if oldResources[resource.ResourceID] {
			if resource.State != semreg.ResourceWithdrawn {
				t.Errorf("previous resource %s remains %s", resource.ResourceID, resource.State)
			}
			delete(oldResources, resource.ResourceID)
		}
		if resource.State == semreg.ResourceCurrent {
			current[resource.Kind]++
			if resource.Kind == "resource.heat_generator" && (resource.Anchor.Slot == nil || *resource.Anchor.Slot != "earlier-pump") {
				t.Errorf("new generator has the wrong anchor: %+v", resource.Anchor)
			}
		}
	}
	want := map[semreg.DefinitionID]int{
		"resource.heat_generator": 1, "resource.thermal_system": 1,
		"resource.refrigerant_circuit": 2, "resource.compressor": 2,
	}
	if len(oldResources) != 0 || !reflect.DeepEqual(current, want) {
		t.Errorf("missing withdrawals %v, current resources %v, want %v", oldResources, current, want)
	}
}

func openThermalGraph(t *testing.T, ctx context.Context, installation life.Installation, reverse bool, now time.Time) (semdriver.Session, *zoneTestFactory, *runtime.Runtime) {
	t.Helper()
	poller := &vaillantSemanticPoller{
		controller: 0x15, boilerAddress: 0x08, source: 0x31,
		nowFn: func() time.Time { return now },
		dhw:   &vaillantDhwSnapshot{},
		zones: make(map[byte]*vaillantZoneSnapshot), circuits: make(map[byte]*vaillantCircuitSnapshot),
		thermalGraph: &diagnosticThermalPublisher{t: t, base: &heat.Publisher{}},
	}
	devices := []registry.DeviceInfo{
		{Address: 0x15, Manufacturer: "Vaillant", DeviceID: "controller-700", SerialNumber: "synthetic-controller"},
		{Address: 0x08, Manufacturer: "Vaillant", DeviceID: "BAI00", SerialNumber: "synthetic-generator"},
	}
	positions := []byte{1, 2}
	if reverse {
		slices.Reverse(devices)
		slices.Reverse(positions)
	}
	poller.reg = newTestRegistry(devices...)
	factory := &zoneTestFactory{poller: poller, started: make(chan semdriver.Session, 1)}
	factory.acquire = func(context.Context) {
		witness := poller.nativeDeviceWitness(poller.controller)
		poller.thermalBindingWitnesses = make(map[thermalBindingPosition]registry.QualifiedIdentityWitness)
		for _, position := range positions {
			assignment := uint16(3 - position)
			poller.zones[position] = &vaillantZoneSnapshot{
				Instance: position, Present: true, ConfigurationAssociatedCircuitRaw: &assignment,
			}
			poller.circuits[position] = &vaillantCircuitSnapshot{Instance: position, Active: true}
			poller.thermalBindingWitnesses[thermalBindingPosition{group: localZones.group, instance: position}] = witness
			poller.thermalBindingWitnesses[thermalBindingPosition{group: localCircuits.group, instance: position}] = witness
		}
	}
	session, host := startThermalTestHost(t, ctx, installation, factory)
	return session, factory, host
}

func startThermalTestHost(t *testing.T, ctx context.Context, installation life.Installation, factory *zoneTestFactory) (semdriver.Session, *runtime.Runtime) {
	t.Helper()
	host, err := runtime.OpenHost(ctx, installation, runtime.HostOptions{}, factory)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = host.Close(context.Background()) })
	if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := host.WaitInitial(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case session := <-factory.started:
		return session, host
	default:
		t.Fatal("thermal graph was not published")
		return nil, nil
	}
}

func captureThermalGraph(t *testing.T, ctx context.Context, session semdriver.Session) semreg.Snapshot {
	t.Helper()
	cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, snapshot := range cut.Snapshots {
		if len(snapshot.Relations) > 0 {
			return snapshot
		}
	}
	t.Fatal("capture has no thermal relations")
	return semreg.Snapshot{}
}

func assertReopenedThermalGraph(t *testing.T, before, after semreg.Snapshot, oldRevision, newRevision semreg.Uint64) {
	t.Helper()
	if len(before.Resources) != 8 || len(after.Resources) != 8 || len(before.Relations) != 8 || len(after.Relations) != 8 {
		t.Fatalf("resources %d -> %d, relations %d -> %d", len(before.Resources), len(after.Resources), len(before.Relations), len(after.Relations))
	}
	oldRootOrigin, newRootOrigin := before.Resources[0].Origin, after.Resources[0].Origin
	if oldRootOrigin.SourceEpochID == nil || newRootOrigin.SourceEpochID == nil || *oldRootOrigin.SourceEpochID == *newRootOrigin.SourceEpochID {
		t.Fatal("thermal resource origin did not acquire a new source epoch")
	}
	for i, old := range before.Resources {
		got := after.Resources[i]
		if old.Revision != oldRevision || got.Revision != newRevision {
			t.Fatalf("resource %d revisions %s -> %s, want %s -> %s", i, old.Revision, got.Revision, oldRevision, newRevision)
		}
		old.Revision = got.Revision
		assertThermalOrigin(t, &old.Origin, got.Origin, oldRootOrigin, newRootOrigin)
		if !reflect.DeepEqual(old, got) {
			t.Fatalf("resource %d changed identity or definition", i)
		}
	}
	for i, old := range before.Relations {
		got := after.Relations[i]
		if old.Revision != "1" || got.Revision != "1" {
			t.Fatalf("relation %d revisions %s -> %s, want 1 -> 1", i, old.Revision, got.Revision)
		}
		assertThermalOrigin(t, &old.Origin, got.Origin, oldRootOrigin, newRootOrigin)
		if !reflect.DeepEqual(old, got) {
			t.Fatalf("relation %d changed definition, endpoints, or qualification", i)
		}
	}
	oldLinks := currentThermalLinks(t, before, *oldRootOrigin.SourceEpochID)
	newLinks := currentThermalLinks(t, after, *newRootOrigin.SourceEpochID)
	if len(oldLinks) != 5 || len(newLinks) != 5 {
		t.Fatalf("current source links %d -> %d, want five per epoch", len(oldLinks), len(newLinks))
	}
	for id, old := range oldLinks {
		got, ok := newLinks[id]
		if !ok || !reflect.DeepEqual(old, got) {
			t.Fatalf("resource %s did not regain its source link", id)
		}
	}
}

func assertThermalOrigin(t *testing.T, old *semreg.OriginRef, got, oldRoot, newRoot semreg.OriginRef) {
	t.Helper()
	if old.Kind != semreg.OriginNativeObservation || got.Kind != semreg.OriginNativeObservation ||
		!reflect.DeepEqual(old.SourceEpochID, oldRoot.SourceEpochID) || !reflect.DeepEqual(got.SourceEpochID, newRoot.SourceEpochID) ||
		old.BindingID == nil || got.BindingID == nil || *old.BindingID == *got.BindingID ||
		!reflect.DeepEqual(old.BindingID, oldRoot.BindingID) || !reflect.DeepEqual(got.BindingID, newRoot.BindingID) {
		t.Fatalf("native origin did not move to the new epoch and binding: %+v -> %+v", old, got)
	}
	old.SourceEpochID, old.BindingID = got.SourceEpochID, got.BindingID
}

type thermalTestLink struct {
	link           semreg.IdentityLink
	nativeResource semreg.EvidenceRef
	source         semreg.SourceID
}

func currentThermalLinks(t *testing.T, snapshot semreg.Snapshot, epoch semreg.SourceEpochID) map[semreg.ResourceID]thermalTestLink {
	t.Helper()
	bindings := make(map[semreg.NativeBindingID]semreg.NativeBinding)
	for _, binding := range snapshot.Bindings {
		if binding.State == semreg.BindingCurrent && binding.SourceEpochID == epoch {
			bindings[binding.BindingID] = binding
		}
	}
	links := make(map[semreg.ResourceID]thermalTestLink)
	for _, link := range snapshot.IdentityLinks {
		binding, ok := bindings[link.BindingID]
		if !ok {
			continue
		}
		if link.Resource == nil || link.Revision != "1" || link.State == semreg.LinkWithdrawn || binding.Revision != "1" {
			t.Fatalf("invalid current source link: %+v, binding %+v", link, binding)
		}
		id := *link.Resource
		if _, duplicate := links[id]; duplicate {
			t.Fatalf("resource %s has multiple source links in one epoch", id)
		}
		link.BindingID = ""
		links[id] = thermalTestLink{link: link, nativeResource: binding.NativeResource, source: binding.SourceID}
	}
	return links
}
