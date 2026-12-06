package owner

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"time"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

type boundBoilerConfig struct {
	poller    *vaillantSemanticPoller
	target    byte
	authority registry.QualifiedIdentityAuthority
}

var errBoilerConfigRoute = errors.New("boiler config device route is no longer admitted")

type boilerConfigRoute struct {
	poller         *vaillantSemanticPoller
	source, target byte
	installation   context.Context
	timeout        time.Duration
	witness        registry.QualifiedIdentityWitness
}

func (b boundBoilerConfig) route(ctx context.Context) (boilerConfigRoute, bool) {
	p := b.poller
	p.mu.Lock()
	source, target, installation, timeout := p.source, p.boilerAddress, p.installationCtx, p.requestTimeout
	p.mu.Unlock()
	witness := p.nativeDeviceWitness(target)
	if source == 0 || target != b.target || !witness.Current || witness.IdentityAuthority != b.authority ||
		p.bus == nil || installation == nil || installation.Err() != nil || ctx.Err() != nil {
		return boilerConfigRoute{}, false
	}
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	return boilerConfigRoute{p, source, target, installation, timeout, witness}, true
}

func (r boilerConfigRoute) current() bool {
	p := r.poller
	schedule := semanticPollSchedule{pollMu: &p.pollMu}
	if _, suspended := schedule.suspension(); suspended {
		return false
	}
	p.mu.Lock()
	routed := p.source == r.source && p.boilerAddress == r.target && p.installationCtx == r.installation
	p.mu.Unlock()
	return routed && r.installation.Err() == nil && p.nativeDeviceWitness(r.target) == r.witness
}

func (b boundBoilerConfig) resolve(ctx context.Context) (native.BoilerConfigAccess, error) {
	route, ok := b.route(ctx)
	if !ok {
		return native.BoilerConfigAccess{}, errBoilerConfigRoute
	}
	p := route.poller
	source, target, installation, timeout := route.source, route.target, route.installation, route.timeout
	var pending []byte
	return native.BoilerConfigAccess{
		Source: source, Target: target,
		Send: func(ctx context.Context, frame protocol.Frame) (*protocol.Frame, error) {
			publish := false
			p.readMu.Lock()
			defer func() {
				p.readMu.Unlock()
				if publish {
					p.publishBoilerStatus(semanticSnapshotSourceLive)
				}
			}()
			write := pending
			pending = nil
			if ctx.Err() != nil || !route.current() || frame.Source != source || frame.Target != target ||
				frame.Primary != 0xb5 || frame.Secondary != 0x09 || len(frame.Data) < 3 ||
				(frame.Data[0] != 0x0d && frame.Data[0] != 0x0e) {
				return nil, errBoilerConfigRoute
			}
			reqCtx, cancel := context.WithTimeout(ctx, timeout)
			stop := context.AfterFunc(installation, cancel)
			defer stop()
			defer cancel()
			if frame.Data[0] != 0x0e {
				reply, err := p.bus.Send(reqCtx, frame)
				if err == nil && !route.current() {
					return nil, errBoilerConfigRoute
				}
				if err == nil && reply != nil {
					publish = p.retainBoundBoilerReadback(frame.Data, write, reply.Data)
				}
				return reply, err
			}
			addr := binary.BigEndian.Uint16(frame.Data[1:3])
			delivery, reply, err := p.bus.SendOnce(reqCtx, frame)
			if delivery != protocol.RequestNotSent {
				p.fenceB509WriteConfirmShadow(target, addr)
			}
			switch delivery {
			case protocol.RequestNotSent:
				return nil, fmt.Errorf("B509 configuration write not sent: %v", err)
			case protocol.RequestDeliveryUnknown:
				return nil, fmt.Errorf("B509 configuration write delivery unknown: %v", err)
			case protocol.RequestSent:
				if errors.Is(err, ebuserrors.ErrNACK) {
					return nil, fmt.Errorf("B509 configuration write rejected by target: %w", err)
				}
				if !route.current() {
					err = errBoilerConfigRoute
				}
				if err != nil {
					return nil, fmt.Errorf("B509 configuration write sent, acknowledgement unverified: %w", err)
				}
				if native.BoilerConfigWriteAcknowledged(reply, addr) {
					pending = slices.Clone(frame.Data)
				}
				return reply, nil
			default:
				return nil, errors.New("B509 configuration write delivery unknown")
			}
		},
	}, nil
}

func (p *vaillantSemanticPoller) retainBoundBoilerReadback(read, write, reply []byte) bool {
	if len(write) <= 3 || !bytes.Equal(read[1:], write[1:3]) {
		return false
	}
	addr := binary.BigEndian.Uint16(read[1:])
	if len(reply) != len(write)-3 {
		reply, _ = parseB509ReadPayload(reply, addr)
	}
	if !bytes.Equal(reply, write[3:]) {
		return false
	}
	if addr == boilerB509PhoneNumber {
		p.retainConfirmedBoilerPhone(decodeBCDPhone(reply))
		return true
	}
	for field, spec := range boilerConfigFieldSpecs {
		if !slices.Contains(spec.addrs, addr) {
			continue
		}
		if value, ok := decodeBoilerConfigRaw(spec, reply); ok {
			p.retainConfirmedBoilerConfig(field, value)
			return true
		}
	}
	return false
}
