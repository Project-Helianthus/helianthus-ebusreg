package owner

import (
	"context"
	"errors"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/input"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner/systemconfig"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/writes"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

var errControllerConfigRoute = errors.New("controller configuration route is no longer admitted")

type boundControllerConfig struct {
	poller    *vaillantSemanticPoller
	target    byte
	authority registry.QualifiedIdentityAuthority
}

type controllerWriteWitness struct {
	witness registry.QualifiedIdentityWitness
	expires time.Time
}

type controllerConfigRoute struct {
	boundControllerConfig
	source       byte
	admission    *admissionDispatch
	witness      registry.QualifiedIdentityWitness
	installation context.Context
}

func (b boundControllerConfig) route() controllerConfigRoute {
	p := b.poller
	p.mu.Lock()
	source, admission, installation := p.source, p.sourceAdmission, p.installationCtx
	p.mu.Unlock()
	return controllerConfigRoute{boundControllerConfig: b, source: source, admission: admission, installation: installation, witness: p.nativeDeviceWitness(b.target)}
}

func (r controllerConfigRoute) current(ctx context.Context, selector input.B524Selector, writable bool) bool {
	p := r.poller
	if !r.witness.Current || r.witness.IdentityAuthority != r.authority ||
		r.installation == nil || r.installation.Err() != nil || ctx.Err() != nil || p.nativeDeviceWitness(r.target) != r.witness {
		return false
	}
	schedule := semanticPollSchedule{pollMu: &p.pollMu}
	if _, suspended := schedule.suspension(); suspended {
		return false
	}
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.source != r.source || p.controller != r.target || p.installationCtx != r.installation {
		return false
	}
	if r.source == 0 && (r.admission == nil || p.sourceAdmission != r.admission || r.admission.generation.Err() != nil) {
		return false
	}
	if writable {
		access := p.controllerWriteWitnesses[selector]
		if access.witness != r.witness || !now.Before(access.expires) {
			return false
		}
	}
	switch selector.Group {
	case localZones.group:
		zone := p.zones[selector.Instance]
		return zone != nil && zone.Present
	case localCircuits.group:
		circuit := p.circuits[selector.Instance]
		if selector.Register == circuitFrostProtectionMode {
			return activeHeatingCircuit(circuit)
		}
		return circuit != nil && circuit.Active
	default:
		return true
	}
}

func (b boundControllerConfig) SetControllerConfig(ctx context.Context, surface string, index *byte, field, raw string) ([]byte, error) {
	if b.poller.bus == nil {
		return nil, errControllerConfigRoute
	}
	return b.set(ctx, b.poller.bus, surface, index, field, raw)
}

func (r controllerConfigRoute) refreshWriteWitness(ctx context.Context, transport writes.Transport, selector input.B524Selector) bool {
	if r.current(ctx, selector, true) {
		return true
	}
	if !r.current(ctx, selector, false) {
		return false
	}
	reqCtx, cancel := context.WithTimeout(ctx, r.timeout())
	stop := context.AfterFunc(r.installation, cancel)
	defer stop()
	defer cancel()
	frame := r.frame(buildB524ReadSelector(selector.Opcode, selector.Group, selector.Instance, selector.Register))
	delivery, reply, err := transport.SendOnce(reqCtx, frame)
	if delivery != protocol.RequestSent || err != nil || reply == nil || !r.current(ctx, selector, false) {
		return false
	}
	return r.poller.observeControllerWriteAccess(frame, selector, r.witness, reply.Data) &&
		r.current(ctx, selector, true)
}

// set writes one setting and returns the value bytes of its last readback.
func (b boundControllerConfig) set(ctx context.Context, transport writes.Transport, surface string, index *byte, field, raw string) ([]byte, error) {
	route := b.route()
	fieldWrites, err := b.poller.encodeControllerConfig(surface, index, field, raw)
	if err != nil {
		return nil, err
	}
	p := b.poller
	publishSystem := false
	p.readMu.Lock()
	defer func() {
		p.readMu.Unlock()
		if publishSystem {
			p.publishSystem(semanticSnapshotSourceLive)
		}
	}()
	for _, write := range fieldWrites {
		if !route.refreshWriteWitness(ctx, transport, write.selector) {
			return nil, errControllerConfigRoute
		}
	}
	for _, write := range fieldWrites {
		if err := route.write(ctx, transport, write); err != nil {
			return nil, err
		}
	}
	var readback []byte
	for _, write := range fieldWrites {
		readback, err = route.confirm(ctx, transport, write)
		if err != nil {
			return nil, err
		}
	}
	if surface == "set_system_config" || surface == "ebus_v1_semantic_system_set_config" {
		p.retainConfirmedSystemConfig(field, raw, readback)
		publishSystem = true
	}
	return readback, nil
}

func (r controllerConfigRoute) write(ctx context.Context, transport writes.Transport, write controllerConfigWrite) error {
	if !r.current(ctx, write.selector, true) {
		return errControllerConfigRoute
	}
	reqCtx, cancel := context.WithTimeout(ctx, r.timeout())
	stop := context.AfterFunc(r.installation, cancel)
	defer stop()
	defer cancel()
	frame := r.frame(buildB524WriteSelector(write.selector.Opcode, write.selector.Group, write.selector.Instance, write.selector.Register, write.payload))
	delivery, _, err := transport.SendOnce(reqCtx, frame)
	switch delivery {
	case protocol.RequestNotSent:
		return errors.New("B524 configuration write not sent")
	case protocol.RequestSent:
		if errors.Is(err, ebuserrors.ErrNACK) {
			return err
		}
		if !r.current(ctx, write.selector, false) {
			return errors.New("B524 configuration write sent, readback unverified")
		}
		return nil
	default:
		return errors.New("B524 configuration write delivery unknown")
	}
}

func (r controllerConfigRoute) confirm(ctx context.Context, transport writes.Transport, write controllerConfigWrite) ([]byte, error) {
	p := r.poller
	if !r.current(ctx, write.selector, false) {
		return nil, errors.New("B524 configuration write sent, readback unverified")
	}
	reqCtx, cancel := context.WithTimeout(ctx, r.timeout())
	stop := context.AfterFunc(r.installation, cancel)
	defer stop()
	defer cancel()
	s := write.selector
	frame := r.frame(buildB524ReadSelector(s.Opcode, s.Group, s.Instance, s.Register))
	reply, err := transport.Send(reqCtx, frame)
	if err != nil || reply == nil || !r.current(ctx, s, false) {
		return nil, errors.New("B524 configuration write sent, readback unverified")
	}
	value, ok := exactControllerReply(s, reply.Data)
	if s.Group == localRegulator.group && s.Register == systemOff {
		ok = ok && len(value) == 1
	}
	if s.Group == localRegulator.group && s.Register == controllerSystemFields["frost_protection_delay_time"].Addr() ||
		s.Group == localCircuits.group && s.Register == circuitFrostProtectionMode {
		ok = ok && len(value) == 2
	}
	if !ok || systemconfig.ConfirmDecodableReadback(write.spec, value) != nil {
		return nil, errors.New("B524 configuration write sent, readback unverified")
	}
	if !systemconfig.ConfigReadbackMatchesWrite(write.spec, write.payload, value) {
		return nil, errors.New("B524 configuration readback mismatch")
	}
	p.observeControllerWriteAccess(frame, s, r.witness, reply.Data)
	return value, nil
}

func (r controllerConfigRoute) timeout() time.Duration {
	timeout := r.poller.requestTimeout
	if timeout <= 0 {
		return 2 * time.Second
	}
	return timeout
}

func (r controllerConfigRoute) frame(data []byte) protocol.Frame {
	return protocol.Frame{FrameType: protocol.FrameTypeInitiatorTarget, Source: r.source, Target: r.target,
		Primary: vaillantExtRegisterPrimary, Secondary: vaillantExtRegisterSecondary, Data: data}
}

func exactControllerReply(selector input.B524Selector, reply []byte) ([]byte, bool) {
	value, _, ok := input.ParseReply(reply, selector)
	return value, ok && (len(reply)-len(value) != 5 || reply[1] == selector.Instance)
}

// observeControllerWriteAccess records that the identified controller answered
// for a register. The attribute byte of the reply decides nothing: the
// controller accepts or refuses the write itself.
func (p *vaillantSemanticPoller) observeControllerWriteAccess(request protocol.Frame, selector input.B524Selector, witness registry.QualifiedIdentityWitness, reply []byte) bool {
	_, ok := exactControllerReply(selector, reply)
	if !ok || !witness.Current || witness.IdentityAuthority.Manufacturer != "VAILLANT" ||
		p.nativeDeviceWitness(request.Target) != witness {
		return false
	}
	device, ok := p.reg.LookupEntrySnapshot(request.Target)
	if !ok || p.nativeDeviceWitness(request.Target) != witness {
		return false
	}
	if family := controllerCodebookFamily(device); family != "controller-700" && family != "controller-720" {
		return false
	}
	key := engine.NewB524WatchKey(request.Target, selector.Opcode, selector.Group, selector.Instance, selector.Register)
	ttl, err := semanticReadWatchDescriptorDefault(key).EffectiveFreshnessTTL(EngineCollaborator{})
	if err != nil || ttl <= 0 {
		return false
	}
	expires := p.now().Add(ttl)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.installationSession == nil || p.source != request.Source || p.controller != request.Target {
		return false
	}
	if p.controllerWriteWitnesses == nil {
		p.controllerWriteWitnesses = make(map[input.B524Selector]controllerWriteWitness)
	}
	p.controllerWriteWitnesses[selector] = controllerWriteWitness{witness: witness, expires: expires}
	return true
}
