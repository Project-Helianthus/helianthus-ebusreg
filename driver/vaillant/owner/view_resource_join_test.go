package owner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// joinRows are the rows of the fixture, by root and position, with the kind
// and slot that name the resource of each row in the captured graph.
var joinRows = map[string]struct{ kind, slot string }{
	"zones/0":         {"resource.zone", "02/03/00"},
	"zones/1":         {"resource.zone", "02/03/02"},
	"circuits/0":      {"resource.thermal_circuit", "02/02/00"},
	"circuits/1":      {"resource.thermal_circuit", "02/02/01"},
	"cylinders/0":     {"resource.thermal_store", "02/05/00"},
	"cylinders/1":     {"resource.thermal_store", "02/05/01"},
	"dhw/0":           {"resource.domestic_hot_water", "02/01/00"},
	"boiler_status/0": {"resource.heat_generator", "synthetic-generator"},
	"system/0":        {"resource.thermal_system", "02/00/00"},
}

func TestViewResourceJoin(t *testing.T) {
	t.Run("published rows", testViewResourceJoinPublished)
	t.Run("no serial", testViewResourceJoinWithoutSerial)
}

func testViewResourceJoinPublished(t *testing.T) {
	f := newJoinFixture(t, "synthetic-controller", "synthetic-generator")
	unpublished, resources := f.read(t)
	f.expect(t, "before the first publication", resources, nil)
	f.start(t)
	rows, resources := f.read(t)
	if !reflect.DeepEqual(rows, unpublished) {
		t.Fatalf("publication changed other fields\n%v\n%v", unpublished, rows)
	}
	published := f.graph(t)
	if len(published) != len(joinRows) {
		t.Fatalf("captured graph has the resources of %d rows, want %d", len(published), len(joinRows))
	}
	f.expect(t, "published", resources, published)

	f.session.refuse = errors.New("refused")
	if _, err := f.poller.publishThermalGraph(); !errors.Is(err, f.session.refuse) {
		t.Fatalf("refused publication = %v", err)
	}
	_, resources = f.read(t)
	f.expect(t, "after a failed publication", resources, published)
	f.session.refuse = nil

	moved := published["zones/0"]
	target := semreg.ResourceID(published["zones/1"])
	f.session.link = &semreg.IdentityLink{
		BindingID: semreg.NativeBindingID("binding." + moved), State: semreg.LinkQualified, Revision: "2",
		Resource: &target, Basis: []semreg.EvidenceRef{f.links(t)[moved].Basis[0]},
	}
	f.publish(t)
	published["zones/0"] = string(target)
	_, resources = f.read(t)
	f.expect(t, "operator link", resources, published)
	if link := f.links(t)[moved]; *link.Resource != target {
		t.Fatalf("captured link of the moved binding = %+v", link)
	}
	f.session.link = nil
	f.publish(t)
	_, resources = f.read(t)
	f.expect(t, "committed operator link", resources, published)

	f.withdraw()
	f.publish(t)
	rows, resources = f.read(t)
	if !reflect.DeepEqual(rows, unpublished) {
		t.Fatal("withdrawal changed other fields")
	}
	f.expect(t, "withdrawn members", resources, map[string]string{"system/0": published["system/0"]})
	f.poller.controller = 0
	f.publish(t)
	_, resources = f.read(t)
	f.expect(t, "withdrawn root", resources, nil)

	f.poller.controller = 0x15
	f.publish(t)
	_, resources = f.read(t)
	f.expect(t, "restored root", resources, map[string]string{"system/0": published["system/0"]})
	f.closeSession()
	rows, resources = f.read(t)
	if !reflect.DeepEqual(rows, unpublished) {
		t.Fatal("closing the session changed other fields")
	}
	f.expect(t, "closed session", resources, nil)
}

func testViewResourceJoinWithoutSerial(t *testing.T) {
	f := newJoinFixture(t, "", "")
	before, _ := f.read(t)
	f.start(t)
	rows, resources := f.read(t)
	if !reflect.DeepEqual(rows, before) {
		t.Fatal("publication without a serial changed other fields")
	}
	f.expect(t, "no controller or generator serial", resources, nil)

	f = newJoinFixture(t, "synthetic-controller", "")
	f.start(t)
	_, resources = f.read(t)
	want := f.graph(t)
	delete(want, "boiler_status/0")
	f.expect(t, "no generator serial", resources, want)
}

