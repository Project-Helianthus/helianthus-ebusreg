package heat

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/graph"
)

func positionReading(reading Reading) DHWReading {
	at := time.Unix(1, 0)
	return DHWReading{Reading: reading, Reply: []byte{1, 2, 3, 4}, ReceivedAt: at, EvaluatedAt: at, ClockStart: at,
		FreshFor: time.Minute, RetainFor: 2 * time.Minute}
}

func outdoorReading() DHWReading {
	return positionReading(Reading{Present: true, Family: "controller-700", Register: 0x0073, Text: "7.25"})
}

func boundStatement(t *testing.T) Statement {
	t.Helper()
	statement := baseStatement()
	statement.Zones = []Zone{{Instance: 0, ValveReported: true}, {Instance: 1}}
	statement.Circuits = []Circuit{{Instance: 0}, {Instance: 1}}
	statement.ZoneBindings, statement.CircuitBindings = []byte{0, 1}, []byte{0, 1}
	statement.ControllerReadings = []DHWReading{outdoorReading()}
	statement.DHWReadings = []DHWReading{positionReading(ReadingOf(mustFeed(t, DhwFeeds(), "dhw.temperature"), "45", ""))}
	return statement
}

// Every row that can publish a fact is read once per family and code. The
// expected qualification is the grade of the row, not the published value.
func TestPublishedFactsArePromotedThroughQualifiedLinks(t *testing.T) {
	catalog, err := graph.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	want, published := make(map[semreg.DefinitionID]bool), make(map[semreg.DefinitionID]bool)
	candidates := 0
	check := func(feed Feed, reading Reading) {
		t.Helper()
		statement := boundStatement(t)
		if feed.Subject == "dhw" {
			statement.DHWReadings = []DHWReading{positionReading(reading)}
		} else if feed.Selector != "" {
			read := positionReading(reading)
			read.PumpSerial = "pump-serial"
			statement.PumpReadings = []DHWReading{read}
		} else {
			statement.ControllerReadings = append(statement.ControllerReadings, positionReading(reading))
			if reading.Register == 0x0073 && reading.Group == 0 {
				statement.ControllerReadings = statement.ControllerReadings[1:]
			}
		}
		batch := publishStatement(t, statement, nil)
		for _, fact := range batch.FactUpserts {
			published[fact.Key.FactID] = true
			member, ok := catalog.Membership(thermalDefinition(fact.Key.FactID))
			if !ok || member.Disposition != semreg.GraphMember {
				t.Errorf("%s is not a catalog member: %+v", fact.Key.FactID, member)
			}
			link := linkByBinding(t, batch.IdentityLinkUpserts, *fact.BindingID)
			if fact.Quality.Promotion != semreg.PromotionPromoted || link.State != semreg.LinkQualified || link.Revision != "1" ||
				*link.Resource != semreg.ResourceID(*fact.Key.Dimensions[0].Value.Text) {
				t.Errorf("%s promotion %s through %+v", fact.Key.FactID, fact.Quality.Promotion, link)
			}
			if fact.Quality.Validity != semreg.ValidityGood || fact.Quality.Availability != semreg.AvailabilityAvailable || fact.Quality.Freshness != semreg.FreshnessFresh {
				t.Errorf("%s changed another quality: %+v", fact.Key.FactID, fact.Quality)
			}
			if fact.FreshnessPolicy.PolicyID != semreg.PolicyID("ebusreg.freshness."+feed.ID) {
				continue
			}
			qualification := semreg.QualificationCandidate
			if feed.Grade == "Proven" {
				qualification = semreg.QualificationQualified
			} else {
				candidates++
			}
			if fact.Quality.Qualification != qualification {
				t.Errorf("%s grade %s published as %s", feed.ID, feed.Grade, fact.Quality.Qualification)
			}
		}
	}
	for _, feed := range append(DhwFeeds(), controllerFeeds...) {
		if feed.NoMatch || feed.Derived || !isControllerFact(feed) {
			continue
		}
		if feed.Element != "" {
			want[semreg.DefinitionID(feed.Element)] = true
			check(feed, ReadingOf(feed, "1", ""))
		}
		for family, codes := range feed.Codes {
			for _, code := range codes {
				if code.Element != "" {
					want[semreg.DefinitionID(code.Element)] = true
				}
				reading := CodeReading(feed, code.Value, "")
				reading.Family = family
				check(feed, reading)
			}
		}
	}
	if !reflect.DeepEqual(published, want) || candidates == 0 {
		t.Fatalf("published %v with %d candidates, want %v", published, candidates, want)
	}
	t.Logf("%d elements published, all promoted", len(published))
}

