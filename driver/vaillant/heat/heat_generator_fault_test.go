package heat

import (
	"context"
	"slices"
	"testing"
	"time"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

func TestHeatGeneratorFaultSharesTheBoilerBindingAndWithdrawsIndependently(t *testing.T) {
	ctx := context.Background()
	p := &Publisher{}
	s := &recordingSession{}
	statement := boundStatement(t)
	wantGenerator, _, ok := DeviceResource(statement, false)
	if !ok {
		t.Fatal("fixture has no generator")
	}
	if err := p.Publish(ctx, s, statement); err != nil {
		t.Fatal(err)
	}
	if len(s.staged[0].FactUpserts) == 0 {
		t.Fatal("fixture has no sibling facts")
	}
	at := time.Unix(500, 0)
	statement.GeneratorFault = &HeatGeneratorFault{Symbol: "present", Reply: []byte{25, 0},
		ClockStart: at, ReceivedAt: at, EvaluatedAt: at, FreshFor: time.Minute, RetainFor: 2 * time.Minute}
	publish := func() semreg.PublicationBatch {
		t.Helper()
		if err := p.PublishHeatGeneratorFault(ctx, s, statement); err != nil {
			t.Fatal(err)
		}
		return s.staged[len(s.staged)-1]
	}
	created := publish()
	if len(created.FactUpserts) != 1 || len(created.FactWithdrawals) != 0 || p.PublishedResources().Boiler != wantGenerator {
		t.Fatalf("fault publication = %+v, boiler = %q", created, p.PublishedResources().Boiler)
	}
	fact := created.FactUpserts[0]
	if fact.BindingID == nil || *fact.BindingID != semreg.NativeBindingID("binding."+string(wantGenerator)) ||
		fact.Origin.BindingID == nil || *fact.Origin.BindingID != *fact.BindingID ||
		fact.Origin.SourceID == nil || *fact.Origin.SourceID != created.SourceID ||
		fact.SourceEpochID == nil || *fact.SourceEpochID != created.SourceEpochID ||
		fact.DriverGeneration == nil || *fact.DriverGeneration != created.DriverGeneration {
		t.Fatalf("fault provenance = %+v", fact)
	}
	link := linkByBinding(t, created.IdentityLinkUpserts, *fact.BindingID)
	sibling := p.PublishedResources().HotWater
	for _, step := range []struct {
		name        string
		state       semreg.LinkState
		destination semreg.ResourceID
	}{
		{"rebound", semreg.LinkQualified, "resource.generator.operator-selected"},
		{"withdrawn", semreg.LinkWithdrawn, ""},
	} {
		t.Run(step.name, func(t *testing.T) {
			s.links = func([]semreg.NativeBinding) []semreg.IdentityLink {
				operator := link
				operator.State, operator.Revision, operator.Resource = step.state, "3", nil
				if step.destination != "" {
					operator.Resource = &step.destination
				}
				return []semreg.IdentityLink{operator}
			}
			change := publish()
			withdrawals := []semreg.CandidateID{}
			if step.name == "rebound" {
				withdrawals = append(withdrawals, fact.CandidateID)
			}
			if len(change.FactUpserts) != 0 || !slices.Equal(change.FactWithdrawals, withdrawals) ||
				p.PublishedResources().Boiler != step.destination || p.PublishedResources().HotWater != sibling {
				t.Fatalf("link %s changed the wrong subject: upserts=%v withdrawals=%v resources=%+v",
					step.state, change.FactUpserts, change.FactWithdrawals, p.PublishedResources())
			}
		})
	}
}

func TestHeatGeneratorFaultRespectsTheBoilerRootOperatorLink(t *testing.T) {
	ctx := context.Background()
	for _, test := range []struct {
		name        string
		state       semreg.LinkState
		destination semreg.ResourceID
	}{
		{"committed rebind", semreg.LinkQualified, "resource.generator.operator-selected"},
		{"pending withdrawal", semreg.LinkWithdrawn, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			p, s := &Publisher{}, &recordingSession{}
			statement := Statement{GeneratorPresent: true, GeneratorSerial: "synthetic-boiler"}
			generator := testID("generator", "", statement.GeneratorSerial)
			binding := testBinding(generator)
			operator := semreg.IdentityLink{AssetID: "asset.thermal.fixed", BindingID: binding, State: test.state,
				Revision: "2", Basis: []semreg.EvidenceRef{testEvidenceRef("operator")}}
			rootLink := func(bindings []semreg.NativeBinding) []semreg.IdentityLink {
				for _, current := range bindings {
					if current.BindingID == binding {
						return []semreg.IdentityLink{operator}
					}
				}
				return nil
			}
			if test.destination != "" {
				operator.Resource = &test.destination
				s.links = rootLink
			}
			publishTo(t, p, s, statement)
			if test.destination != "" && p.PublishedResources().Boiler != test.destination {
				t.Fatalf("initial boiler resource = %q, want %q", p.PublishedResources().Boiler, test.destination)
			}
			at := time.Unix(500, 0)
			statement.GeneratorFault = &HeatGeneratorFault{Symbol: "present", Reply: []byte{25, 0}, ClockStart: at,
				ReceivedAt: at, EvaluatedAt: at, FreshFor: time.Minute, RetainFor: 2 * time.Minute}
			var withdrawals []semreg.CandidateID
			if test.state == semreg.LinkWithdrawn {
				publishTo(t, p, s, statement)
				initial := s.staged[len(s.staged)-1]
				if len(initial.FactUpserts) != 1 || p.PublishedResources().Boiler != generator {
					t.Fatalf("initial fault upserts = %v, boiler = %q", initial.FactUpserts, p.PublishedResources().Boiler)
				}
				withdrawals = []semreg.CandidateID{initial.FactUpserts[0].CandidateID}
				s.links = rootLink
			} else {
				s.links = nil
			}
			if err := p.PublishHeatGeneratorFault(ctx, s, statement); err != nil {
				t.Fatal(err)
			}
			change := s.staged[len(s.staged)-1]
			if p.PublishedResources().Boiler != test.destination || len(change.FactUpserts) != 0 ||
				!slices.Equal(change.FactWithdrawals, withdrawals) {
				t.Fatalf("boiler = %q, want %q, fault upserts = %d, withdrawals = %v, want %v",
					p.PublishedResources().Boiler, test.destination, len(change.FactUpserts), change.FactWithdrawals, withdrawals)
			}
		})
	}
}