type joinFixture struct {
	poller       *vaillantSemanticPoller
	view         *joinRegistry
	host         semdriver.Session
	session      *joinSession
	closeSession context.CancelFunc
}

func newJoinFixture(t *testing.T, controllerSerial, generatorSerial string) *joinFixture {
	t.Helper()
	state := newRetainedSemanticState()
	poller := &vaillantSemanticPoller{
		controller: 0x15, boilerAddress: 0x08, source: 0x31,
		nowFn: func() time.Time { return time.Unix(100, 0) }, dhw: &vaillantDhwSnapshot{},
		zones:          map[byte]*vaillantZoneSnapshot{0: {Instance: 0, Present: true}, 2: {Instance: 2, Present: true}},
		circuits:       map[byte]*vaillantCircuitSnapshot{0: {Instance: 0, Active: true}, 1: {Instance: 1, Active: true}},
		solarCylinders: map[byte]*vaillantCylinderSnapshot{0: {Instance: 0}, 1: {Instance: 1}},
		publication:    newVaillantSemanticPublication(state, nil, nil), thermalGraph: &heat.Publisher{},
		reg: newTestRegistry(
			registry.DeviceInfo{Address: 0x15, Manufacturer: "Vaillant", DeviceID: "controller-700", SerialNumber: controllerSerial},
			registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant", DeviceID: "BAI00", SerialNumber: generatorSerial},
		),
	}
	value, enabled := 21.5, true
	state.SetZones([]output.Zone{{ID: "zone-1", Name: "First", State: output.ZoneState{CurrentTempC: &value}}, {ID: "zone-3", Name: "Third"}})
	state.SetCircuits([]output.CircuitStatus{{Index: 0, State: output.CircuitState{PumpActive: &enabled}}, {Index: 1}})
	state.SetCylinders([]output.CylinderStatus{{Index: 0, TemperatureC: &value}, {Index: 1}})
	state.SetDHW(&output.DhwStatus{State: output.DhwState{CurrentTempC: &value}})
	state.SetBoilerStatus(&output.BoilerStatus{State: output.BoilerState{FlowTemperatureC: &value}})
	state.SetSystem(&output.SystemStatus{State: output.SystemState{OutdoorTemperature: &value}})
	view := &joinRegistry{readers: make(map[semdriver.MemberID]semdriver.NativeReader)}
	if err := output.RegisterQueryView(view, "synthetic", state); err != nil {
		t.Fatal(err)
	}
	return &joinFixture{poller: poller, view: view}
}

func (f *joinFixture) start(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	factory := &zoneTestFactory{poller: f.poller, started: make(chan semdriver.Session, 1)}
	factory.wrapSession = func(session semdriver.Session) semdriver.Session {
		f.session = &joinSession{Session: session}
		return f.session
	}
	factory.acquire = func(context.Context) {
		f.poller.installationCtx, f.closeSession = context.WithCancel(ctx)
		witness := f.poller.nativeDeviceWitness(f.poller.controller)
		f.poller.thermalBindingWitnesses = make(map[thermalBindingPosition]registry.QualifiedIdentityWitness)
		for instance := range f.poller.zones {
			f.poller.thermalBindingWitnesses[thermalBindingPosition{group: localZones.group, instance: instance}] = witness
		}
		for instance := range f.poller.circuits {
			f.poller.thermalBindingWitnesses[thermalBindingPosition{group: localCircuits.group, instance: instance}] = witness
		}
	}
	f.host, _ = startThermalTestHost(t, ctx, life.Installation{
		Key: "thermal.synthetic", Bridge: "thermal.bridge", StateDir: t.TempDir(),
		Instances: []life.InstanceConfig{{Driver: "ebusreg", Instance: "synthetic", Enabled: true}},
	}, factory)
	t.Cleanup(f.closeSession)
}

func (f *joinFixture) publish(t *testing.T) {
	t.Helper()
	if published, err := f.poller.publishThermalGraph(); err != nil || !published {
		t.Fatalf("publish = %t, %v", published, err)
	}
}

// withdraw removes every member position from the inventory and leaves the
// retained rows and the controller.
func (f *joinFixture) withdraw() {
	f.poller.zones, f.poller.circuits, f.poller.solarCylinders = nil, nil, nil
	f.poller.dhw, f.poller.boilerAddress = nil, 0
}