func TestStaleFactKeepsItsFreshnessWhenPromoted(t *testing.T) {
	statement := boundStatement(t)
	statement.DHWReadings[0].EvaluatedAt = statement.DHWReadings[0].ReceivedAt.Add(time.Minute)
	for _, fact := range publishStatement(t, statement, nil).FactUpserts {
		want := semreg.FreshnessFresh
		if fact.Key.FactID == "thermal.measurement.dhw_temperature" {
			want = semreg.FreshnessStale
		}
		if fact.Quality.Freshness != want || fact.Quality.Promotion != semreg.PromotionPromoted {
			t.Errorf("%s quality = %+v", fact.Key.FactID, fact.Quality)
		}
	}
}

func TestFactsStayUnpromotedWithoutQualifiedLink(t *testing.T) {
	assertUnpromoted := func(t *testing.T, batch semreg.PublicationBatch, binding semreg.NativeBindingID, facts int) {
		t.Helper()
		seen := 0
		for _, fact := range batch.FactUpserts {
			if binding != "" && *fact.BindingID != binding {
				continue
			}
			seen++
			if fact.Quality.Promotion != semreg.PromotionUnpromoted {
				t.Errorf("%s was promoted", fact.Key.FactID)
			}
		}
		if seen != facts {
			t.Fatalf("published %d facts, want %d", seen, facts)
		}
	}
	t.Run("operator label is not a device identity", func(t *testing.T) {
		statement := boundStatement(t)
		statement.ControllerSerial, statement.OperatorLabel = "", "label"
		batch := publishStatement(t, statement, nil)
		for _, link := range batch.IdentityLinkUpserts {
			if link.State != semreg.LinkCandidate {
				t.Errorf("link %+v", link)
			}
		}
		assertUnpromoted(t, batch, "", 2)
	})
	t.Run("unqualified operator link", func(t *testing.T) {
		statement := boundStatement(t)
		_, index, _ := buildResources(statement, originStamp{})
		for _, resource := range []semreg.ResourceID{index.hotWater, index.system} {
			binding := semreg.NativeBindingID("binding." + string(resource))
			link := semreg.IdentityLink{AssetID: "asset.thermal.fixed", BindingID: binding, State: semreg.LinkCandidate, Revision: "2",
				Resource: &resource, Basis: []semreg.EvidenceRef{testEvidenceRef("operator")}}
			publisher := &Publisher{}
			session := &recordingSession{links: func([]semreg.NativeBinding) []semreg.IdentityLink { return []semreg.IdentityLink{link} }}
			publishTo(t, publisher, session, statement)
			assertUnpromoted(t, session.staged[0], binding, 1)
			// The committed link stays unqualified while it is no longer pending.
			session.links = nil
			later := boundStatement(t)
			for _, readings := range [][]DHWReading{later.DHWReadings, later.ControllerReadings} {
				readings[0].ReceivedAt = readings[0].ReceivedAt.Add(time.Second)
				readings[0].EvaluatedAt = readings[0].ReceivedAt
			}
			publishTo(t, publisher, session, later)
			assertUnpromoted(t, session.staged[1], binding, 1)
			// Qualifying the link republishes the same observation as promoted.
			link.State, link.Revision = semreg.LinkQualified, "3"
			session.links = func([]semreg.NativeBinding) []semreg.IdentityLink { return []semreg.IdentityLink{link} }
			publishTo(t, publisher, session, later)
			facts := session.staged[2].FactUpserts
			if len(facts) != 1 || *facts[0].BindingID != binding || facts[0].Quality.Promotion != semreg.PromotionPromoted || facts[0].Revision != "3" {
				t.Fatalf("qualified operator link republished %+v", facts)
			}
		}
	})
}

