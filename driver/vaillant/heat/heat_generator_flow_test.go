package heat

import (
	"context"
	"slices"
	"testing"
	"time"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

func TestHeatGeneratorFlowWithdrawalIsScopedAndRetryable(t *testing.T) {
	ctx := context.Background()
	admission, end := context.WithCancel(ctx)
	defer end()
	otherAdmission, endOther := context.WithCancel(ctx)
	defer endOther()
	p, session := &Publisher{}, &recordingSession{}
	statement := boundStatement(t)
	at := time.Unix(500, 0)
	statement.GeneratorFault = &GeneratorFault{Symbol: "present", ClockStart: at, ReceivedAt: at,
		EvaluatedAt: at, FreshFor: time.Minute, RetainFor: 2 * time.Minute}
	statement.GeneratorFlow = &GeneratorFlow{
		Quantity: semreg.Quantity{Unit: "unit.kelvin", Number: semreg.Decimal{Coefficient: "32315", Exponent10: -2}},
		Reply:    []byte{0x18, 0, 0x20, 0x03}, ClockStart: at, ReceivedAt: at, EvaluatedAt: at,
		Admission: admission, Current: func() bool { return admission.Err() == nil },
	}
	publishTo(t, p, session, statement)
	flow, fault := p.generatorFlow.id, p.generatorFault.id
	generator := p.PublishedResources().Boiler
	if flow == "" || fault == "" || generator == "" {
		t.Fatal("expected current generator, its flow, and its sibling fault")
	}

	if err := p.WithdrawHeatGeneratorFlow(ctx, session, otherAdmission); err != nil || len(session.staged) != 1 {
		t.Fatalf("unrelated admission touched the publication: %v", err)
	}
	faultOnly := statement
	faultOnly.GeneratorFlow = nil
	if err := p.PublishHeatGeneratorFault(ctx, session, faultOnly); err != nil || p.generatorFlow.id != flow {
		t.Fatalf("a fault-only update changed the measured flow: %v", err)
	}
	end()
	publishTo(t, p, session, statement)
	if p.generatorFlow.id != flow || len(session.staged[len(session.staged)-1].FactWithdrawals) != 0 {
		t.Fatal("an overtaken statement withdrew the committed reading")
	}
	if err := p.WithdrawHeatGeneratorFlow(ctx, refusingSession{session}, admission); err == nil || p.generatorFlow.id != flow {
		t.Fatalf("failed transaction lost the withdrawal: %v", err)
	}
	if err := p.WithdrawHeatGeneratorFlow(ctx, session, admission); err != nil {
		t.Fatal(err)
	}
	withdrawn := session.staged[len(session.staged)-1]
	if !slices.Equal(withdrawn.FactWithdrawals, []semreg.CandidateID{flow}) || len(withdrawn.FactUpserts) != 0 ||
		p.generatorFault.id != fault || p.PublishedResources().Boiler != generator {
		t.Fatalf("withdrawal changed another observation or resource: %+v", withdrawn)
	}
	publishTo(t, p, session, statement)
	if p.generatorFlow.id != "" {
		t.Fatal("the ended admission republished its reading")
	}
}
