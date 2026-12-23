package heat

import (
	"context"
	"slices"
	"strconv"
	"testing"
	"time"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/thermal"
)

var dhwSourceFields = []semreg.DefinitionID{
	"thermal.dhw.boost_state", "thermal.dhw.one_time_overrun", "thermal.dhw.heater_types", "thermal.dhw.heat_demand",
}

func dhwSourceReading(at time.Time) DHWReading {
	return DHWReading{
		Reading: Reading{Present: true}, Reply: []byte{1},
		ReceivedAt: at, EvaluatedAt: at, ClockStart: at, FreshFor: time.Minute, RetainFor: 2 * time.Minute,
	}
}

func dhwStateReading(at time.Time, family string, code int) DHWReading {
	read := dhwSourceReading(at)
	read.Family, read.Group, read.Register = family, 0x01, 0x000F
	read.Code, read.Text = &code, strconv.Itoa(code)
	return read
}

// publishedFacts returns the facts of the four hot-water fields after the
// batches, applying upserts and withdrawals in order.
func publishedFacts(t *testing.T, batches []semreg.PublicationBatch) map[semreg.DefinitionID]semreg.FactCandidate {
	t.Helper()
	held := map[semreg.CandidateID]semreg.FactCandidate{}
	for _, batch := range batches {
		for _, id := range batch.FactWithdrawals {
			delete(held, id)
		}
		for _, fact := range batch.FactUpserts {
			held[fact.CandidateID] = fact
		}
	}
	out := map[semreg.DefinitionID]semreg.FactCandidate{}
	for _, fact := range held {
		if slices.Contains(dhwSourceFields, fact.Key.FactID) {
			if _, twice := out[fact.Key.FactID]; twice {
				t.Fatalf("%s is published twice", fact.Key.FactID)
			}
			out[fact.Key.FactID] = fact
		}
	}
	return out
}

func symbolTokens(t *testing.T, fact semreg.FactCandidate) []string {
	t.Helper()
	if err := fact.Validate(); err != nil {
		t.Fatalf("%s: %v", fact.Key.FactID, err)
	}
	if err := thermal.New().ValidateFact(fact.Key, fact.Value); err != nil {
		t.Fatalf("%s: %v", fact.Key.FactID, err)
	}
	if fact.Value.Kind == semreg.ValueSymbol {
		if fact.Value.Symbol.Namespace != fact.Key.FactID {
			t.Fatalf("%s: symbol %+v", fact.Key.FactID, fact.Value.Symbol)
		}
		return []string{fact.Value.Symbol.Token}
	}
	if fact.Value.Kind != semreg.ValueSymbols || fact.Value.Symbols == nil {
		t.Fatalf("%s: value %+v", fact.Key.FactID, fact.Value)
	}
	tokens := []string{}
	for _, symbol := range fact.Value.Symbols {
		if symbol.Namespace != fact.Key.FactID || !symbol.Known {
			t.Fatalf("%s: symbol %+v", fact.Key.FactID, symbol)
		}
		tokens = append(tokens, symbol.Token)
	}
	return tokens
}

func expectFacts(t *testing.T, facts map[semreg.DefinitionID]semreg.FactCandidate, want map[semreg.DefinitionID][]string) {
	t.Helper()
	for _, field := range dhwSourceFields {
		tokens, wanted := want[field]
		fact, found := facts[field]
		if wanted != found {
			t.Fatalf("%s: published %t, want %t", field, found, wanted)
		}
		if wanted && !slices.Equal(symbolTokens(t, fact), tokens) {
			t.Fatalf("%s = %v, want %v", field, symbolTokens(t, fact), tokens)
		}
	}
}

func dhwSourceStatement(t *testing.T) Statement {
	return Statement{ControllerPresent: true, ControllerSerial: t.Name(), HotWater: true}
}

func publishDHWSources(t *testing.T, publisher *Publisher, session *recordingSession, statement Statement) semreg.PublicationBatch {
	t.Helper()
	if err := publisher.Publish(context.Background(), session, statement); err != nil {
		t.Fatal(err)
	}
	return session.staged[len(session.staged)-1]
}

