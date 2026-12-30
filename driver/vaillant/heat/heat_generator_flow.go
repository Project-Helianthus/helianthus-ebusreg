package heat

import (
	"context"
	"time"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

// GeneratorFlow is one flow temperature that the current heat generator reported,
// with the reply it came from, its receipt times and the source admission it was
// read under. Current reports whether that admission still permits publication.
type GeneratorFlow struct {
	Quantity                            semreg.Quantity
	RouteEvidence                       string
	Reply                               []byte
	ReceivedAt, EvaluatedAt, ClockStart time.Time
	Admission                           context.Context
	Current                             func() bool
}

type publishedGeneratorFlow struct {
	id        semreg.CandidateID
	stamp     publishedDHW
	admission context.Context
}

func (f publishedGeneratorFlow) withdraw(batch *semreg.PublicationBatch) {
	if f.id != "" {
		batch.FactWithdrawals = append(batch.FactWithdrawals, f.id)
	}
}

func (p *Publisher) stageGeneratorFlow(batch *semreg.PublicationBatch, flow *GeneratorFlow, published, generator semreg.ResourceID, binding semreg.NativeBindingID, links []semreg.IdentityLink, committed map[semreg.NativeBindingID]semreg.ResourceID) (publishedGeneratorFlow, bool) {
	previous := p.generatorFlow
	if flow == nil || flow.Current == nil || generator == "" || published != generator ||
		effectiveResource(binding, links, committed) != generator {
		previous.withdraw(batch)
		return publishedGeneratorFlow{}, false
	}
	if !flow.Current() {
		return previous, false
	}

	const name = "heat_generator_flow"
	field := thermalDefinition("thermal.measurement.heat_generator_flow_temperature")
	subject := string(generator)
	key := semreg.FactKey{PackID: field.Pack.ID, PackVersion: field.Pack.Version, FactID: field.ID,
		Dimensions: []semreg.Dimension{{ID: "thermal.dimension.heat_generator", Value: semreg.Value{Kind: semreg.ValueText, Text: &subject}}}}
	candidate := readCandidate(batch, binding, Outcome{
		Feed: Feed{ID: name}, Key: key, Grade: "Hypothesis", Evidence: flow.RouteEvidence,
		Value: &semreg.Value{Kind: semreg.ValueQuantity, Quantity: &flow.Quantity},
	}, DHWReading{
		Reading: Reading{Register: 0x1800}, Reply: flow.Reply, ReceivedAt: flow.ReceivedAt,
		EvaluatedAt: flow.EvaluatedAt, ClockStart: flow.ClockStart, FreshFor: 30 * time.Second, RetainFor: time.Minute,
	}, "ebusreg.boiler_flow.")
	candidate.Quality.Promotion = p.promotion(binding, generator, links, committed)

	if previous.id != candidate.CandidateID {
		previous.withdraw(batch)
		previous = publishedGeneratorFlow{}
	}
	before := len(batch.FactUpserts)
	stamp := stageReading(batch, &candidate, publicationStamp(candidate, false), previous.stamp)
	upsert := len(batch.FactUpserts) != before
	if upsert {
		stageSettingService(batch, operation.Route{
			BindingID: binding, ServiceInstance: semreg.ServiceInstanceID("service." + subject),
			SourceEpochID: batch.SourceEpochID, DriverGeneration: batch.DriverGeneration,
		}, generator, "thermal.service.heat_generator")
	}
	return publishedGeneratorFlow{candidate.CandidateID, stamp, flow.Admission}, upsert
}

// WithdrawHeatGeneratorFlow withdraws the published flow temperature when it was
// read under the given admission, and leaves every other observation in place. A
// failed transaction keeps the publication so that the withdrawal can be retried.
func (p *Publisher) WithdrawHeatGeneratorFlow(ctx context.Context, session semdriver.Session, admission context.Context) error {
	p.publishMu.Lock()
	defer p.publishMu.Unlock()
	flow := p.generatorFlow
	if flow.id == "" || flow.admission != admission {
		return nil
	}
	tx, err := session.Publisher().Begin(ctx)
	if semreg.ErrorIdentifier(err) == semreg.StaleDriverGeneration {
		// The host has ended this generation and owns cleanup of its publication.
		p.generatorFlow = publishedGeneratorFlow{}
		return nil
	}
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Abort(ctx)
		}
	}()
	batch, err := session.Prepare(func(batch *semreg.PublicationBatch) {
		if batch.Sequence == "" {
			batch.Sequence = p.nextSequence()
		}
		flow.withdraw(batch)
	})
	if err != nil {
		return err
	}
	if err := stageThermalBatch(tx, batch); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	committed = true
	p.generatorFlow = publishedGeneratorFlow{}
	return nil
}
