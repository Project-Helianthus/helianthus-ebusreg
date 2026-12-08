package driver

import (
	"context"
	"errors"
	"sync"

	"github.com/Project-Helianthus/helianthus-ebusgo/adaptermux"
	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/providers/vaillant"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/router"
)

func openOwnedSubstrate(ctx context.Context, options owner.Config) (owner.Substrate, error) {
	cfg := engine.DefaultConfig()
	transportConfig, err := engine.NormalizeTransportConfig(options.TransportConfig)
	if err != nil {
		return owner.Substrate{}, engine.RejectConfig(err)
	}
	cfg.TransportConfig = transportConfig
	cfg.ScanRequestTimeout = options.ScanRequestTimeout
	cfg.BroadcastListen = options.BroadcastListen
	cfg.ObserveFirstEnabled = options.ObserveFirstEnabled
	cfg.PassiveStateDirectApply = options.PassiveStateDirectApply
	cfg.PassiveConfigDirectApply = options.PassiveConfigDirectApply
	cfg.ExternalWritePolicy = options.ExternalWritePolicy
	cfg.ObserveFirstFlags = engine.NormalizeObserveFirstFeatureFlags(cfg.ObserveFirstEnabled, cfg.PassiveStateDirectApply, cfg.PassiveConfigDirectApply, cfg.ExternalWritePolicy)
	cfg.EvidenceBaselineTopologySeed = owner.BaselineTopologySeed()
	cfg.Collaborator = owner.EngineCollaborator{}

	closeTransport, err := openSubstrateTransport(ctx, &cfg, options)
	if err != nil {
		return owner.Substrate{}, err
	}
	store := engine.NewBusObservabilityStore(cfg)
	active := &activeObserverSlot{}
	cfg.BusConfig.Observer = engine.ChainBusObservers(cfg.BusConfig.Observer, store, active)
	bus := protocol.NewBus(cfg.Transport, cfg.BusConfig, options.QueueCapacity)
	devices := registry.NewDeviceRegistry(vaillant.Default())
	eventRouter := router.NewBusEventRouter(bus)
	return owner.Substrate{
		Bus:                  bus,
		Registry:             devices,
		Router:               eventRouter,
		Transport:            cfg.Transport,
		PassiveTransport:     cfg.PassiveTransport,
		AttachActiveObserver: active.attach,
		RefreshRouterPlanes:  func() int { return refreshRouterPlanes(devices, eventRouter) },
		PassiveState:         store.PassiveState,
		Observability:        store,
		CloseTransport:       closeTransport,
	}, nil
}

func openSubstrateTransport(ctx context.Context, cfg *engine.Config, options owner.Config) (func() error, error) {
	switch cfg.TransportConfig.Protocol {
	case engine.TransportAdapterDirect, "adapter-direct-ens":
		return openSubstrateAdapter(ctx, cfg, options)
	}
	raw, closeTransport, err := engine.OpenTransport(ctx, *cfg)
	cfg.Transport = raw
	return closeTransport, err
}

func openSubstrateAdapter(ctx context.Context, cfg *engine.Config, options owner.Config) (func() error, error) {
	endpoint := cfg.TransportConfig
	settings := adaptermux.AdapterDirectSettings{
		Protocol:                    string(endpoint.Protocol),
		Network:                     endpoint.Network,
		Address:                     endpoint.Address,
		DialTimeout:                 endpoint.DialTimeout,
		WriteTimeout:                endpoint.WriteTimeout,
		Timing:                      &options.AdapterMuxTiming,
		ProxyListenAddr:             options.ProxyListen,
		PhantomInitiatorRejectBytes: &options.PhantomInitiatorRejectBytes,
		BroadcastListen:             options.BroadcastListen,
	}
	lifetime, cancel := context.WithCancel(context.WithoutCancel(ctx))
	cancelOpen := context.AfterFunc(ctx, cancel)
	raw, _, closeTransport, err := adaptermux.OpenAdapterDirect(lifetime, &settings)
	cancelOpen()
	if err != nil {
		cancel()
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		cancel()
		return nil, errors.Join(err, closeTransport())
	}
	cfg.Transport = raw
	cfg.PassiveTransport = settings.PassiveTransport
	return func() error {
		defer cancel()
		return closeTransport()
	}, nil
}

func refreshRouterPlanes(devices *registry.DeviceRegistry, eventRouter *router.BusEventRouter) int {
	var planes []router.Plane
	devices.Iterate(func(entry registry.DeviceEntry) bool {
		for _, plane := range entry.Planes() {
			if route, ok := plane.(router.Plane); ok {
				planes = append(planes, route)
			}
		}
		return true
	})
	eventRouter.SetPlanes(planes)
	return len(planes)
}

func startOwnedBroadcastRouting(ctx context.Context, options owner.Config, substrate owner.Substrate, lane *passiveLane) (*passiveLane, error) {
	routingCtx, cancel := context.WithCancel(ctx)
	if lane == nil {
		cfg := engine.DefaultConfig()
		cfg.TransportConfig = options.TransportConfig
		cfg.PassiveTransport = substrate.PassiveTransport
		cfg.BroadcastListen = true
		cfg.Collaborator = owner.EngineCollaborator{}
		if !engine.PassiveTransportSupported(cfg) {
			cancel()
			return nil, nil
		}
		reconstructor, err := engine.StartPassiveTransactionReconstructor(routingCtx, cfg)
		if err != nil {
			cancel()
			return nil, err
		}
		lane = &passiveLane{cancel: cancel, reconstructor: reconstructor}
	}

	subscription, err := lane.reconstructor.Subscribe("broadcast-router", engine.PassiveSubscriberNonCritical, 0)
	if err != nil {
		cancel()
		return lane, err
	}
	done := make(chan struct{})
	detach := lane.detach
	lane.detach = func() {
		cancel()
		<-done
		if detach != nil {
			detach()
		}
	}
	go routePassiveBroadcasts(routingCtx, subscription, substrate.Router, done)
	return lane, nil
}

func routePassiveBroadcasts(ctx context.Context, subscription *engine.PassiveClassifiedSubscription, eventRouter *router.BusEventRouter, done chan<- struct{}) {
	defer close(done)
	defer subscription.Close()
	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-subscription.Events():
			if !ok || ctx.Err() != nil {
				return
			}
			if event.Kind == engine.PassiveClassifiedEventBroadcastFrame && event.HasRequest {
				eventRouter.HandleBroadcast(event.Request)
			}
		}
	}
}

func bindSubstrateObservability(ctx context.Context, store *engine.BusObservabilityStore, acquired *owner.Acquisition, passive *passiveLane) error {
	if store == nil {
		return nil
	}
	store.SetPassiveStateCallback(acquired.RefreshEnergyFreshnessMetrics)
	if passive == nil {
		return nil
	}
	return store.AttachReconstructor(ctx, passive.reconstructor)
}

type activeObserverSlot struct {
	mu       sync.RWMutex
	observer *protocol.BusObserver
}

func (slot *activeObserverSlot) OnBusEvent(event protocol.BusEvent) error {
	slot.mu.RLock()
	defer slot.mu.RUnlock()
	if slot.observer == nil {
		return nil
	}
	return (*slot.observer).OnBusEvent(event)
}

func (slot *activeObserverSlot) attach(observer protocol.BusObserver) func() {
	slot.mu.Lock()
	slot.observer = &observer
	slot.mu.Unlock()
	return func() {
		slot.mu.Lock()
		defer slot.mu.Unlock()
		if slot.observer == &observer {
			slot.observer = nil
		}
	}
}
