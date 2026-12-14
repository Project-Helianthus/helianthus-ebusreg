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

// report records the first terminal loss under the failure mutex and reports it to the attempt observer
// after the mutex is released, so a fence that stops the reporting never waits for a host callback. A loss
// decided before stop is still delivered once; none is decided after it.
func (failure *terminalFailure) report(trigger transport.LossTrigger, _ error) {
	failure.mu.Lock()
	attempts, generation, decided := failure.decide(trigger)
	recorded := failure.trigger
	failure.mu.Unlock()
	if decided && attempts != nil {
		attempts.lost(string(recorded), generation)
	}
}

// decide runs with failure.mu held. It returns the observer registration to notify, when the start was
// already reported to it, and whether this call recorded the loss. The trigger is replaced by an earlier one
// from the adapter.
func (failure *terminalFailure) decide(trigger transport.LossTrigger) (*attemptObserverRegistration, int, bool) {
	if failure.stopped || failure.detail != (semdriver.FailureDetail{}) {
		return nil, 0, false
	}
	select {
	case earlier, ok := <-failure.adapterLost:
		if ok {
			trigger = earlier
		}
	default:
	}
	if trigger == "" {
		return nil, 0, false
	}
	class := semdriver.FailureOther
	switch trigger {
	case transport.LossTriggerAdapterConnectionLost, transport.LossTriggerTransportClosed:
		class = semdriver.FailureTransportClosed
	}
	failure.detail = semdriver.FailureDetail{Class: class, Cause: "connection lost (" + string(trigger) + ")"}
	failure.trigger = trigger
	close(failure.done)
	return failure.attempts, failure.generation, true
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
