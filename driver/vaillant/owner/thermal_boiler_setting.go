package owner

import (
	"context"
	"encoding/binary"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/writes"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

type boilerCeilingOwner struct {
	route    boilerConfigRoute
	session  semdriver.Session
	register uint16
}

type boilerCeilingSample struct {
	owner    boilerCeilingOwner
	value    int16
	reply    []byte
	received time.Time
	freshFor time.Duration
}

func (p *vaillantSemanticPoller) boilerCeilingOwner(ctx context.Context, request protocol.Frame, register uint16) (boilerCeilingOwner, bool) {
	if heat.BoilerCeilingOperation(register) == "" {
		return boilerCeilingOwner{}, false
	}
	p.mu.Lock()
	session := p.installationSession
	p.mu.Unlock()
	if session == nil {
		return boilerCeilingOwner{}, false
	}
	witness := p.nativeDeviceWitness(request.Target)
	if witness.IdentityAuthority.Manufacturer != "VAILLANT" {
		return boilerCeilingOwner{}, false
	}
	device, found := p.reg.LookupEntrySnapshot(request.Target)
	if !found || !isBoilerDeviceSnapshotCandidate(device) {
		return boilerCeilingOwner{}, false
	}
	route, ok := (boundBoilerConfig{poller: p, target: request.Target, authority: witness.IdentityAuthority}).route(ctx)
	return boilerCeilingOwner{route, session, register}, ok && route.source == request.Source && route.witness == witness
}

func (b boilerCeilingOwner) retain(reply *protocol.Frame) (boilerCeilingSample, bool) {
	if reply == nil || !b.current(false) {
		return boilerCeilingSample{}, false
	}
	value, ok := native.BoilerTemperatureReadback(reply.Data, b.register)
	if !ok {
		return boilerCeilingSample{}, false
	}
	p := b.route.poller
	// The native watch cache uses the generic B509 read policy. The setting
	// observation uses the existing configuration profile of its owning pulse.
	watch := semanticReadWatchDescriptorDefault(engine.NewB509WatchKey(b.route.target, b.register))
	watch.SemanticClass, watch.FreshnessProfile, watch.DirectApplyPolicy = semanticReadConfigDescriptorPolicy()
	freshFor, err := watch.EffectiveFreshnessTTL(EngineCollaborator{})
	if err != nil {
		return boilerCeilingSample{}, false
	}
	sample := boilerCeilingSample{b, value, slices.Clone(reply.Data), p.now(), freshFor}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.boilerCeilings == nil {
		p.boilerCeilings = make(map[uint16]boilerCeilingSample)
	}
	if p.boilerCeilingClock.IsZero() {
		p.boilerCeilingClock = sample.received
	}
	p.boilerCeilings[b.register] = sample
	return sample, true
}

func (p *vaillantSemanticPoller) thermalBoilerCeilings(session semdriver.Session, draft thermalDraft, statement heat.Statement) []heat.BoilerCeiling {
	p.mu.Lock()
	samples := make([]boilerCeilingSample, 0, len(p.boilerCeilings))
	for _, sample := range p.boilerCeilings {
		samples = append(samples, sample)
	}
	start := p.boilerCeilingClock
	p.mu.Unlock()
	now := p.now()
	var ceilings []heat.BoilerCeiling
	for _, sample := range samples {
		owner := sample.owner
		if owner.session != session || owner.route.target != draft.boilerAddress ||
			owner.route.witness.IdentityAuthority.SerialNumber != strings.ToUpper(strings.TrimSpace(statement.GeneratorSerial)) || !owner.current(true) {
			continue
		}
		kelvin, ok := thermalKelvinFromCelsius(thermalDecimal(big.NewInt(int64(sample.value)*625), -4))
		if !ok {
			continue
		}
		min, max, found := native.BoilerTemperatureBounds(owner.register)
		if !found {
			continue
		}
		ceilings = append(ceilings, heat.BoilerCeiling{
			Reading: heat.DHWReading{Reading: heat.Reading{Register: owner.register}, Reply: sample.reply,
				ReceivedAt: sample.received, EvaluatedAt: now, ClockStart: start, FreshFor: sample.freshFor, RetainFor: p.dhwStaleTTL},
			Quantity: semreg.Quantity{Unit: thermalKelvin, Number: kelvin}, MinCelsius: min, MaxCelsius: max, Executor: owner,
		})
	}
	return ceilings
}

func (b boilerCeilingOwner) current(requireFresh bool) bool {
	if !b.route.current() {
		return false
	}
	p := b.route.poller
	p.mu.Lock()
	session, sample := p.installationSession, p.boilerCeilings[b.register]
	p.mu.Unlock()
	age := p.now().Sub(sample.received)
	return session == b.session && (!requireFresh || (sample.owner == b && age >= 0 && age < sample.freshFor && age < p.dhwStaleTTL))
}

func (b boilerCeilingOwner) Execute(ctx context.Context, dispatch semdriver.Dispatch) (semdriver.Completion, error) {
	p := b.route.poller
	p.pollMu.Lock()
	defer p.pollMu.Unlock()
	if dispatch.Request.Operation.ID != heat.BoilerCeilingOperation(b.register) || !b.current(true) {
		return writes.BoilerTemperatureNotSent(), nil
	}
	min, max, _ := native.BoilerTemperatureBounds(b.register)
	payload, ok := writes.BoilerTemperaturePayload(dispatch.ExpectedEffect.Expected, min, max)
	if !ok {
		return writes.BoilerTemperatureNotSent(), nil
	}
	liveCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(b.route.installation, cancel)
	defer stop()
	defer cancel()
	completion, sample, observed := b.exchange(liveCtx, dispatch, payload)
	if !observed {
		if completion.Dispatch.PossibleSideEffect && completion.Outcome != operation.OutcomeNoEffect {
			_, err := p.publishThermalGraph()
			return completion, err
		}
		return completion, nil
	}
	if !b.current(true) {
		return completion, nil
	}
	published, err := p.publishThermalGraph()
	if !published || !b.current(true) {
		return completion, err
	}
	relation, outcome := operation.ReadbackContradicts, operation.OutcomeConflict
	if uint16(sample.value) == binary.LittleEndian.Uint16(payload) {
		relation, outcome = operation.ReadbackConfirms, operation.OutcomeApplied
	}
	route := dispatch.Route
	completion.Readback = &operation.Readback{Relation: relation, BindingID: route.BindingID,
		SourceID: route.SourceID, SourceEpochID: route.SourceEpochID, DriverGeneration: route.DriverGeneration}
	if !attachSettingReadback(liveCtx, b.session, dispatch, &completion, sample.received, p.now) || !b.current(true) {
		completion.Readback, completion.ReadbackSnapshot, completion.OutcomeEvidence = nil, nil, nil
		return completion, nil
	}
	completion.Outcome = outcome
	return completion, nil
}

func (b boilerCeilingOwner) exchange(ctx context.Context, dispatch semdriver.Dispatch, payload []byte) (semdriver.Completion, boilerCeilingSample, bool) {
	p := b.route.poller
	p.readMu.Lock()
	defer p.readMu.Unlock()
	if !b.current(true) || !settingDispatchCurrent(ctx, b.session, dispatch) {
		return writes.BoilerTemperatureNotSent(), boilerCeilingSample{}, false
	}
	reqCtx, cancel := context.WithTimeout(ctx, b.route.timeout)
	defer cancel()
	completion, reply := writes.ExchangeBoilerTemperature(reqCtx, p.bus, b.route.source, b.route.target, b.register, payload,
		b.current, func() { p.fenceB509WriteConfirmShadow(b.route.target, b.register) }, native.BoilerConfigWriteAcknowledged)
	sample, ok := b.retain(reply)
	return completion, sample, ok
}