func TestHeatGeneratorFaultRetriesARefusedWithdrawal(t *testing.T) {
	ctx := context.Background()
	p := &Publisher{}
	s := &recordingSession{}
	statement := Statement{GeneratorPresent: true, GeneratorSerial: "synthetic-boiler"}
	at := time.Unix(500, 0)
	statement.GeneratorFault = &HeatGeneratorFault{Symbol: "present", ClockStart: at, ReceivedAt: at,
		EvaluatedAt: at, FreshFor: time.Minute, RetainFor: 2 * time.Minute}
	if err := p.PublishHeatGeneratorFault(ctx, s, statement); err != nil {
		t.Fatal(err)
	}
	id := s.staged[0].FactUpserts[0].CandidateID
	statement = Statement{}
	if err := p.PublishHeatGeneratorFault(ctx, refusingSession{s}, statement); err == nil || err.Error() != "refused" {
		t.Fatalf("withdrawal error = %v", err)
	}
	if p.generatorFault.id != id || p.PublishedResources().Boiler == "" {
		t.Fatal("refused transaction cleared the committed publication")
	}
	if err := p.PublishHeatGeneratorFault(ctx, s, statement); err != nil {
		t.Fatal(err)
	}
	withdrawals := s.staged[len(s.staged)-1].FactWithdrawals
	if !slices.Equal(withdrawals, []semreg.CandidateID{id}) || p.PublishedResources().Boiler != "" {
		t.Fatalf("withdrawals = %v, resources = %+v", withdrawals, p.PublishedResources())
	}
}