func TestDHWSpecialFunctionStateFeedsBoostAndOverrun(t *testing.T) {
	at := time.Unix(1, 0)
	documented := []int{0, 3, 5, 6, 7, 8, 9, 10}
	for _, family := range []string{"controller-700", "controller-720"} {
		for _, code := range append(slices.Clone(documented), 1, 2, 4, 11, 255, 0x109, 65535) {
			t.Run(family+"/"+strconv.Itoa(code), func(t *testing.T) {
				statement := dhwSourceStatement(t)
				// The system resource is observed through a system register.
				system := dhwSourceReading(at)
				system.Family = family
				statement.ControllerReadings = []DHWReading{dhwStateReading(at, family, code), system}
				batch := publishDHWSources(t, &Publisher{}, &recordingSession{}, statement)
				want := map[semreg.DefinitionID][]string{}
				switch {
				case code == 9:
					want["thermal.dhw.boost_state"] = []string{"active"}
					want["thermal.dhw.one_time_overrun"] = []string{"running"}
				case slices.Contains(documented, code):
					want["thermal.dhw.boost_state"] = []string{"inactive"}
					want["thermal.dhw.one_time_overrun"] = []string{"inactive"}
				}
				expectFacts(t, publishedFacts(t, []semreg.PublicationBatch{batch}), want)
				// The system overrun of the same register is unchanged.
				overrun := slices.ContainsFunc(batch.FactUpserts, func(fact semreg.FactCandidate) bool {
					return fact.Key.FactID == "thermal.overrun.one_time_dhw"
				})
				if overrun != (code == 9) {
					t.Fatalf("system one-time overrun published = %t for code %d", overrun, code)
				}
			})
		}
	}
}

func TestDHWSpecialFunctionFailedOrForeignReadFeedsNothing(t *testing.T) {
	at := time.Unix(1, 0)
	absent := dhwStateReading(at, "controller-700", 9)
	absent.Present = false
	failed := dhwStateReading(at, "controller-700", 9)
	failed.Failed = true
	group := dhwStateReading(at, "controller-700", 9)
	group.Group++
	instance := dhwStateReading(at, "controller-700", 9)
	instance.Instance++
	register := dhwStateReading(at, "controller-700", 9)
	register.Register--
	family := dhwStateReading(at, "controller-other", 9)
	for name, read := range map[string]DHWReading{
		"absent": absent, "failed": failed, "group": group, "instance": instance, "register": register, "family": family,
	} {
		t.Run(name, func(t *testing.T) {
			statement := dhwSourceStatement(t)
			statement.ControllerReadings = []DHWReading{read}
			batch := publishDHWSources(t, &Publisher{}, &recordingSession{}, statement)
			expectFacts(t, publishedFacts(t, []semreg.PublicationBatch{batch}), nil)
		})
	}
	// The row that keeps the value native stays as it was.
	feed, ok := FindFeed(DhwFeeds(), "dhw.special_function")
	if !ok || feed.Conversion != "namespace" || feed.Element != "" || feed.Codes != nil {
		t.Fatalf("native special-function row changed: %+v", feed)
	}
}

func TestDHWHeatSourcesOfTheHotWaterResource(t *testing.T) {
	at := time.Unix(1, 0)
	boiler := func(on bool) []DHWBoilerDemand {
		return []DHWBoilerDemand{{DHWReading: dhwSourceReading(at), Demand: on}}
	}
	pump := []DHWReading{dhwSourceReading(at)}
	for name, tc := range map[string]struct {
		boilers []DHWBoilerDemand
		pumps   []DHWReading
		want    map[semreg.DefinitionID][]string
	}{
		"no reading": {want: nil},
		"boiler on": {boilers: boiler(true), want: map[semreg.DefinitionID][]string{
			"thermal.dhw.heater_types": {"boiler"}, "thermal.dhw.heat_demand": {"boiler"}}},
		"boiler off": {boilers: boiler(false), want: map[semreg.DefinitionID][]string{
			"thermal.dhw.heater_types": {"boiler"}, "thermal.dhw.heat_demand": {}}},
		"heat pump": {pumps: pump, want: map[semreg.DefinitionID][]string{"thermal.dhw.heater_types": {"heat_pump"}}},
		"boiler and heat pump": {boilers: boiler(true), pumps: pump, want: map[semreg.DefinitionID][]string{
			"thermal.dhw.heater_types": {"boiler", "heat_pump"}, "thermal.dhw.heat_demand": {"boiler"}}},
	} {
		t.Run(name, func(t *testing.T) {
			statement := dhwSourceStatement(t)
			statement.DHWBoilerDemands, statement.DHWHeatPumps = tc.boilers, tc.pumps
			batch := publishDHWSources(t, &Publisher{}, &recordingSession{}, statement)
			expectFacts(t, publishedFacts(t, []semreg.PublicationBatch{batch}), tc.want)
		})
	}
}

