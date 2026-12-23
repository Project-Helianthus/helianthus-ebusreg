package owner

import (
	"context"
	"fmt"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
)

// IdleWork is what work bound to the idle time of the scheduler may use.
type IdleWork struct {
	// Now is the clock of the acquisition.
	Now func() time.Time
	// FreshFor is the configuration refresh interval, after which a value read
	// once is due again. RetainFor is how long a stale value is retained.
	FreshFor, RetainFor time.Duration
	// Hold runs use between the tasks of the poller: no task, no suspended
	// acquisition and no other read runs during it. It reports false when a
	// task is queued or acquisition is suspended, and the caller stops.
	Hold func(ctx context.Context, use func()) bool
	// Read sends one request from the admitted source. Only a use of Hold
	// calls it.
	Read func(ctx context.Context, request func(source byte) (protocol.Frame, error)) (*protocol.Frame, error)
	// ReadOnce is Read with at most one command transmission. It also reports
	// what the bus knows about that transmission, which the error of Read does
	// not: a deadline or a timeout can end a request no byte of which was sent.
	ReadOnce func(ctx context.Context, request func(source byte) (protocol.Frame, error)) (protocol.RequestDelivery, *protocol.Frame, error)
}

// BindIdleWork sets the work that runs in the idle time of the scheduler, after
// the register sweep has no more reads. Call it before Begin.
func (a *Acquisition) BindIdleWork(work func(context.Context, IdleWork)) {
	if a == nil || a.poller == nil {
		return
	}
	a.poller.mu.Lock()
	defer a.poller.mu.Unlock()
	a.poller.idleWork = work
}

func (p *vaillantSemanticPoller) runIdle(ctx context.Context) {
	p.sweepRegisters(ctx)
	p.mu.Lock()
	work := p.idleWork
	freshFor, retainFor := p.configInterval, p.dhwStaleTTL
	p.mu.Unlock()
	if work == nil || !p.tasks.idleAvailable(ctx) {
		return
	}
	if freshFor <= 0 {
		freshFor = defaultSemanticConfigInterval
	}
	work(ctx, IdleWork{Now: p.now, FreshFor: freshFor, RetainFor: retainFor, Hold: p.holdIdle, Read: p.readIdle, ReadOnce: p.readIdleOnce})
}

func (p *vaillantSemanticPoller) holdIdle(ctx context.Context, use func()) bool {
	schedule := semanticPollSchedule{pollMu: &p.pollMu}
	if _, suspended := schedule.suspension(); suspended || !p.pollMu.TryLock() {
		return false
	}
	defer p.pollMu.Unlock()
	if _, suspended := schedule.suspension(); suspended || !p.readMu.TryLock() {
		return false
	}
	defer p.readMu.Unlock()
	if !p.tasks.idleAvailable(ctx) {
		return false
	}
	use()
	return true
}

func (p *vaillantSemanticPoller) readIdle(ctx context.Context, request func(source byte) (protocol.Frame, error)) (*protocol.Frame, error) {
	frame, reqCtx, cancel, err := p.idleRequest(ctx, request)
	if err != nil {
		return nil, err
	}
	defer cancel()
	return p.sendSemanticFrame(reqCtx, frame)
}

func (p *vaillantSemanticPoller) readIdleOnce(ctx context.Context, request func(source byte) (protocol.Frame, error)) (protocol.RequestDelivery, *protocol.Frame, error) {
	frame, reqCtx, cancel, err := p.idleRequest(ctx, request)
	if err != nil {
		return protocol.RequestNotSent, nil, err
	}
	defer cancel()
	if p.bus == nil {
		return protocol.RequestNotSent, nil, fmt.Errorf("semantic bus unavailable")
	}
	if !p.admissionDispatchCurrent(reqCtx, frame.Source) {
		return protocol.RequestNotSent, nil, errRawFrameSourceNotAdmitted
	}
	delivery, reply, err := p.bus.SendOnce(reqCtx, frame)
	if !p.admissionDispatchCurrent(reqCtx, frame.Source) {
		return delivery, nil, errRawFrameSourceNotAdmitted
	}
	return delivery, reply, err
}

// idleRequest builds the frame of an idle read for the admitted source and the
// context that bounds its exchange.
func (p *vaillantSemanticPoller) idleRequest(ctx context.Context, request func(source byte) (protocol.Frame, error)) (protocol.Frame, context.Context, context.CancelFunc, error) {
	p.mu.Lock()
	source, timeout := p.source, p.requestTimeout
	p.mu.Unlock()
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	frame, err := request(source)
	if err != nil {
		return protocol.Frame{}, nil, nil, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	return frame, reqCtx, cancel, nil
}
