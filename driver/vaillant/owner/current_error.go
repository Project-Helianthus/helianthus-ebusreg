package owner

import (
	"bytes"
	"context"
	"log"
	"strings"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	b503 "github.com/Project-Helianthus/helianthus-ebusgo/protocol/vaillant/b503"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type boilerFaultSample struct {
	binding registry.QualifiedIdentityContinuity
	target  byte
	symbol  string
	reply   []byte
	at      time.Time
}

func (p *vaillantSemanticPoller) boilerFlowReading() boilerFlowMark {
	if p == nil {
		return boilerFlowMark{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.boiler == nil || p.boiler.FlowTemperatureC == nil {
		return boilerFlowMark{}
	}
	return boilerFlowMark{
		celsius:    cloneFloat64Ptr(p.boiler.FlowTemperatureC),
		cached:     p.boilerFlowCached,
		observedAt: p.boilerFlowObservedAt,
	}
}

func (p *vaillantSemanticPoller) refreshCurrentError(ctx context.Context) {
	if p == nil {
		return
	}
	p.mu.Lock()
	controller := p.controller
	boiler := p.boilerAddress
	p.mu.Unlock()
	controllerRead := p.readCurrentError(ctx, controller)
	witness, binding := p.boilerFaultIdentity(boiler)
	boilerResult := p.readCurrentError(ctx, boiler)
	boilerRead := boilerResult.CurrentErrorRead
	symbol, known := heat.FaultFromCurrentError(controllerRead.CurrentErrorRead, boilerRead)
	boilerSymbol, boilerKnown := heat.FaultFromCurrentError(heat.CurrentErrorRead{}, boilerRead)
	_, currentBinding := p.boilerFaultIdentity(boiler)
	p.mu.Lock()
	if known {
		p.currentErrorFault = symbol
	}
	if boilerKnown && witness.Current &&
		binding == currentBinding && p.boilerAddress == boiler && p.installationSession != nil {
		if p.boilerFaultClock.IsZero() {
			p.boilerFaultClock = boilerResult.at
		}
		p.boilerFault = boilerFaultSample{binding, boiler, boilerSymbol, boilerResult.reply, boilerResult.at}
	}
	p.mu.Unlock()
	p.refreshHeatGeneratorFault()
}

func (p *vaillantSemanticPoller) boilerFaultIdentity(target byte) (registry.QualifiedIdentityWitness, registry.QualifiedIdentityContinuity) {
	var witness registry.QualifiedIdentityWitness
	var binding registry.QualifiedIdentityContinuity
	p.reg.WithCurrentQualifiedIdentityContinuity(target, func(current registry.QualifiedIdentityWitness, continuity registry.QualifiedIdentityContinuity) {
		if current.IdentityAuthority.Manufacturer == "VAILLANT" && isBoilerDeviceID(current.IdentityAuthority.DeviceID) {
			witness, binding = current, continuity
		}
	})
	return witness, binding
}

func (p *vaillantSemanticPoller) thermalBoilerFault(target byte, serial string) *heat.HeatGeneratorFault {
	witness, binding := p.boilerFaultIdentity(target)
	p.mu.Lock()
	sample, start := p.boilerFault, p.boilerFaultClock
	current := sample.symbol != "" && sample.target == target && p.boilerAddress == target &&
		witness.Current && binding == sample.binding &&
		witness.IdentityAuthority.SerialNumber == strings.ToUpper(strings.TrimSpace(serial))
	if !current {
		p.boilerFault = boilerFaultSample{}
	}
	p.mu.Unlock()
	if !current {
		return nil
	}
	return &heat.HeatGeneratorFault{
		Symbol: sample.symbol, Reply: sample.reply, ReceivedAt: sample.at, EvaluatedAt: p.now(),
		ClockStart: start, FreshFor: p.boilerSlowInterval, RetainFor: DefaultSemanticDHWStaleTTL,
	}
}

func (p *vaillantSemanticPoller) refreshHeatGeneratorFault() {
	p.mu.Lock()
	graph := p.thermalGraph
	publisher, ok := graph.(interface {
		PublishHeatGeneratorFault(context.Context, semdriver.Session, heat.Statement) error
	})
	ctx, session := p.installationCtx, p.installationSession
	draft := p.thermalDraftLocked()
	p.mu.Unlock()
	if !ok || session == nil || ctx == nil || ctx.Err() != nil {
		return
	}
	statement := p.thermalStatement(draft)
	statement.BoilerCeilings = p.thermalBoilerCeilings(session, draft, statement)
	statement.GeneratorFault = p.thermalBoilerFault(draft.boilerAddress, statement.GeneratorSerial)
	if err := publisher.PublishHeatGeneratorFault(ctx, session, statement); err != nil {
		log.Printf("semantic_heat_generator_fault_refresh_failed err=%v", err)
		return
	}
	p.joinPublishedResources(ctx, graph)
}

type currentErrorResult struct {
	heat.CurrentErrorRead
	reply []byte
	at    time.Time
}

func (p *vaillantSemanticPoller) readCurrentError(ctx context.Context, target byte) currentErrorResult {
	if p == nil || target == 0 || (p.bus == nil && p.sendFrameFn == nil) {
		return currentErrorResult{}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	p.mu.Lock()
	source := p.source
	p.mu.Unlock()
	p.readMu.Lock()
	response, err := p.sendSemanticFrame(ctx, protocol.Frame{
		FrameType: protocol.FrameTypeInitiatorTarget,
		Source:    source,
		Target:    target,
		Primary:   b503PrimaryByte,
		Secondary: b503SecondaryByte,
		Data:      append([]byte(nil), b503.EncodeCurrentError()...),
	})
	p.readMu.Unlock()
	result := currentErrorResult{CurrentErrorRead: heat.CurrentErrorRead{Present: true}}
	if err != nil || response == nil {
		return result
	}
	slots, decErr := b503.DecodeCurrentError(response.Data)
	if decErr != nil {
		return result
	}
	result.Admitted, result.Slots = true, slots
	result.reply, result.at = bytes.Clone(response.Data), p.now()
	return result
}
