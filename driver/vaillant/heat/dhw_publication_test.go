package heat

import (
	"context"
	"testing"
	"time"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/thermal"
)

func TestDHWPublicationKeepsSiblingAndWithdrawsLostSubject(t *testing.T) {
	publisher, session := &Publisher{}, &recordingSession{}
	at := time.Unix(1, 0)
	makeReading := func(id, text string) DHWReading {
		feed, ok := FindFeed(DhwFeeds(), id)
		if !ok {
			t.Fatalf("missing feed %s", id)
		}
		return DHWReading{
			Reading: ReadingOf(feed, text, ""), Reply: []byte{1, 2, 3, 4},
			ReceivedAt: at, EvaluatedAt: at, ClockStart: at,
			FreshFor: time.Minute, RetainFor: 2 * time.Minute,
		}
	}
	statement := Statement{
		ControllerPresent: true, ControllerSerial: t.Name(), HotWater: true,
		DHWReadings: []DHWReading{makeReading("dhw.temperature", "45"), makeReading("dhw.setpoint", "50")},
	}
	publish := func() semreg.PublicationBatch {
		t.Helper()
		if err := publisher.Publish(context.Background(), session, statement); err != nil {
			t.Fatal(err)
		}
		return session.staged[len(session.staged)-1]
	}
	batch := publish()
	if len(batch.FactUpserts) != 2 || len(batch.BindingUpserts) != 2 || len(batch.IdentityLinkUpserts) != 2 {
		t.Fatalf("initial publication = %+v", batch)
	}
	want := map[semreg.DefinitionID]semreg.Decimal{
		"thermal.measurement.dhw_temperature":       {Coefficient: "31815", Exponent10: -2},
		"thermal.setpoint.dhw_temperature_setpoint": {Coefficient: "32315", Exponent10: -2},
	}
	for _, fact := range batch.FactUpserts {
		if err := fact.Validate(); err != nil {
			t.Fatal(err)
		}
		if err := thermal.New().ValidateFact(fact.Key, fact.Value); err != nil {
			t.Fatal(err)
		}
		link := linkByBinding(t, batch.IdentityLinkUpserts, *fact.BindingID)
		if link.Resource == nil || *fact.Key.Dimensions[0].Value.Text != string(*link.Resource) ||
			resourcesByID(t, batch)[*link.Resource].Kind != "resource.domestic_hot_water" ||
			fact.Value.Quantity.Unit != "unit.kelvin" || fact.Value.Quantity.Number != want[fact.Key.FactID] {
			t.Fatalf("incorrect DHW value or binding: %+v", fact)
		}
	}
	statement.DHWReadings[0].EvaluatedAt = at.Add(2 * time.Minute)
	statement.DHWReadings[1].EvaluatedAt = at.Add(time.Minute)
	partial := publish()
	if len(partial.FactUpserts) != 0 || len(partial.FactWithdrawals) != 1 || partial.FactWithdrawals[0] != batch.FactUpserts[1].CandidateID {
		t.Fatalf("expiry of the temperature affected its sibling: %+v", partial)
	}
	statement = Statement{}
	lost := publish()
	if len(lost.FactUpserts) != 0 || len(lost.FactWithdrawals) != 1 || lost.FactWithdrawals[0] != batch.FactUpserts[0].CandidateID {
		t.Fatalf("removed subject still publishes its setting: %+v", lost)
	}
}

func TestDHWPublicationFollowsCommittedOperatorLink(t *testing.T) {
	publisher, session := &Publisher{}, &recordingSession{}
	at := time.Unix(1, 0)
	statement := Statement{ControllerPresent: true, ControllerSerial: t.Name(), HotWater: true}
	for _, id := range []string{"dhw.temperature", "dhw.setpoint"} {
		feed, ok := FindFeed(DhwFeeds(), id)
		if !ok {
			t.Fatalf("missing feed %s", id)
		}
		statement.DHWReadings = append(statement.DHWReadings, DHWReading{
			Reading: ReadingOf(feed, "45", ""), Reply: []byte{1, 2, 3, 4},
			ReceivedAt: at, EvaluatedAt: at, ClockStart: at,
			FreshFor: time.Minute, RetainFor: 2 * time.Minute,
		})
	}
	_, index, _ := buildResources(statement, originStamp{})
	binding := semreg.NativeBindingID("binding." + string(index.hotWater))
	target := index.hotWater
	operator := semreg.IdentityLink{
		BindingID: binding, AssetID: "asset.thermal.fixed", State: semreg.LinkQualified,
		Resource: &target, Basis: []semreg.EvidenceRef{evidenceRef("operator assignment")}, Revision: "1",
	}
	publish := func() semreg.PublicationBatch {
		t.Helper()
		if err := publisher.Publish(context.Background(), session, statement); err != nil {
			t.Fatal(err)
		}
		return session.staged[len(session.staged)-1]
	}
	session.links = func([]semreg.NativeBinding) []semreg.IdentityLink { return []semreg.IdentityLink{operator} }
	initial := publish()
	if len(initial.FactUpserts) != 2 || linkByBinding(t, initial.IdentityLinkUpserts, binding).State != semreg.LinkQualified {
		t.Fatalf("qualification batch = %+v", initial)
	}
	session.links = nil
	session.committedOperator = binding
	unchanged := publish()
	if hasBindingLink(unchanged.IdentityLinkUpserts, binding) || len(unchanged.FactUpserts) != 0 || len(unchanged.FactWithdrawals) != 0 {
		t.Fatalf("second publication disturbed committed DHW candidates: %+v", unchanged)
	}
	for i := range statement.DHWReadings {
		statement.DHWReadings[i].ReceivedAt = at.Add(time.Second)
		statement.DHWReadings[i].EvaluatedAt = at.Add(time.Second)
	}
	updated := publish()
	if hasBindingLink(updated.IdentityLinkUpserts, binding) || len(updated.FactUpserts) != 2 || len(updated.FactWithdrawals) != 0 {
		t.Fatalf("fresh observations under committed DHW mapping: %+v", updated)
	}
	for i, fact := range updated.FactUpserts {
		if fact.CandidateID != initial.FactUpserts[i].CandidateID || fact.Times.ReceivedAt == initial.FactUpserts[i].Times.ReceivedAt {
			t.Fatalf("candidate did not update in place: %+v", fact)
		}
	}
	operator.Resource = &index.root
	operator.Revision = "2"
	session.committedOperator = ""
	session.links = func([]semreg.NativeBinding) []semreg.IdentityLink { return []semreg.IdentityLink{operator} }
	remapped := publish()
	if len(remapped.FactUpserts) != 0 || len(remapped.FactWithdrawals) != 2 {
		t.Fatalf("remapping away from DHW did not withdraw both candidates: %+v", remapped)
	}
	session.links = nil
	session.committedOperator = binding
	if batch := publish(); hasBindingLink(batch.IdentityLinkUpserts, binding) || len(batch.FactUpserts) != 0 {
		t.Fatalf("committed remapping revived DHW candidates: %+v", batch)
	}
}
