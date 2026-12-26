package heat

import (
	"context"
	"testing"
	"time"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/thermal"
)

// Heat-pump reading identity fields, and the production mutation each assertion
// catches:
//   - pump serial: the refrigerant and compressor resources of that pump. A fact bound by any other field, or to the first pump, lands on pump-a.
//   - selector: the feed. A feed chosen by another field publishes another element.
//   - instance: the single instance of the feeds. Ignoring it publishes the reading of instance 1.
//   - stale: a missed next read. Ignoring it publishes the old value as fresh.
func TestPumpReadingsFeedTheResourcesOfTheirHeatPump(t *testing.T) {
	at := time.Unix(1, 0)
	read := func(serial, selector, text string) DHWReading {
		return DHWReading{
			Reading: Reading{Present: true, Selector: selector, Text: text}, Reply: []byte{2, 1, 0, 0, 0, 0, 0, 0},
			ReceivedAt: at, EvaluatedAt: at, ClockStart: at, FreshFor: time.Minute, RetainFor: 15 * time.Minute,
			PumpSerial: serial,
		}
	}
	statement := baseStatement()
	statement.HeatPumps = []Pump{{Serial: "pump-a"}, {Serial: "pump-serial"}}
	statement.PumpReadings = []DHWReading{
		read("pump-serial", "54 02 00 A7 0E", "-4"),
		read("pump-serial", "54 02 00 0D 0A", "58.7"),
		read("pump-serial", "54 02 00 6A 09", "12.2"),
		read("pump-unlisted", "54 02 00 A7 0E", "1"),
	}
	other := read("pump-a", "54 02 00 A7 0E", "1")
	other.Instance = 1
	statement.PumpReadings = append(statement.PumpReadings, other)

	publisher, session := &Publisher{}, &recordingSession{}
	publish := func() semreg.PublicationBatch {
		t.Helper()
		if err := publisher.Publish(context.Background(), session, statement); err != nil {
			t.Fatal(err)
		}
		return session.staged[len(session.staged)-1]
	}
	parent := string(testID("controller", "", "serial-alpha"))
	refrigerant := testID("refrigerant", parent, "refrigerant/pump-serial")
	compressor := testID("compressor", parent, "compressor/pump-serial")
	want := map[semreg.DefinitionID]struct {
		resource semreg.ResourceID
		number   semreg.Decimal
		unit     semreg.DefinitionID
	}{
		"thermal.measurement.refrigerant_evaporating_temperature": {refrigerant, semreg.Decimal{Coefficient: "26915", Exponent10: -2}, "unit.kelvin"},
		"thermal.measurement.compressor_speed":                    {compressor, semreg.Decimal{Coefficient: "587", Exponent10: -1}, "unit.reciprocal_second"},
		"thermal.measurement.refrigerant_high_side_pressure":      {refrigerant, semreg.Decimal{Coefficient: "1321325"}, "unit.pascal"},
	}
	initial := publish()
	if len(initial.FactUpserts) != len(want) {
		t.Fatalf("published %+v", initial.FactUpserts)
	}
	for _, fact := range initial.FactUpserts {
		expected := want[fact.Key.FactID]
		link := linkByBinding(t, initial.IdentityLinkUpserts, *fact.BindingID)
		if link.Resource == nil || *link.Resource != expected.resource || link.State != semreg.LinkQualified ||
			*fact.Key.Dimensions[0].Value.Text != string(expected.resource) ||
			fact.Value.Quantity.Number != expected.number || fact.Value.Quantity.Unit != expected.unit ||
			fact.Quality.Freshness != semreg.FreshnessFresh || fact.Quality.Promotion != semreg.PromotionPromoted ||
			fact.Quality.Qualification != semreg.QualificationCandidate || fact.FreshnessPolicy.FreshForNS != "60000000000" {
			t.Errorf("fact %+v through %+v", fact, link)
		}
		if err := fact.Validate(); err != nil {
			t.Error(err)
		}
		if err := thermal.New().ValidateFact(fact.Key, fact.Value); err != nil {
			t.Error(err)
		}
	}

	for i := range statement.PumpReadings {
		statement.PumpReadings[i].Stale = true
	}
	missed := publish()
	if len(missed.FactUpserts) != len(want) || len(missed.FactWithdrawals) != 0 {
		t.Fatalf("missed reads published %+v", missed)
	}
	for _, fact := range missed.FactUpserts {
		if fact.Quality.Freshness != semreg.FreshnessStale || fact.Times.ReceivedAt.UnixNanoseconds != "1000000000" {
			t.Errorf("missed read left %+v", fact)
		}
	}

	statement.PumpReadings = nil
	if gone := publish(); len(gone.FactUpserts) != 0 || len(gone.FactWithdrawals) != len(want) {
		t.Fatalf("readings that left did not withdraw their facts: %+v", gone)
	}
}
