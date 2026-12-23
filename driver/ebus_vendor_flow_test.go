package driver

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/identity"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/thermal"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

type vendorKernelClock struct{ start time.Time }

func (c vendorKernelClock) Now() time.Time { return time.Now() }
func (c vendorKernelClock) Sample() (uint64, error) {
	return uint64(time.Since(c.start).Nanoseconds()), nil
}
func (vendorKernelClock) Anchor(uint64) ([]byte, error)          { return []byte("synthetic"), nil }
func (vendorKernelClock) Elapsed([]byte, uint64) (uint64, error) { return 0, nil }

// vendorKernelSession publishes through the semantic kernel, which checks every
// batch and its operator links.
type vendorKernelSession struct {
	factoryInstallationSession
	native semdriver.NativeRegistry
	kernel *runtime.Session
}

func (s vendorKernelSession) Native() semdriver.NativeRegistry       { return s.native }
func (s vendorKernelSession) SemanticInput() semdriver.SemanticInput { return s.kernel.Input() }
func (s vendorKernelSession) Publisher() semdriver.Publisher         { return s.kernel }
func (s vendorKernelSession) Prepare(mutate func(*semreg.PublicationBatch)) (semreg.PublicationBatch, error) {
	return s.kernel.Prepare(mutate)
}

func newVendorKernelSession(t *testing.T) *runtime.Session {
	t.Helper()
	service, err := runtime.NewCutService(runtime.Options{
		Incarnation: "synthetic", Clock: vendorKernelClock{time.Now()},
		EvaluateMonotonic: semreg.MonotonicPoint{ClockEpochID: "clock.synthetic", Nanoseconds: "0"},
	})
	if err != nil {
		t.Fatal(err)
	}
	session, err := service.OpenSession(runtime.SessionSpec{
		Driver: Kind, Instance: "vendor-devices", Asset: "asset:synthetic", Source: "source:synthetic",
		Epoch: "epoch:synthetic", Generation: "1", Validators: []semreg.PackValidator{thermal.New()}, Graph: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return session
}

func vendorSnapshot(t *testing.T, session *runtime.Session) semreg.Snapshot {
	t.Helper()
	cut, err := session.Input().Capture(context.Background(), semdriver.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(cut.Snapshots) == 0 {
		return semreg.Snapshot{}
	}
	return cut.Snapshots[0]
}

func flowFacts(snapshot semreg.Snapshot) []semreg.FactCandidate {
	var facts []semreg.FactCandidate
	for _, envelope := range snapshot.Facts {
		if envelope.Key.FactID == "thermal.measurement.heat_generator_flow_temperature" {
			facts = append(facts, envelope.Candidates...)
		}
	}
	return facts
}

func TestEbusFactoryPublishesWolfFlowForAnOperatorLinkedGenerator(t *testing.T) {
	session := newVendorKernelSession(t)
	f := startVendorFixture(t, func(native semdriver.NativeRegistry) semdriver.Session {
		return vendorKernelSession{native: native, kernel: session}
	}, syntheticWolfBurner)

	// Unresolved: the value stays an observation. The binding is published so
	// that an operator can link it.
	f.step("idle")
	f.assertObserved(wolfNode, "5022/280d00", "service_parameter", []byte{0xc4, 0x01}, `"Value":45.2`)
	snapshot := vendorSnapshot(t, session)
	if len(snapshot.Bindings) != 1 || len(flowFacts(snapshot)) != 0 || len(snapshot.IdentityLinks) != 0 || len(snapshot.Resources) != 0 {
		t.Fatalf("unresolved publication = %+v", snapshot)
	}
	binding := snapshot.Bindings[0]
	if binding.BindingID != "binding.native.wolf.vendor-devices.address_08" {
		t.Fatalf("binding = %s", binding.BindingID)
	}

	// Another publisher of the instance adds the heat generator the operator
	// selects, after the vendor binding declared the source.
	publisher := &heat.Publisher{}
	if err := publisher.Publish(context.Background(), vendorKernelSession{native: f.bound, kernel: session},
		heat.Statement{GeneratorPresent: true, GeneratorSerial: "synthetic-generator"}); err != nil {
		t.Fatal(err)
	}
	var generator semreg.ResourceID
	for _, resource := range vendorSnapshot(t, session).Resources {
		if resource.Kind == "resource.heat_generator" {
			generator = resource.ResourceID
		}
	}
	if generator == "" {
		t.Fatalf("no heat generator: %+v", vendorSnapshot(t, session).Resources)
	}
	// A heat generator beside it resolves nothing on its own.
	f.step("idle")
	if facts := flowFacts(vendorSnapshot(t, session)); len(facts) != 0 {
		t.Fatalf("facts without a link = %+v", facts)
	}

	basis := binding.NativeResource
	basis.Owner = identity.OperatorEvidenceOwner
	declaration := identity.OperatorLink{Native: binding.NativeResource, Resource: generator, Basis: []semreg.EvidenceRef{basis}}
	session.DeclareOperator(declaration)
	f.step("idle")
	snapshot = vendorSnapshot(t, session)
	facts := flowFacts(snapshot)
	if len(facts) != 1 {
		t.Fatalf("linked facts = %+v", snapshot.Facts)
	}
	fact := facts[0]
	// 45.2 degrees Celsius in kelvin, for the operator's resource.
	if fact.Value == nil || fact.Value.Quantity == nil || fact.Value.Quantity.Unit != "unit.kelvin" ||
		fact.Value.Quantity.Number != (semreg.Decimal{Coefficient: "31835", Exponent10: -2}) {
		t.Fatalf("value = %+v", fact.Value)
	}
	if len(fact.Key.Dimensions) != 1 || fact.Key.Dimensions[0].ID != "thermal.dimension.heat_generator" ||
		*fact.Key.Dimensions[0].Value.Text != string(generator) {
		t.Fatalf("subject = %+v", fact.Key.Dimensions)
	}
	if fact.Quality.Qualification != semreg.QualificationCandidate || fact.Quality.Promotion != semreg.PromotionPromoted {
		t.Fatalf("quality = %+v", fact.Quality)
	}
	linked := slices.IndexFunc(snapshot.IdentityLinks, func(link semreg.IdentityLink) bool { return link.BindingID == binding.BindingID })
	if linked < 0 || snapshot.IdentityLinks[linked].State != semreg.LinkQualified {
		t.Fatalf("links = %+v", snapshot.IdentityLinks)
	}

	// An unchanged observation publishes nothing again; a new one does.
	revision := snapshot.Revisions.Semantic
	f.step("idle")
	if got := vendorSnapshot(t, session).Revisions.Semantic; got != revision {
		t.Fatalf("revision = %s after an idle pass without a new value, want %s", got, revision)
	}
	f.advance(5 * time.Minute)
	f.step("drain_tasks")
	f.step("idle")
	again := flowFacts(vendorSnapshot(t, session))
	if len(again) != 1 || again[0].Times.ReceivedAt == fact.Times.ReceivedAt || again[0].Revision == fact.Revision {
		t.Fatalf("fact after the next read = %+v", again)
	}

	session.WithdrawOperator(binding.NativeResource)
	f.step("drain_tasks")
	f.step("idle")
	if facts := flowFacts(vendorSnapshot(t, session)); len(facts) != 0 {
		t.Fatalf("facts after the link was withdrawn = %+v", facts)
	}
	f.assertObserved(wolfNode, "5022/280d00", "service_parameter", []byte{0xc4, 0x01}, `"Value":45.2`)
}

func TestEbusFactoryEndsWolfFlowWhenAnotherLinkChangeIsPending(t *testing.T) {
	session := newVendorKernelSession(t)
	f := startVendorFixture(t, func(native semdriver.NativeRegistry) semdriver.Session {
		return vendorKernelSession{native: native, kernel: session}
	}, syntheticWolfBurner)
	f.step("idle")
	wolf := vendorSnapshot(t, session).Bindings[0]

	publisher := &heat.Publisher{}
	publish := func() error {
		return publisher.Publish(context.Background(), vendorKernelSession{native: f.bound, kernel: session},
			heat.Statement{GeneratorPresent: true, GeneratorSerial: "synthetic-generator"})
	}
	if err := publish(); err != nil {
		t.Fatal(err)
	}
	snapshot := vendorSnapshot(t, session)
	generator := slices.IndexFunc(snapshot.Resources, func(resource semreg.Resource) bool { return resource.Kind == "resource.heat_generator" })
	root := slices.IndexFunc(snapshot.Bindings, func(binding semreg.NativeBinding) bool { return binding.BindingID != wolf.BindingID })
	if generator < 0 || root < 0 {
		t.Fatalf("no heat generator or root binding: %+v", snapshot)
	}
	natives := []semreg.EvidenceRef{wolf.NativeResource, snapshot.Bindings[root].NativeResource}
	for _, native := range natives {
		basis := native
		basis.Owner = identity.OperatorEvidenceOwner
		session.DeclareOperator(identity.OperatorLink{Native: native,
			Resource: snapshot.Resources[generator].ResourceID, Basis: []semreg.EvidenceRef{basis}})
	}
	// The publisher of the instance carries both links.
	if err := publish(); err != nil {
		t.Fatal(err)
	}
	f.step("idle")
	if facts := flowFacts(vendorSnapshot(t, session)); len(facts) != 1 {
		t.Fatalf("linked facts = %+v", facts)
	}

	for _, native := range natives {
		session.WithdrawOperator(native)
	}
	// A new reading must not renew the value through the withdrawn link.
	f.advance(5 * time.Minute)
	f.step("drain_tasks")
	f.step("idle")
	if facts := flowFacts(vendorSnapshot(t, session)); len(facts) != 0 {
		t.Fatalf("facts while both withdrawals are pending = %+v", facts)
	}
	if err := publish(); err != nil {
		t.Fatalf("publication beside the withdrawn link: %v", err)
	}
	for _, link := range vendorSnapshot(t, session).IdentityLinks {
		if link.State != semreg.LinkWithdrawn {
			t.Fatalf("link was not withdrawn: %+v", link)
		}
	}
	f.step("idle")
	if facts := flowFacts(vendorSnapshot(t, session)); len(facts) != 0 {
		t.Fatalf("facts after the links were withdrawn = %+v", facts)
	}
}

func TestEbusFactoryKeepsOtherWolfDevicesAsObservations(t *testing.T) {
	session := newVendorKernelSession(t)
	// The page's device table gives 50h to the solar module, not to a burner.
	f := startVendorFixture(t, func(native semdriver.NativeRegistry) semdriver.Session {
		return vendorKernelSession{native: native, kernel: session}
	}, registry.DeviceInfo{Address: 0x50, Manufacturer: "0x19", DeviceID: "synthetic"})
	f.step("idle")
	f.assertObserved("native.wolf.address_50", "5022/280d00", "service_parameter", []byte{0xc4, 0x01}, `"Value":45.2`)
	if snapshot := vendorSnapshot(t, session); len(snapshot.Bindings) != 0 || len(snapshot.Facts) != 0 || len(snapshot.Sources) != 0 {
		t.Fatalf("a device that is no heat generator was published: %+v", snapshot)
	}
}

type vendorNoLinks struct {
	semdriver.PublicationTransaction
}

func (vendorNoLinks) OperatorLinks([]semreg.NativeBinding) []semreg.IdentityLink { return nil }

func TestVendorFlowBindingNamesInstanceMakerAndPosition(t *testing.T) {
	bindings := make(map[semreg.NativeBindingID]bool)
	natives := make(map[semreg.Digest]bool)
	for _, test := range []struct {
		instance semdriver.InstanceKey
		device   vendorDeviceKey
	}{
		{"one", vendorDeviceKey{"wolf", 0x08}}, {"two", vendorDeviceKey{"wolf", 0x08}},
		{"one", vendorDeviceKey{"other", 0x08}}, {"one", vendorDeviceKey{"wolf", 0x09}},
	} {
		var batch semreg.PublicationBatch
		newVendorFlow(nil, test.instance).stage(&batch, vendorNoLinks{}, semreg.Snapshot{}, test.device,
			vendorFlowValue{}, vendorFlowFact{}, owner.IdleWork{Now: time.Now})
		if len(batch.BindingUpserts) != 1 {
			t.Fatalf("%+v bindings = %+v", test, batch.BindingUpserts)
		}
		bindings[batch.BindingUpserts[0].BindingID] = true
		natives[batch.BindingUpserts[0].NativeResource.Digest] = true
	}
	if len(bindings) != 4 || len(natives) != 4 {
		t.Fatalf("bindings = %v, native resources = %v", bindings, natives)
	}
}

func TestVendorOperatorLink(t *testing.T) {
	link := func(id semreg.NativeBindingID, revision semreg.Uint64) semreg.IdentityLink {
		return semreg.IdentityLink{BindingID: id, Revision: revision}
	}
	for name, test := range map[string]struct {
		pending  []semreg.IdentityLink
		current  semreg.NativeBindingID
		revision semreg.Uint64
	}{
		"none pending":                    {nil, "own", ""},
		"own binding":                     {[]semreg.IdentityLink{link("own", "1")}, "own", "1"},
		"committed under another name":    {[]semreg.IdentityLink{link("own", "1"), link("own@scope", "2")}, "own@scope", "2"},
		"nothing for the committed name":  {[]semreg.IdentityLink{link("own", "1")}, "own@scope", ""},
		"another binding is pending too":  {[]semreg.IdentityLink{link("other", "1"), link("own", "1")}, "own", ""},
		"only another binding is pending": {[]semreg.IdentityLink{link("other", "1")}, "own", ""},
	} {
		got, ok := vendorOperatorLink(test.pending, "own", test.current)
		if ok != (test.revision != "") || got.Revision != test.revision {
			t.Errorf("%s: link = %+v, %v", name, got, ok)
		}
	}
}
