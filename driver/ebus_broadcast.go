package driver

import (
	"context"
	"errors"
	"expvar"
	"sync"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/router"
)

const broadcastSupervisorRecoveryWindow = 5 * time.Second

type broadcastSupervisorMetrics struct {
	state        *expvar.String
	transitions  *expvar.Map
	faults       *expvar.Map
	resubscribes *expvar.Int
	stateMu      sync.Mutex
	degraded     map[*broadcastSupervisor]struct{}
}

var ownedBroadcastMetrics = sync.OnceValue(func() *broadcastSupervisorMetrics {
	return &broadcastSupervisorMetrics{
		state:        broadcastMetric("observe_first_broadcast_supervisor_state", expvar.NewString),
		transitions:  broadcastMetric("observe_first_broadcast_supervisor_transitions_total", expvar.NewMap),
		faults:       broadcastMetric("observe_first_broadcast_supervisor_faults_total", expvar.NewMap),
		resubscribes: broadcastMetric("observe_first_broadcast_supervisor_resubscribe_total", expvar.NewInt),
		degraded:     make(map[*broadcastSupervisor]struct{}),
	}
})

func broadcastMetric[T expvar.Var](name string, register func(string) T) T {
	if metric, ok := expvar.Get(name).(T); ok {
		return metric
	}
	return register(name)
}

func startOwnedBroadcastRouting(ctx context.Context, options owner.Config, substrate owner.Substrate, lane *passiveLane) (*passiveLane, error) {
	if !options.BroadcastListen || substrate.Lent {
		return lane, nil
	}
	cfg := startupSourceEngineConfig(options, substrate)
	if !engine.PassiveTransportSupported(cfg) {
		return lane, nil
	}
	if substrate.Router == nil {
		return lane, errors.New("broadcast routing requires a router")
	}
	routingCtx, cancel := context.WithCancel(ctx)
	if lane == nil {
		reconstructor, err := engine.StartPassiveTransactionReconstructorWithTransport(routingCtx, cfg, passiveFailureWrapper(routingCtx, substrate.Lent))
		if err != nil {
			cancel()
			return nil, err
		}
		lane = &passiveLane{cancel: cancel, reconstructor: reconstructor}
	}
	subscribe := func() (*engine.PassiveClassifiedSubscription, error) {
		return lane.reconstructor.Subscribe("broadcast-listener", engine.PassiveSubscriberCritical, 0)
	}
	subscription, err := subscribe()
	if err != nil {
		cancel()
		return lane, err
	}
	done := make(chan struct{})
	supervisor := broadcastSupervisor{
		router:         substrate.Router,
		metrics:        ownedBroadcastMetrics(),
		recoveryWindow: broadcastSupervisorRecoveryWindow,
	}
	detach := lane.detach
	lane.detach = func() {
		cancel()
		<-done
		supervisor.setDegraded(false)
		if detach != nil {
			detach()
		}
	}
	go func() {
		defer close(done)
		supervisor.run(routingCtx, subscription, subscribe)
	}()
	return lane, nil
}

type broadcastSupervisor struct {
	router         *router.BusEventRouter
	metrics        *broadcastSupervisorMetrics
	recoveryWindow time.Duration
	recovery       *time.Timer
}

func (supervisor *broadcastSupervisor) run(ctx context.Context, subscription *engine.PassiveClassifiedSubscription, subscribe func() (*engine.PassiveClassifiedSubscription, error)) {
	supervisor.setDegraded(false)
	defer supervisor.stopRecovery()
	for supervisor.consume(ctx, subscription) && ctx.Err() == nil {
		next, err := subscribe()
		if err != nil {
			if ctx.Err() == nil {
				supervisor.markDegraded("resubscribe_failed")
			}
			return
		}
		supervisor.metrics.resubscribes.Add(1)
		subscription = next
	}
}

func (supervisor *broadcastSupervisor) consume(ctx context.Context, subscription *engine.PassiveClassifiedSubscription) bool {
	defer subscription.Close()
	for {
		var recovery <-chan time.Time
		if supervisor.recovery != nil {
			recovery = supervisor.recovery.C
		}
		select {
		case <-ctx.Done():
			return false
		case <-recovery:
			supervisor.markHealthy("fault_free_window")
		case event, ok := <-subscription.Events():
			if ctx.Err() != nil {
				return false
			}
			if !ok {
				return true
			}
			if event.Kind == engine.PassiveClassifiedEventBroadcastFrame && event.HasRequest &&
				supervisor.handleRouterFault(supervisor.router.HandleBroadcast(event.Request)) {
				return true
			}
			supervisor.markHealthy("post_reset_event")
		}
	}
}

func (supervisor *broadcastSupervisor) handleRouterFault(errs []error) bool {
	for _, err := range errs {
		if errors.Is(err, router.ErrBroadcastEventOverflow) {
			supervisor.metrics.faults.Add("router_overflow", 1)
			supervisor.markDegraded("router_overflow")
			return true
		}
	}
	return false
}

func (supervisor *broadcastSupervisor) markDegraded(reason string) {
	if supervisor.recovery == nil {
		supervisor.metrics.transitions.Add("healthy->degraded:"+reason, 1)
	}
	supervisor.setDegraded(true)
	supervisor.stopRecovery()
	if reason != "resubscribe_failed" {
		supervisor.recovery = time.NewTimer(supervisor.recoveryWindow)
	}
}

func (supervisor *broadcastSupervisor) markHealthy(reason string) {
	if supervisor.recovery != nil {
		supervisor.stopRecovery()
		supervisor.metrics.transitions.Add("degraded->healthy:"+reason, 1)
		supervisor.setDegraded(false)
	}
}

func (supervisor *broadcastSupervisor) setDegraded(degraded bool) {
	metrics := supervisor.metrics
	metrics.stateMu.Lock()
	defer metrics.stateMu.Unlock()
	if degraded {
		metrics.degraded[supervisor] = struct{}{}
	} else {
		delete(metrics.degraded, supervisor)
	}
	if len(metrics.degraded) > 0 {
		metrics.state.Set("degraded")
		return
	}
	metrics.state.Set("healthy")
}

func (supervisor *broadcastSupervisor) stopRecovery() {
	if supervisor.recovery != nil {
		supervisor.recovery.Stop()
		supervisor.recovery = nil
	}
}
