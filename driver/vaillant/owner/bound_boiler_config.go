package owner

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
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

func (b boundBoilerConfig) resolve(ctx context.Context) (native.BoilerConfigAccess, error) {
	p := b.poller
	p.mu.Lock()
	source, target, installation, timeout := p.source, p.boilerAddress, p.installationCtx, p.requestTimeout
	p.mu.Unlock()
	witness := p.nativeDeviceWitness(target)
	if source == 0 || target != b.target || !witness.Current || witness.IdentityAuthority != b.authority ||
		p.bus == nil || installation == nil || installation.Err() != nil || ctx.Err() != nil {
		return native.BoilerConfigAccess{}, errBoilerConfigRoute
	}
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	current := func() bool {
		p.mu.Lock()
		routed := p.source == source && p.boilerAddress == target && p.installationCtx == installation
		p.mu.Unlock()
		return routed && installation.Err() == nil && p.nativeDeviceWitness(target) == witness
	}
	return native.BoilerConfigAccess{
		Source: source, Target: target,
		Send: func(ctx context.Context, frame protocol.Frame) (*protocol.Frame, error) {
			p.readMu.Lock()
			defer p.readMu.Unlock()
			if ctx.Err() != nil || !current() || frame.Source != source || frame.Target != target ||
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
				if err == nil && !current() {
					return nil, errBoilerConfigRoute
				}
				return reply, err
			}
			delivery, reply, err := p.bus.SendOnce(reqCtx, frame)
			if delivery != protocol.RequestNotSent {
				p.fenceB509WriteConfirmShadow(target, binary.BigEndian.Uint16(frame.Data[1:3]))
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
				if !current() {
					err = errBoilerConfigRoute
				}
				if err != nil {
					return nil, fmt.Errorf("B509 configuration write sent, acknowledgement unverified: %w", err)
				}
				return reply, nil
			default:
				return nil, errors.New("B509 configuration write delivery unknown")
			}
		},
	}, nil
}