// read returns the rows of the view without resource_id, and each resource_id
// that is not null.
func (f *joinFixture) read(t *testing.T) (map[string]map[string]any, map[string]string) {
	t.Helper()
	rows, resources := make(map[string]map[string]any), make(map[string]string)
	for _, root := range []string{"zones", "circuits", "cylinders", "dhw", "boiler_status", "system"} {
		raw, err := f.view.readers[semdriver.MemberID("query."+root)](context.Background())
		if err != nil {
			t.Fatal(err)
		}
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			t.Fatal(err)
		}
		list, ok := value.([]any)
		if !ok {
			list = []any{value}
		}
		for i, item := range list {
			key, row := fmt.Sprintf("%s/%d", root, i), item.(map[string]any)
			resource, present := row["resource_id"]
			if !present {
				t.Fatalf("%s has no resource_id", key)
			}
			if resource != nil {
				resources[key] = resource.(string)
			}
			delete(row, "resource_id")
			rows[key] = row
		}
	}
	if len(rows) != len(joinRows) {
		t.Fatalf("read %d rows, want %d", len(rows), len(joinRows))
	}
	return rows, resources
}

func (f *joinFixture) expect(t *testing.T, label string, got, want map[string]string) {
	t.Helper()
	for row := range joinRows {
		if got[row] != want[row] {
			t.Errorf("%s: %s resource_id %q, want %q", label, row, got[row], want[row])
		}
	}
}

// graph finds the resource of each row in the captured graph by kind and slot.
func (f *joinFixture) graph(t *testing.T) map[string]string {
	t.Helper()
	found := make(map[string]string)
	for _, resource := range captureThermalGraph(t, context.Background(), f.host).Resources {
		for row, want := range joinRows {
			if string(resource.Kind) == want.kind && resource.Anchor.Slot != nil && *resource.Anchor.Slot == want.slot && resource.State == semreg.ResourceCurrent {
				found[row] = string(resource.ResourceID)
			}
		}
	}
	return found
}

// links returns the captured position links by the resource that names their binding.
func (f *joinFixture) links(t *testing.T) map[string]semreg.IdentityLink {
	t.Helper()
	snapshot := captureThermalGraph(t, context.Background(), f.host)
	links := make(map[string]semreg.IdentityLink)
	for _, link := range snapshot.IdentityLinks {
		for _, resource := range snapshot.Resources {
			prefix := "binding." + string(resource.ResourceID) + "@"
			if len(link.BindingID) > len(prefix) && string(link.BindingID[:len(prefix)]) == prefix {
				links[string(resource.ResourceID)] = link
			}
		}
	}
	return links
}

type joinRegistry struct {
	semdriver.NativeRegistry
	readers map[semdriver.MemberID]semdriver.NativeReader
}

func (*joinRegistry) Root() semdriver.NodeRef {
	return semdriver.NodeRef{Bridge: "bridge", ID: "node"}
}
func (*joinRegistry) View(semdriver.ViewSpec) error { return nil }
func (r *joinRegistry) ReadMember(_ semdriver.NodeRef, spec semdriver.MemberSpec, read semdriver.NativeReader) error {
	r.readers[spec.Local] = read
	return nil
}

// joinSession carries one pending operator link, or refuses the publication.
type joinSession struct {
	semdriver.Session
	link   *semreg.IdentityLink
	refuse error
}

func (s *joinSession) Publisher() semdriver.Publisher { return s }
func (s *joinSession) Begin(ctx context.Context) (semdriver.PublicationTransaction, error) {
	tx, err := s.Session.Publisher().Begin(ctx)
	return joinTransaction{PublicationTransaction: tx, session: s}, err
}

type joinTransaction struct {
	semdriver.PublicationTransaction
	session *joinSession
}

func (tx joinTransaction) OperatorLinks(bindings []semreg.NativeBinding) []semreg.IdentityLink {
	if tx.session.link == nil {
		return tx.PublicationTransaction.OperatorLinks(bindings)
	}
	link := *tx.session.link
	link.AssetID = bindings[0].AssetID
	return []semreg.IdentityLink{link}
}

func (tx joinTransaction) Commit(ctx context.Context) error {
	if tx.session.refuse != nil {
		return tx.session.refuse
	}
	return tx.PublicationTransaction.Commit(ctx)
}