func publishTo(t *testing.T, publisher *Publisher, session semdriver.Session, statement Statement) {
	t.Helper()
	if err := publisher.Publish(context.Background(), session, statement); err != nil {
		t.Fatal(err)
	}
}

// Join fields, and the production mutation each assertion catches:
//   - zone, circuit and cylinder instance: two instances each. A join keyed by list position or by another group's slot swaps or drops one.
//   - hot water, system and boiler: one resource each. Reusing the root or a sibling returns another identifier.
//   - controller serial: the parent of every resource. A retained join keeps the identifiers of the old serial.
//   - generator serial: the boiler resource. Falling back to the unnamed generator position returns an identifier without it.
//   - operator link target: each bound record. Ignoring the carried or the committed link returns the built resource.
func TestPublishedResourcesNameTheCommittedPublication(t *testing.T) {
	statement := boundStatement(t)
	statement.Cylinders = []Cylinder{{Instance: 4}, {Instance: 0}}
	statement.ControllerReadings = append(statement.ControllerReadings,
		positionReading(Reading{Present: true, Family: "controller-700", Group: 2, Instance: 1, Register: 0x0024, Text: "12"}))
	want := func(serial string) PublishedResources {
		parent := string(testID("controller", "", serial))
		return PublishedResources{
			Zones:     map[byte]semreg.ResourceID{0: testID("zone", parent, testSlot(3, 0)), 1: testID("zone", parent, testSlot(3, 1))},
			Circuits:  map[byte]semreg.ResourceID{0: testID("circuit", parent, testSlot(2, 0)), 1: testID("circuit", parent, testSlot(2, 1))},
			Cylinders: map[byte]semreg.ResourceID{0: testID("store", parent, testSlot(5, 0)), 4: testID("store", parent, testSlot(5, 4))},
			Pumps: map[byte]semreg.ResourceID{
				1: testID("pump", string(testID("circuit", parent, testSlot(2, 1))), testSlot(2, 1)+"/pump"),
			},
			HotWater: testID("hot-water", parent, testSlot(1, 0)), System: testID("system", parent, testSlot(0, 0)),
			Boiler: testID("generator", parent, "generator-serial"),
		}
	}
	publisher, session := &Publisher{}, &recordingSession{}
	expect := func(label string, want PublishedResources) {
		t.Helper()
		if got := publisher.PublishedResources(); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: join %+v, want %+v", label, got, want)
		}
	}
	expect("before the first publication", PublishedResources{})
	publishTo(t, publisher, session, statement)
	expect("published", want("serial-alpha"))
	for _, id := range []semreg.ResourceID{publisher.PublishedResources().Boiler, publisher.PublishedResources().Cylinders[4]} {
		if _, ok := resourcesByID(t, session.staged[0])[id]; !ok {
			t.Fatalf("%s is not in the batch", id)
		}
	}

	unbound := statement
	unbound.ZoneBindings, unbound.CircuitBindings, unbound.ControllerReadings, unbound.DHWReadings = nil, nil, nil, nil
	publishTo(t, publisher, session, unbound)
	noReadings := want("serial-alpha")
	noReadings.Pumps = map[byte]semreg.ResourceID{}
	expect("published without position bindings or readings", noReadings)

	failing := statement
	failing.ControllerSerial = "serial-beta"
	if err := publisher.Publish(context.Background(), refusingSession{session}, failing); err == nil {
		t.Fatal("refused commit succeeded")
	}
	expect("after a refused commit", noReadings)
	publishTo(t, publisher, session, failing)
	expect("changed controller serial", want("serial-beta"))

	unnamed := statement
	unnamed.GeneratorSerial = ""
	publishTo(t, publisher, session, unnamed)
	noBoiler := want("serial-alpha")
	noBoiler.Boiler = ""
	expect("generator without a serial", noBoiler)

	noSerial := statement
	noSerial.ControllerSerial = ""
	publishTo(t, publisher, session, noSerial)
	expect("controller without a serial", PublishedResources{})
	publishTo(t, publisher, session, unbound)
	publishTo(t, publisher, session, statement)
	publishTo(t, publisher, session, Statement{})
	expect("lost root", PublishedResources{})
}

