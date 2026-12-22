package heat

import (
	"context"
	"testing"
	"time"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/thermal"
)

func TestControllerFactsUseExactPositionBindings(t *testing.T) {
	at := time.Unix(1, 0)
	read := func(group, instance byte, register uint16, value string) DHWReading {
		return DHWReading{
			Reading:    Reading{Present: true, Family: "controller-720", Group: group, Instance: instance, Register: register, Text: value},
			Reply:      []byte{2, group, byte(register), byte(register >> 8), 0},
			ReceivedAt: at, EvaluatedAt: at, ClockStart: at, FreshFor: time.Minute, RetainFor: 2 * time.Minute,
		}
	}
	statement := Statement{
		ControllerPresent: true, ControllerSerial: t.Name(),
		Zones: []Zone{{Instance: 1}, {Instance: 2}}, Circuits: []Circuit{{Instance: 1}},
		ZoneBindings: []byte{1}, CircuitBindings: []byte{1},
		ControllerReadings: []DHWReading{
			read(0, 0, 0x0073, "7.25"), read(2, 1, 0x0008, "41.5"), read(3, 1, 0x0022, "19.5"),
			read(3, 2, 0x0022, "21"), read(3, 1, 0x0014, "22"),
		},
	}
	publisher, session := &Publisher{}, &recordingSession{}
	publish := func() semreg.PublicationBatch {
		t.Helper()
		if err := publisher.Publish(context.Background(), session, statement); err != nil {
			t.Fatal(err)
		}
		return session.staged[len(session.staged)-1]
	}
	initial := publish()
	want := map[semreg.DefinitionID]semreg.Decimal{
		"thermal.measurement.outdoor_air_temperature":  {Coefficient: "2804", Exponent10: -1},
		"thermal.measurement.circuit_flow_temperature": {Coefficient: "31465", Exponent10: -2},
		"thermal.setpoint.temperature_setpoint":        {Coefficient: "29265", Exponent10: -2},
	}
	if len(initial.FactUpserts) != len(want) {
		t.Fatalf("published %d facts, wanted %d", len(initial.FactUpserts), len(want))
	}
	var zone semreg.CandidateID
	for _, fact := range initial.FactUpserts {
		if err := fact.Validate(); err != nil {
			t.Fatal(err)
		}
		if err := thermal.New().ValidateFact(fact.Key, fact.Value); err != nil {
			t.Fatal(err)
		}
		link := linkByBinding(t, initial.IdentityLinkUpserts, *fact.BindingID)
		if link.Resource == nil || *fact.Key.Dimensions[0].Value.Text != string(*link.Resource) ||
			link.State != semreg.LinkQualified || fact.Quality.Promotion != semreg.PromotionPromoted || fact.Value.Quantity.Number != want[fact.Key.FactID] {
			t.Fatalf("incorrect candidate or resource: %+v, %+v", fact, link)
		}
		if fact.Key.FactID == "thermal.setpoint.temperature_setpoint" {
			zone = fact.CandidateID
		}
	}
	statement.ZoneBindings = nil
	absent := publish()
	if len(absent.FactUpserts) != 0 || len(absent.FactWithdrawals) != 1 || absent.FactWithdrawals[0] != zone {
		t.Fatalf("zone lost its binding but did not withdraw alone: %+v", absent)
	}
}

func TestControllerOverrunRequiresItsAddressedZoneBinding(t *testing.T) {
	at := time.Unix(1, 0)
	code := 3
	statement := Statement{
		ControllerPresent: true, ControllerSerial: t.Name(), Zones: []Zone{{Instance: 1}, {Instance: 2}},
		ZoneBindings: []byte{2},
		ControllerReadings: []DHWReading{
			{
				Reading:    Reading{Present: true, Family: "controller-700", Group: 0, Register: 0x0073, Text: "10"},
				Reply:      []byte{0, 0, 0x73, 0, 0, 0, 0x20, 0x41},
				ReceivedAt: at, EvaluatedAt: at, ClockStart: at, FreshFor: time.Minute, RetainFor: 2 * time.Minute,
			},
			{
				Reading:    Reading{Present: true, Family: "controller-700", Group: 3, Instance: 1, Register: 0x001b, Code: &code},
				Reply:      []byte{0, 1, 3, 0x1b, 0, 3, 0},
				ReceivedAt: at, EvaluatedAt: at, ClockStart: at, FreshFor: time.Minute, RetainFor: 2 * time.Minute,
			},
		},
	}
	publisher, session := &Publisher{}, &recordingSession{}
	if !ControllerFactRead(statement.ControllerReadings[1].Reading) {
		t.Fatal("addressed overrun cannot enter acquisition")
	}
	if err := publisher.Publish(context.Background(), session, statement); err != nil {
		t.Fatal(err)
	}
	if facts := session.staged[0].FactUpserts; len(facts) != 1 || facts[0].Key.FactID != "thermal.measurement.outdoor_air_temperature" {
		t.Fatalf("unbound source published: %+v", facts)
	}
	statement.ZoneBindings = []byte{1, 2}
	if err := publisher.Publish(context.Background(), session, statement); err != nil {
		t.Fatal(err)
	}
	facts := session.staged[1].FactUpserts
	if len(facts) != 1 || facts[0].Key.FactID != "thermal.overrun.party" || facts[0].Value.Symbol == nil ||
		facts[0].Value.Symbol.Token != "active" {
		t.Fatalf("qualified-position overrun missing: %+v", facts)
	}
	if err := thermal.New().ValidateFact(facts[0].Key, facts[0].Value); err != nil {
		t.Fatal(err)
	}
}
