package owner

import (
	"context"
	"reflect"
	"slices"
	"strconv"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/input"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/writes"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

type zoneSetpointOwner struct {
	route    controllerConfigRoute
	selector input.B524Selector
	session  semdriver.Session
}

type zoneLimitObservation struct {
	owner  zoneSetpointOwner
	limits *semdriver.ValueLimits
	// unansweredAt is the time of a description question without a reply.
	unansweredAt time.Time
}

func (p *vaillantSemanticPoller) thermalZoneSetpoints(ctx context.Context, session semdriver.Session, target byte, statement heat.Statement) map[byte]heat.ZoneSetpoint {
	if p.bus == nil || len(statement.ZoneBindings) == 0 {
		return nil
	}
	witness := p.nativeDeviceWitness(target)
	route := (boundControllerConfig{poller: p, target: target, authority: witness.IdentityAuthority}).route()
	if route.witness != witness || route.installation == nil {
		return nil
	}
	settings := make(map[byte]heat.ZoneSetpoint)
	for _, read := range statement.ControllerReadings {
		if read.Group != localZones.group || read.Register != zoneTargetTemp || !slices.Contains(statement.ZoneBindings, read.Instance) ||
			read.EvaluatedAt.Sub(read.ReceivedAt) >= read.FreshFor {
			continue
		}
		selector := input.B524Selector{Opcode: localZones.opcode, Group: localZones.group, Instance: read.Instance, Register: zoneTargetTemp, Operation: input.OperationRead}
		executor := zoneSetpointOwner{route: route, selector: selector, session: session}
		// The operation does not depend on the description: without stated
		// limits the controller decides about the requested value.
		limits := executor.queryLimits(ctx)
		if executor.current(ctx, true) {
			settings[read.Instance] = heat.ZoneSetpoint{Limits: limits, Executor: executor}
		}
	}
	return settings
}

func (z zoneSetpointOwner) current(ctx context.Context, writable bool) bool {
	if !z.route.current(ctx, z.selector, writable) {
		return false
	}
	p := z.route.poller
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.installationSession == z.session &&
		p.thermalBindingWitnesses[thermalBindingPosition{group: z.selector.Group, instance: z.selector.Instance}] == z.route.witness
}

// queryLimits keeps the answer of the controller, including an answer that
// states no range. An unanswered question is asked again at the interval of the
// configuration reads, not at every publication.
func (z zoneSetpointOwner) queryLimits(ctx context.Context) *semdriver.ValueLimits {
	p := z.route.poller
	p.readMu.Lock()
	defer p.readMu.Unlock()
	if !z.current(ctx, true) {
		return nil
	}
	p.mu.Lock()
	cached, found := p.controllerThermal.zoneLimits[z.selector.Instance]
	p.mu.Unlock()
	interval := p.configInterval
	if interval <= 0 {
		interval = defaultSemanticConfigInterval
	}
	if found && reflect.DeepEqual(cached.owner, z) &&
		(cached.unansweredAt.IsZero() || p.now().Sub(cached.unansweredAt) < interval) {
		return cached.limits
	}
	reqCtx, cancel := context.WithTimeout(ctx, z.route.timeout())
	stop := context.AfterFunc(z.route.installation, cancel)
	defer stop()
	defer cancel()
	live := writes.Owner{Origin: z.route.source, Controller: z.route.target}
	limits, replied, err := writes.QueryZoneSetpointLimits(reqCtx, p.bus, live, z.selector.Instance)
	if !z.current(ctx, true) {
		return nil
	}
	observation := zoneLimitObservation{owner: z, limits: limits}
	if err != nil || !replied {
		observation = zoneLimitObservation{owner: z, unansweredAt: p.now()}
	}
	p.mu.Lock()
	if p.controllerThermal.zoneLimits == nil {
		p.controllerThermal.zoneLimits = make(map[byte]zoneLimitObservation)
	}
	p.controllerThermal.zoneLimits[z.selector.Instance] = observation
	p.mu.Unlock()
	return observation.limits
}

func (z zoneSetpointOwner) Execute(ctx context.Context, dispatch semdriver.Dispatch) (semdriver.Completion, error) {
	p := z.route.poller
	p.pollMu.Lock()
	defer p.pollMu.Unlock()
	if !z.current(ctx, false) || dispatch.Request.Operation.ID != "thermal.operation.set_temperature" {
		return semdriver.Completion{Outcome: operation.OutcomeFailedNoContact}, nil
	}
	reqCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(z.route.installation, cancel)
	defer stop()
	defer cancel()
	completion, at := z.exchange(reqCtx, dispatch)
	if completion.Readback == nil {
		return completion, nil
	}
	// The scalar exchange only observes bytes. The operation takes its effect
	// from a new committed candidate, even when the bytes contradict the write.
	if at.IsZero() || !z.current(reqCtx, false) {
		return unverifiedZoneWrite(completion), nil
	}
	published, err := p.publishThermalGraph()
	if !published || !attachSettingReadback(reqCtx, z.session, dispatch, &completion, at, p.now) || !z.current(reqCtx, false) {
		return unverifiedZoneWrite(completion), err
	}
	return completion, nil
}

func (z zoneSetpointOwner) exchange(ctx context.Context, dispatch semdriver.Dispatch) (semdriver.Completion, time.Time) {
	p := z.route.poller
	p.readMu.Lock()
	defer p.readMu.Unlock()
	if !settingDispatchCurrent(ctx, z.session, dispatch) || !z.route.refreshWriteWitness(ctx, p.bus, z.selector) {
		return semdriver.Completion{Outcome: operation.OutcomeFailedNoContact}, time.Time{}
	}
	read := z.route.frame(buildB524ReadSelector(z.selector.Opcode, z.selector.Group, z.selector.Instance, z.selector.Register))
	var at time.Time
	scalar := writes.NewObservedScalar(p.bus, func() writes.Owner {
		return writes.Owner{
			Admitted: z.current(ctx, true), Origin: z.route.source, Controller: z.route.target,
			Source: dispatch.Route.SourceID, Epoch: dispatch.Route.SourceEpochID, Generation: dispatch.Route.DriverGeneration,
			Instances: map[semreg.NativeBindingID]byte{dispatch.Route.BindingID: z.selector.Instance},
		}
	}, func(reply []byte) {
		record := input.Record{Selector: z.selector, Request: read.Data, Reply: slices.Clone(reply), Replied: true,
			Source: read.Source, Target: read.Target, Clock: p.now()}
		result := decodeThermalRegister(record)
		if result.Outcome != input.OutcomeValue {
			return
		}
		p.observeControllerWriteAccess(read, z.selector, z.route.witness, reply)
		p.mu.Lock()
		sample := p.controllerThermal.samples[z.selector]
		p.mu.Unlock()
		p.retainControllerResult(read, z.selector, z.route.witness, result, sample.fresh)
		at = result.AcquiredAt
	})
	reqCtx, cancel := context.WithTimeout(ctx, z.route.timeout())
	defer cancel()
	completion, _ := scalar.Execute(reqCtx, dispatch)
	return completion, at
}

func settingDispatchCurrent(ctx context.Context, session semdriver.Session, dispatch semdriver.Dispatch) bool {
	port := session.SemanticInput()
	if port == nil {
		return false
	}
	cut, err := port.Capture(ctx, semdriver.Filter{Assets: []semreg.AssetID{dispatch.Request.AssetID}})
	if err != nil || len(cut.Snapshots) != 1 || cut.Snapshots[0].Revisions != dispatch.AdmittedRevision {
		return false
	}
	return slices.ContainsFunc(cut.SettingRoutes, func(route semdriver.SettingRoute) bool {
		return route.Route == dispatch.Route && route.Operation == dispatch.Request.Operation &&
			reflect.DeepEqual(route.For.Key, dispatch.ExpectedEffect.Fact)
	})
}

func attachSettingReadback(ctx context.Context, session semdriver.Session, dispatch semdriver.Dispatch, completion *semdriver.Completion, at time.Time, clock func() time.Time) bool {
	inputPort := session.SemanticInput()
	if inputPort == nil {
		return false
	}
	cut, err := inputPort.Capture(ctx, semdriver.Filter{Assets: []semreg.AssetID{dispatch.Request.AssetID}})
	if err != nil || len(cut.Snapshots) != 1 {
		return false
	}
	snapshot := cut.Snapshots[0]
	receipt := semreg.Int64(strconv.FormatInt(at.UnixNano(), 10))
	for _, envelope := range snapshot.Facts {
		if !reflect.DeepEqual(envelope.Key, dispatch.ExpectedEffect.Fact) {
			continue
		}
		for _, candidate := range envelope.Candidates {
			if candidate.BindingID == nil || *candidate.BindingID != dispatch.Route.BindingID ||
				candidate.SourceEpochID == nil || *candidate.SourceEpochID != dispatch.Route.SourceEpochID ||
				candidate.DriverGeneration == nil || *candidate.DriverGeneration != dispatch.Route.DriverGeneration ||
				candidate.Origin.SourceID == nil || *candidate.Origin.SourceID != dispatch.Route.SourceID ||
				candidate.Times.ReceivedAt.UnixNanoseconds != receipt {
				continue
			}
			readback := completion.Readback
			readback.SnapshotID, readback.Revisions = snapshot.SnapshotID, snapshot.Revisions
			readback.CandidateID, readback.CandidateRevision = candidate.CandidateID, candidate.Revision
			readback.Evidence = candidate.Evidence
			now := clock()
			elapsed := now.Sub(at)
			mono, err := strconv.ParseUint(string(candidate.Times.ReceiptMonotonic.Nanoseconds), 10, 64)
			if err != nil || elapsed < 0 {
				return false
			}
			readback.Evaluation = semreg.EvaluationContext{
				EvaluatedAt: semreg.TimePoint{ClockID: "clock.utc", UnixNanoseconds: semreg.Int64(strconv.FormatInt(now.UnixNano(), 10)), UncertaintyNS: "0"},
				EvaluateMonotonic: semreg.MonotonicPoint{ClockEpochID: candidate.Times.ReceiptMonotonic.ClockEpochID,
					Nanoseconds: semreg.Uint64(strconv.FormatUint(mono+uint64(elapsed), 10))},
			}
			completion.ReadbackSnapshot = &snapshot
			completion.OutcomeEvidence = candidate.Evidence
			return true
		}
	}
	return false
}

func unverifiedZoneWrite(completion semdriver.Completion) semdriver.Completion {
	completion.Readback = nil
	completion.Outcome = operation.OutcomeIndeterminate
	return completion
}

// runThermalSetting serializes one setting with polling, publishes what its
// exchange read and attaches the committed fact as the readback. at is the
// receipt of the reading that shows the requested effect.
func (p *vaillantSemanticPoller) runThermalSetting(ctx, installation context.Context, session semdriver.Session, dispatch semdriver.Dispatch,
	current func(context.Context) bool, exchange func(context.Context) (semdriver.Completion, time.Time),
) (semdriver.Completion, error) {
	p.pollMu.Lock()
	defer p.pollMu.Unlock()
	if !current(ctx) {
		return semdriver.Completion{Outcome: operation.OutcomeFailedNoContact}, nil
	}
	reqCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(installation, cancel)
	defer stop()
	defer cancel()
	completion, at := exchange(reqCtx)
	if completion.Dispatch == nil {
		return completion, nil
	}
	var published bool
	var err error
	if current(reqCtx) {
		published, err = p.publishThermalGraph()
	}
	if completion.Readback == nil {
		return completion, err
	}
	if !published || at.IsZero() || !attachSettingReadback(reqCtx, session, dispatch, &completion, at, p.now) || !current(reqCtx) {
		return unverifiedZoneWrite(completion), err
	}
	return completion, nil
}

func (r controllerConfigRoute) settingOwner(admitted bool, dispatch semdriver.Dispatch) writes.Owner {
	return writes.Owner{
		Admitted: admitted, Origin: r.source, Controller: r.target,
		Source: dispatch.Route.SourceID, Epoch: dispatch.Route.SourceEpochID, Generation: dispatch.Route.DriverGeneration,
	}
}

func (r controllerConfigRoute) writeFrame(write controllerConfigWrite) protocol.Frame {
	s := write.selector
	return r.frame(buildB524WriteSelector(s.Opcode, s.Group, s.Instance, s.Register, write.payload))
}

// readSetting reads one register of a setting and retains the value for its
// fact. at is zero when the value was not retained.
func (r controllerConfigRoute) readSetting(ctx context.Context, transport writes.Transport, selector input.B524Selector) (value []byte, at time.Time, ok bool) {
	p := r.poller
	if !r.current(ctx, selector, false) {
		return nil, time.Time{}, false
	}
	reqCtx, cancel := context.WithTimeout(ctx, r.timeout())
	defer cancel()
	frame := r.frame(buildB524ReadSelector(selector.Opcode, selector.Group, selector.Instance, selector.Register))
	reply, err := transport.Send(reqCtx, frame)
	if err != nil || reply == nil || !r.current(ctx, selector, false) {
		return nil, time.Time{}, false
	}
	value, ok = exactControllerReply(selector, reply.Data)
	if !ok {
		return nil, time.Time{}, false
	}
	p.observeControllerWriteAccess(frame, selector, r.witness, reply.Data)
	fresh := p.prepareSemanticReadWatch(engine.NewB524WatchKey(r.target, selector.Opcode, selector.Group, selector.Instance, selector.Register))
	if selector.Group == localDHW.group {
		return value, p.retainThermalDHW(frame, selector.Register, r.witness, reply.Data, fresh), true
	}
	record := input.Record{Selector: selector, Request: frame.Data, Reply: slices.Clone(reply.Data), Replied: true,
		Source: frame.Source, Target: frame.Target, Clock: p.now()}
	var result input.Result
	if selector.Register == zoneSpecialFunctionState {
		// The reply has one or two bytes, least significant first.
		if len(value) != 1 && len(value) != 2 {
			return nil, time.Time{}, false
		}
		code := uint64(value[0])
		if len(value) == 2 {
			code |= uint64(value[1]) << 8
		}
		result = input.Result{Value: input.Value{Text: strconv.FormatUint(code, 10)}, Reply: record.Reply, AcquiredAt: record.Clock}
	} else if result = decodeThermalRegister(record); result.Outcome != input.OutcomeValue {
		return value, time.Time{}, true
	}
	p.retainControllerResult(frame, selector, r.witness, result, fresh)
	return value, result.AcquiredAt, true
}

var _ writes.Transport = (*protocol.Bus)(nil)