func TestPublishedResourcesOfGeneratorRoot(t *testing.T) {
	publisher, session := &Publisher{}, &recordingSession{}
	statement := Statement{GeneratorPresent: true, GeneratorSerial: "generator-serial"}
	publishTo(t, publisher, session, statement)
	root := testID("generator", "", "generator-serial")
	if got := publisher.PublishedResources().Boiler; got != root {
		t.Fatalf("generator root = %s, want %s", got, root)
	}
	target := testID("system", string(root), testSlot(0, 0))
	session.links = func([]semreg.NativeBinding) []semreg.IdentityLink {
		return []semreg.IdentityLink{{AssetID: "asset.thermal.fixed", BindingID: testBinding(root), State: semreg.LinkQualified,
			Revision: "2", Resource: &target, Basis: []semreg.EvidenceRef{testEvidenceRef("operator")}}}
	}
	publishTo(t, publisher, session, statement)
	if got := publisher.PublishedResources().Boiler; got != target {
		t.Fatalf("moved generator root = %s, want %s", got, target)
	}
}

func TestPublishedResourcesFollowOperatorLinks(t *testing.T) {
	statement := boundStatement(t)
	_, index, _ := buildResources(statement, originStamp{})
	target := index.members[len(index.members)-1].id
	for name, moved := range map[string]struct {
		resource semreg.ResourceID
		read     func(PublishedResources) semreg.ResourceID
	}{
		"zone":      {index.zones[1], func(r PublishedResources) semreg.ResourceID { return r.Zones[1] }},
		"circuit":   {index.circuits[1], func(r PublishedResources) semreg.ResourceID { return r.Circuits[1] }},
		"hot water": {index.hotWater, func(r PublishedResources) semreg.ResourceID { return r.HotWater }},
		"system":    {index.system, func(r PublishedResources) semreg.ResourceID { return r.System }},
	} {
		t.Run(name, func(t *testing.T) {
			publisher, session := &Publisher{}, &recordingSession{}
			expect := func(label string, want semreg.ResourceID) {
				t.Helper()
				if got := moved.read(publisher.PublishedResources()); got != want {
					t.Fatalf("%s: %s, want %s", label, got, want)
				}
			}
			publishTo(t, publisher, session, statement)
			expect("built", moved.resource)
			link := semreg.IdentityLink{AssetID: "asset.thermal.fixed", BindingID: semreg.NativeBindingID("binding." + string(moved.resource)),
				State: semreg.LinkQualified, Revision: "2", Resource: &target, Basis: []semreg.EvidenceRef{testEvidenceRef("operator")}}
			session.links = func([]semreg.NativeBinding) []semreg.IdentityLink { return []semreg.IdentityLink{link} }
			publishTo(t, publisher, session, statement)
			expect("pending link", target)
			session.links = nil
			publishTo(t, publisher, session, statement)
			expect("committed link", target)
			unbound := statement
			unbound.ZoneBindings, unbound.CircuitBindings, unbound.ControllerReadings, unbound.DHWReadings = nil, nil, nil, nil
			publishTo(t, publisher, session, unbound)
			expect("committed link without a new binding", target)
			link.State, link.Revision = semreg.LinkWithdrawn, "3"
			session.links = func([]semreg.NativeBinding) []semreg.IdentityLink { return []semreg.IdentityLink{link} }
			publishTo(t, publisher, session, statement)
			expect("withdrawn link", "")
		})
	}
}

type refusingSession struct{ *recordingSession }

func (s refusingSession) Publisher() semdriver.Publisher { return s }
func (s refusingSession) Begin(ctx context.Context) (semdriver.PublicationTransaction, error) {
	tx, err := s.recordingSession.Begin(ctx)
	return refusingTransaction{tx}, err
}

type refusingTransaction struct {
	semdriver.PublicationTransaction
}

func (refusingTransaction) Commit(context.Context) error { return errors.New("refused") }
