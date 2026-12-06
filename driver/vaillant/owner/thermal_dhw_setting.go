package owner

import (
	"context"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/input"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/writes"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

var dhwModeSelector = input.B524Selector{Opcode: input.OpcodeLocal, Group: 1, Instance: dhwInstance, Register: dhwOperationMode, Operation: input.OperationRead}

type dhwModeOwner struct {
	route   controllerConfigRoute
	session semdriver.Session
}

func (p *vaillantSemanticPoller) attachDHWModeExecutor(ctx context.Context, session semdriver.Session, target byte, readings []heat.DHWReading) {
	if p.bus == nil {
		return
	}
	for i := range readings {
		read := &readings[i]
		if read.Register != dhwOperationMode {
			continue
		}
		witness := p.nativeDeviceWitness(target)
		route := (boundControllerConfig{poller: p, target: target, authority: witness.IdentityAuthority}).route()
		executor := dhwModeOwner{route: route, session: session}
		p.mu.Lock()
		sample := p.dhwThermal.samples[dhwOperationMode]
		p.mu.Unlock()
		if route.witness == witness && sample.witness == witness && sample.result.AcquiredAt.Equal(read.ReceivedAt) &&
			executor.current(ctx, true) {
			read.ModeExecutor = executor
		}
	}
}

func (d dhwModeOwner) current(ctx context.Context, writable bool) bool {
	if !d.route.current(ctx, dhwModeSelector, writable) {
		return false
	}
	p := d.route.poller
	p.mu.Lock()
	defer p.mu.Unlock()
	sample := p.dhwThermal.samples[dhwOperationMode]
	return p.installationSession == d.session && p.dhw != nil && sample.witness == d.route.witness
}

func (d dhwModeOwner) Execute(ctx context.Context, dispatch semdriver.Dispatch) (semdriver.Completion, error) {
	p := d.route.poller
	p.pollMu.Lock()
	defer p.pollMu.Unlock()
	if dispatch.Request.Operation.ID != "thermal.operation.set_dhw_mode" || !d.current(ctx, false) {
		return semdriver.Completion{Outcome: operation.OutcomeFailedNoContact}, nil
	}
	reqCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(d.route.installation, cancel)
	defer stop()
	defer cancel()
	completion, at := d.exchange(reqCtx, dispatch)
	if completion.Readback == nil {
		return completion, nil
	}
	if at.IsZero() || !d.current(reqCtx, false) {
		return unverifiedZoneWrite(completion), nil
	}
	published, err := p.publishThermalGraph()
	if !published || !attachSettingReadback(reqCtx, d.session, dispatch, &completion, at, p.now) || !d.current(reqCtx, false) {
		return unverifiedZoneWrite(completion), err
	}
	return completion, nil
}

func (d dhwModeOwner) exchange(ctx context.Context, dispatch semdriver.Dispatch) (semdriver.Completion, time.Time) {
	p := d.route.poller
	p.readMu.Lock()
	defer p.readMu.Unlock()
	if !settingDispatchCurrent(ctx, d.session, dispatch) || !d.route.refreshWriteWitness(ctx, p.bus, dhwModeSelector) {
		return semdriver.Completion{Outcome: operation.OutcomeFailedNoContact}, time.Time{}
	}
	p.mu.Lock()
	fresh := p.dhwThermal.samples[dhwOperationMode].fresh
	p.mu.Unlock()
	read := d.route.frame(buildB524ReadSelector(dhwModeSelector.Opcode, dhwModeSelector.Group, dhwModeSelector.Instance, dhwModeSelector.Register))
	var at time.Time
	scalar := writes.NewObservedScalar(p.bus, func() writes.Owner {
		return writes.Owner{
			Admitted: d.current(ctx, true), Origin: d.route.source, Controller: d.route.target,
			Source: dispatch.Route.SourceID, Epoch: dispatch.Route.SourceEpochID, Generation: dispatch.Route.DriverGeneration,
		}
	}, func(reply []byte) {
		p.observeControllerWriteAccess(read, dhwModeSelector, d.route.witness, reply)
		at = p.retainThermalDHW(read, dhwOperationMode, d.route.witness, reply, fresh)
	})
	reqCtx, cancel := context.WithTimeout(ctx, d.route.timeout())
	defer cancel()
	completion, _ := scalar.Execute(reqCtx, dispatch)
	return completion, at
}
