package heat

import (
	"context"
	"time"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// HeatGeneratorFault carries an addressed boiler observation and its freshness policy.
type HeatGeneratorFault struct {
	Symbol                              string
	Reply                               []byte
	ReceivedAt, EvaluatedAt, ClockStart time.Time
	FreshFor, RetainFor                 time.Duration
}

type publishedGeneratorFault struct {
	id        semreg.CandidateID
	stamp     publishedDHW
	freshness semreg.Freshness
}

// PublishHeatGeneratorFault updates the thermal graph and the generator fault candidate independently of other facts.
func (p *Publisher) PublishHeatGeneratorFault(ctx context.Context, session semdriver.Session, statement Statement) error {
	return p.publishStatement(ctx, session, statement, true)
}

func (f publishedGeneratorFault) withdraw(batch *semreg.PublicationBatch) {
	if f.id != "" {
		batch.FactWithdrawals = append(batch.FactWithdrawals, f.id)
	}
}

func (p *Publisher) stageGeneratorFault(batch *semreg.PublicationBatch, fault *HeatGeneratorFault, published, generator semreg.ResourceID, binding semreg.NativeBindingID, links []semreg.IdentityLink, committed map[semreg.NativeBindingID]semreg.ResourceID) publishedGeneratorFault {
	previous := p.generatorFault
	if fault == nil || !fault.retained() || generator == "" || published != generator ||
		effectiveResource(binding, links, committed) != generator {
		previous.withdraw(batch)
		return publishedGeneratorFault{}
	}

	const id = "thermal.status.heat_generator_fault"
	field := thermalDefinition(id)
	subject := string(generator)
	key := semreg.FactKey{PackID: field.Pack.ID, PackVersion: field.Pack.Version, FactID: field.ID,
		Dimensions: []semreg.Dimension{{ID: "thermal.dimension.heat_generator", Value: semreg.Value{Kind: semreg.ValueText, Text: &subject}}}}
	candidate := readCandidate(batch, binding, Outcome{
		Feed: Feed{ID: "heat_generator_fault"}, Key: key, Grade: "Proven", Evidence: "B503 boiler current error",
		Value: symbolValue(id, fault.Symbol),
	}, DHWReading{
		Reading: Reading{Register: 1}, Reply: fault.Reply, ReceivedAt: fault.ReceivedAt,
		EvaluatedAt: fault.EvaluatedAt, ClockStart: fault.ClockStart, FreshFor: fault.FreshFor, RetainFor: fault.RetainFor,
	}, "ebusreg.boiler_fault.")
	candidate.Quality.Promotion = p.promotion(binding, generator, links, committed)
	if previous.id != candidate.CandidateID {
		previous.withdraw(batch)
		previous = publishedGeneratorFault{}
	}
	freshness := candidate.Quality.Freshness
	stamp := publicationStamp(candidate, false)
	stamp.revision = previous.stamp.revision
	if stamp != previous.stamp || freshness != previous.freshness {
		stamp.revision = nextObjectRevision(stamp.revision)
		candidate.Revision = stamp.revision
		batch.FactUpserts = append(batch.FactUpserts, candidate)
	}
	return publishedGeneratorFault{candidate.CandidateID, stamp, freshness}
}

func (f HeatGeneratorFault) retained() bool {
	age := f.EvaluatedAt.Sub(f.ReceivedAt)
	return (f.Symbol == "present" || f.Symbol == "clear") &&
		!f.ReceivedAt.Before(f.ClockStart) && f.FreshFor > 0 && f.FreshFor < f.RetainFor &&
		age >= 0 && age < f.RetainFor
}
