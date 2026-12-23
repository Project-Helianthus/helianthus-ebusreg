package owner

import (
	"bytes"
	"context"
	"reflect"
	"strconv"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"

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

var dhwTargetSelector = input.B524Selector{Opcode: input.OpcodeLocal, Group: 1, Instance: dhwInstance, Register: dhwTargetTemp, Operation: input.OperationRead}

const dhwSetpointField = "thermal.setpoint.dhw_temperature_setpoint"

type dhwSetpointOwner struct {
	route   controllerConfigRoute
	session semdriver.Session
}

type dhwLimitObservation struct {
	owner  dhwSetpointOwner
	limits *semdriver.ValueLimits
}

// attachDHWSetpointExecutor gives a writable target reading its writer and the
// range the controller states for it.
func (p *vaillantSemanticPoller) attachDHWSetpointExecutor(ctx context.Context, session semdriver.Session, target byte, readings []heat.DHWReading) {
	if p.bus == nil {
		return
	}
	for i := range readings {
		read := &readings[i]
		if read.Register != dhwTargetTemp {
			continue
		}
		witness := p.nativeDeviceWitness(target)
		route := (boundControllerConfig{poller: p, target: target, authority: witness.IdentityAuthority}).route()
		executor := dhwSetpointOwner{route: route, session: session}
		p.mu.Lock()
		sample := p.dhwThermal.samples[dhwTargetTemp]
		p.mu.Unlock()
		if route.witness == witness && sample.witness == witness && sample.result.AcquiredAt.Equal(read.ReceivedAt) &&
			executor.current(ctx, true) {
			read.SetpointExecutor = executor
			read.SetpointLimits = executor.queryLimits(ctx)
		}
	}
}

func (d dhwSetpointOwner) current(ctx context.Context, writable bool) bool {
	if !d.route.current(ctx, dhwTargetSelector, writable) {
		return false
	}
	p := d.route.poller
	p.mu.Lock()
	defer p.mu.Unlock()
	sample := p.dhwThermal.samples[dhwTargetTemp]
	return p.installationSession == d.session && p.dhw != nil && sample.witness == d.route.witness
}

// queryLimits keeps the answer of the controller, including an answer that
// states no range. An unanswered query is asked again.
func (d dhwSetpointOwner) queryLimits(ctx context.Context) *semdriver.ValueLimits {
	p := d.route.poller
	p.readMu.Lock()
	defer p.readMu.Unlock()
	p.mu.Lock()
	cached := p.dhwThermal.setpointLimits
	p.mu.Unlock()
	if cached != nil && reflect.DeepEqual(cached.owner, d) {
		return cached.limits
	}
	reqCtx, cancel := context.WithTimeout(ctx, d.route.timeout())
	stop := context.AfterFunc(d.route.installation, cancel)
	defer stop()
	defer cancel()
	limits, replied, err := writes.QueryDHWSetpointLimits(reqCtx, p.bus, writes.Owner{Origin: d.route.source, Controller: d.route.target})
	if err != nil || !replied || !d.current(ctx, true) {
		return nil
	}
	p.mu.Lock()
	p.dhwThermal.setpointLimits = &dhwLimitObservation{owner: d, limits: limits}
	p.mu.Unlock()
	return limits
}

func (d dhwSetpointOwner) Execute(ctx context.Context, dispatch semdriver.Dispatch) (semdriver.Completion, error) {
	raw, ok := dhwSetpointArgument(dispatch.Request)
	if !ok {
		return semdriver.Completion{Outcome: operation.OutcomeFailedNoContact}, nil
	}
	p := d.route.poller
	return p.runThermalSetting(ctx, d.route.installation, d.session, dispatch,
		func(ctx context.Context) bool { return d.current(ctx, false) },
		func(ctx context.Context) (semdriver.Completion, time.Time) { return d.exchange(ctx, dispatch, raw) })
}

// dhwSetpointArgument returns the requested kelvin value as a decimal number.
func dhwSetpointArgument(request semdriver.OperationRequest) (string, bool) {
	if request.Operation.ID != "thermal.operation.set_dhw_temperature" || len(request.Arguments) != 1 {
		return "", false
	}
	argument := request.Arguments[0]
	quantity := argument.Value.Quantity
	if argument.ID != dhwSetpointField || quantity == nil || quantity.Unit != "unit.kelvin" {
		return "", false
	}
	return string(quantity.Number.Coefficient) + "e" + strconv.FormatInt(int64(quantity.Number.Exponent10), 10), true
}

func (d dhwSetpointOwner) exchange(ctx context.Context, dispatch semdriver.Dispatch, raw string) (semdriver.Completion, time.Time) {
	p := d.route.poller
	p.readMu.Lock()
	defer p.readMu.Unlock()
	refused := semdriver.Completion{Outcome: operation.OutcomeFailedNoContact}
	// The frame is the one the native method of this setting sends.
	encoded, err := p.encodeControllerConfig("ebusreg", nil, "dhw_temperature_setpoint", raw)
	if err != nil || len(encoded) != 1 {
		return refused, time.Time{}
	}
	if !settingDispatchCurrent(ctx, d.session, dispatch) || !d.route.refreshWriteWitness(ctx, p.bus, dhwTargetSelector) {
		return refused, time.Time{}
	}
	var at time.Time
	completion := writes.ExecuteSetting(ctx, p.bus, dispatch, func() writes.Owner {
		return d.route.settingOwner(d.current(ctx, true), dispatch)
	}, []protocol.Frame{d.route.writeFrame(encoded[0])}, func(ctx context.Context) (operation.ReadbackRelation, bool) {
		value, readAt, ok := d.route.readSetting(ctx, p.bus, dhwTargetSelector)
		if !ok {
			return operation.ReadbackInconclusive, false
		}
		at = readAt
		if !bytes.Equal(value, encoded[0].payload) {
			return operation.ReadbackContradicts, true
		}
		return operation.ReadbackConfirms, true
	})
	return completion, at
}
