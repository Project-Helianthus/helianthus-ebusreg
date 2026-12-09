package driver

import (
	"context"
	"sync"

	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

var (
	_ semdriver.TerminalFailureSource       = (*instance)(nil)
	_ semdriver.TerminalFailureDetailSource = (*instance)(nil)
)

type terminalFailureKey struct{}

type terminalFailure struct {
	mu          sync.Mutex
	done        chan struct{}
	adapterLost <-chan transport.LossTrigger
	detail      semdriver.FailureDetail
	trigger     transport.LossTrigger
	attempts    *attemptObserverRegistration
	generation  int
	stopped     bool
}

func terminalFailureFromContext(ctx context.Context) *terminalFailure {
	failure, _ := ctx.Value(terminalFailureKey{}).(*terminalFailure)
	return failure
}

func (failure *terminalFailure) openContext(ctx context.Context, ownedTransport bool) context.Context {
	if ownedTransport {
		return context.WithValue(ctx, terminalFailureKey{}, failure)
	}
	return ctx
}

func (failure *terminalFailure) attachAdapter(lost <-chan transport.LossTrigger) {
	failure.mu.Lock()
	failure.adapterLost = lost
	failure.mu.Unlock()
	failure.report("", nil)
}

func (failure *terminalFailure) adapterReported(trigger string) {
	failure.report(transport.LossTrigger(trigger), nil)
}

func (failure *terminalFailure) report(trigger transport.LossTrigger, _ error) {
	failure.mu.Lock()
	defer failure.mu.Unlock()
	if failure.stopped || failure.detail != (semdriver.FailureDetail{}) {
		return
	}
	select {
	case earlier, ok := <-failure.adapterLost:
		if ok {
			trigger = earlier
		}
	default:
	}
	if trigger == "" {
		return
	}
	class := semdriver.FailureOther
	switch trigger {
	case transport.LossTriggerAdapterConnectionLost, transport.LossTriggerTransportClosed:
		class = semdriver.FailureTransportClosed
	}
	failure.detail = semdriver.FailureDetail{Class: class, Cause: "connection lost (" + string(trigger) + ")"}
	failure.trigger = trigger
	if failure.attempts != nil {
		failure.attempts.lost(string(trigger), failure.generation)
	}
	close(failure.done)
}

func (failure *terminalFailure) stop() {
	failure.mu.Lock()
	defer failure.mu.Unlock()
	failure.stopped = true
}

func passiveFailureWrapper(ctx context.Context, lent bool) func(transport.RawTransport) transport.RawTransport {
	failure := terminalFailureFromContext(ctx)
	if lent || failure == nil {
		return nil
	}
	return func(raw transport.RawTransport) transport.RawTransport {
		return transport.WithPassiveFailureReport(raw, func(trigger transport.LossTrigger, err error) {
			if ctx.Err() == nil {
				failure.report(trigger, err)
			}
		})
	}
}

func (i *instance) TerminalFailure() <-chan struct{} {
	failure := i.failure.Load()
	if failure == nil {
		return nil
	}
	return failure.done
}

func (i *instance) TerminalFailureDetail() semdriver.FailureDetail {
	failure := i.failure.Load()
	if failure == nil {
		return semdriver.FailureDetail{}
	}
	select {
	case <-failure.done:
		return failure.detail
	default:
		return semdriver.FailureDetail{}
	}
}