func TestDHWStateAndSourcesEndWithTheirControllerAndReading(t *testing.T) {
	at := time.Unix(1, 0)
	full := func(t *testing.T) Statement {
		statement := dhwSourceStatement(t)
		statement.ControllerReadings = []DHWReading{dhwStateReading(at, "controller-700", 9)}
		statement.DHWBoilerDemands = []DHWBoilerDemand{{DHWReading: dhwSourceReading(at), Demand: true}}
		return statement
	}
	all := map[semreg.DefinitionID][]string{
		"thermal.dhw.boost_state": {"active"}, "thermal.dhw.one_time_overrun": {"running"},
		"thermal.dhw.heater_types": {"boiler"}, "thermal.dhw.heat_demand": {"boiler"},
	}
	start := func(t *testing.T) (*Publisher, *recordingSession, map[semreg.DefinitionID]semreg.FactCandidate) {
		publisher, session := &Publisher{}, &recordingSession{}
		batch := publishDHWSources(t, publisher, session, full(t))
		facts := publishedFacts(t, session.staged)
		expectFacts(t, facts, all)
		for field, fact := range facts {
			link := linkByBinding(t, batch.IdentityLinkUpserts, *fact.BindingID)
			if link.Resource == nil || *fact.Key.Dimensions[0].Value.Text != string(*link.Resource) ||
				resourcesByID(t, batch)[*link.Resource].Kind != "resource.domestic_hot_water" ||
				fact.Key.Dimensions[0].ID != "thermal.dimension.dhw" || fact.Quality.Qualification != semreg.QualificationCandidate {
				t.Fatalf("%s is not a candidate fact of the hot-water resource: %+v", field, fact)
			}
		}
		return publisher, session, facts
	}
	for name, change := range map[string]func(*Statement){
		"controller gone": func(s *Statement) {
			s.ControllerPresent, s.GeneratorPresent, s.GeneratorSerial = false, true, "generator"
		},
		"no hot-water circuit":       func(s *Statement) { s.HotWater = false },
		"nothing left":               func(s *Statement) { *s = Statement{} },
		"readings left the retained": func(s *Statement) { s.ControllerReadings, s.DHWBoilerDemands = nil, nil },
		"readings aged out": func(s *Statement) {
			s.ControllerReadings[0].EvaluatedAt = at.Add(2 * time.Minute)
			s.DHWBoilerDemands[0].EvaluatedAt = at.Add(2 * time.Minute)
		},
	} {
		t.Run(name, func(t *testing.T) {
			publisher, session, _ := start(t)
			statement := full(t)
			change(&statement)
			publishDHWSources(t, publisher, session, statement)
			expectFacts(t, publishedFacts(t, session.staged), nil)
		})
	}
	t.Run("another controller", func(t *testing.T) {
		publisher, session, before := start(t)
		statement := full(t)
		statement.ControllerSerial += " successor"
		publishDHWSources(t, publisher, session, statement)
		after := publishedFacts(t, session.staged)
		expectFacts(t, after, all)
		for field, fact := range after {
			if *fact.Key.Dimensions[0].Value.Text == *before[field].Key.Dimensions[0].Value.Text || fact.CandidateID == before[field].CandidateID {
				t.Fatalf("%s stayed on the earlier controller", field)
			}
		}
	})
	t.Run("demand changes in place", func(t *testing.T) {
		publisher, session, before := start(t)
		statement := full(t)
		statement.DHWBoilerDemands[0].Demand = false
		batch := publishDHWSources(t, publisher, session, statement)
		facts := publishedFacts(t, session.staged)
		if len(batch.FactUpserts) != 1 || facts["thermal.dhw.heat_demand"].CandidateID != before["thermal.dhw.heat_demand"].CandidateID {
			t.Fatalf("demand update = %+v", batch.FactUpserts)
		}
		if got := symbolTokens(t, facts["thermal.dhw.heat_demand"]); len(got) != 0 {
			t.Fatalf("demand = %v", got)
		}
	})
	t.Run("a second source joins the set", func(t *testing.T) {
		publisher, session, _ := start(t)
		statement := full(t)
		// The same receipt time and an equal reply: only the member is new.
		statement.DHWHeatPumps = []DHWReading{dhwSourceReading(at)}
		publishDHWSources(t, publisher, session, statement)
		got := symbolTokens(t, publishedFacts(t, session.staged)["thermal.dhw.heater_types"])
		if !slices.Equal(got, []string{"boiler", "heat_pump"}) {
			t.Fatalf("heater types = %v", got)
		}
	})
}
