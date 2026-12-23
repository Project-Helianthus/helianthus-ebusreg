package driver

import (
	"context"
	"errors"
	"net"
	"sync"

	"github.com/Project-Helianthus/helianthus-ebusgo/adaptermux"
	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/providers/vaillant"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/router"
)

type adapterOpenKey struct{}

type adapterOpen struct {
	carry *adaptermux.Carry
	syn   *adapterSynCarry
	mux   *adaptermux.Mux
	// enh is the shutdown of an owned ENH connection, whose fence closes the transport for good.
	enh *enhShutdown
}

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

	fenceTransport, closeTransport, err := openSubstrateTransport(ctx, &cfg, options)
	if err != nil {
		return owner.Substrate{}, err
	}
	store := engine.NewBusObservabilityStore(cfg)
	identification := engine.NewIdentificationEvidenceStore(nil)
	active := &activeObserverSlot{}
	cfg.BusConfig.Observer = engine.ChainBusObservers(cfg.BusConfig.Observer, store, identification, active)
	busTransport := cfg.Transport
	if failure := terminalFailureFromContext(ctx); failure != nil {
		busTransport = transport.WithFailureReport(busTransport, failure.report)
	}
	bus := protocol.NewBus(busTransport, cfg.BusConfig, options.QueueCapacity)
	devices := registry.NewDeviceRegistry(vaillant.Default())
	eventRouter := router.NewBusEventRouter(bus)
	return owner.Substrate{
		Bus:                    bus,
		Registry:               devices,
		Router:                 eventRouter,
		Transport:              cfg.Transport,
		PassiveTransport:       cfg.PassiveTransport,
		AttachActiveObserver:   active.attach,
		RefreshRouterPlanes:    func() int { return refreshRouterPlanes(devices, eventRouter) },
		PassiveState:           store.PassiveState,
		Observability:          store,
		IdentificationEvidence: identification,
		FenceTransport:         fenceTransport,
		CloseTransport:         closeTransport,
	}, nil
}

func openSubstrateTransport(ctx context.Context, cfg *engine.Config, options owner.Config) (func(), func() error, error) {
	switch cfg.TransportConfig.Protocol {
	case engine.TransportAdapterDirect, "adapter-direct-ens":
		return openSubstrateAdapter(ctx, cfg, options)
	}
	// An owned ENH connection is decorated by the transport library after its own dial and TCP setup and
	// before initialization; the wrapper shares the retirement state with the fence. The library decides by the
	// endpoint as configured, before normalization, so the original address is passed along with the wrapper.
	var retirement *enhRetirement
	var wrap func(net.Conn) net.Conn
	openConfig := *cfg
	if interruptibleENHEndpoint(cfg.TransportConfig.Protocol, options.TransportConfig.Address) {
		retirement = &enhRetirement{}
		wrap = ownedTeardownENHWrapper(ctx, retirement)
		openConfig.TransportConfig.Address = options.TransportConfig.Address
	}
	raw, closeTransport, err := engine.OpenTransportWithENHConnWrapper(ctx, openConfig, wrap)
	cfg.Transport = raw
	if enh, ok := raw.(*transport.ENHTransport); retirement != nil && err == nil && ok {
		var beforeClose func()
		if failure := terminalFailureFromContext(ctx); failure != nil {
			beforeClose = failure.stop
		}
		gate := &enhWireGate{ENHTransport: enh, retirement: retirement}
		cfg.Transport = gate
		shutdown := newEnhShutdown(closeTransport, beforeClose, gate)
		if adapter, _ := ctx.Value(adapterOpenKey{}).(*adapterOpen); adapter != nil {
			adapter.enh = shutdown
		}
		return shutdown.fence, shutdown.close, nil
	}
	return nil, closeTransport, err
}

func openSubstrateAdapter(ctx context.Context, cfg *engine.Config, options owner.Config) (func(), func() error, error) {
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
	adapter, _ := ctx.Value(adapterOpenKey{}).(*adapterOpen)
	if adapter != nil {
		settings.Carry = adapter.carry
	}
	failure := terminalFailureFromContext(ctx)
	if failure != nil {
		settings.OnConnectionLost = failure.adapterReported
	}
	lifetime, cancel := context.WithCancel(context.WithoutCancel(ctx))
	cancelOpen := context.AfterFunc(ctx, cancel)
	raw, mux, closeTransport, err := adaptermux.OpenAdapterDirect(lifetime, &settings)
	cancelOpen()
	if err != nil {
		cancel()
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		cancel()
		return nil, nil, errors.Join(err, closeTransport())
	}
	if failure != nil {
		failure.attachAdapter(mux.Lost())
	}
	if adapter != nil {
		adapter.mux = mux
	}
	cfg.Transport = raw
	cfg.PassiveTransport = settings.PassiveTransport
	return mux.Fence, func() error {
		defer cancel()
		err := closeTransport()
		if adapter != nil {
			adapter.syn.retire(mux, mux.ActiveTxnSnapshot())
		}
		return err
	}, nil
}

func refreshRouterPlanes(devices *registry.DeviceRegistry, eventRouter *router.BusEventRouter) int {
	var planes []router.Plane
	for _, plane := range devices.PlaneReferences() {
		if route, ok := plane.(router.Plane); ok {
			planes = append(planes, route)
		}
	}
	eventRouter.SetPlanes(planes)
	return len(planes)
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
