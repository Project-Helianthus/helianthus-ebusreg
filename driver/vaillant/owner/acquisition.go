package owner

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol/vaillant/b503"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner/b503session"
)

const (
	// ConfiguredMonitorTarget is the configured live-monitor target fenced at startup.
	ConfiguredMonitorTarget byte = 0x08

	acquisitionAdapterID = "ebus"
	historySessionIdle   = 30 * time.Second
)

// Acquisition is one Vaillant acquisition owner tied to its own history session.
type Acquisition struct {
	poller               *vaillantSemanticPoller
	publications         *publicationHub
	admissionMu          sync.Mutex
	admission            context.Context
	cancelAdmission      context.CancelFunc
	queuedAdmissions     map[semanticTaskKey]context.Context
	substrate            Substrate
	manager              *b503session.Manager
	dispatcher           *RawFrameDispatcher
	gate                 *dispatcherGate
	refreshCalls         atomic.Int32
	stopBroadcasts       func()
	pollingDone          <-chan struct{}
	passiveShadowWorkers sync.WaitGroup
	boundThermal         atomic.Pointer[boundBoilerThermal]
}

type dispatcherGate struct {
	mu      *sync.Mutex
	waiting atomic.Int32
}

func (g *dispatcherGate) Lock() {
	if g == nil || g.mu == nil {
		return
	}
	g.waiting.Add(1)
	g.mu.Lock()
	g.waiting.Add(-1)
}

func (g *dispatcherGate) Unlock() {
	if g == nil || g.mu == nil {
		return
	}
	g.mu.Unlock()
}

// AcquisitionView is the source and published zone and hot-water view of one owner.
type AcquisitionView struct {
	Source   byte
	Zones    int
	HotWater bool
}

// NewAcquisition returns an owner for cfg and substrate, tied to its own history session.
func NewAcquisition(cfg Config, substrate Substrate) *Acquisition {
	state := newRetainedSemanticState()
	if substrate.PassiveState != nil {
		state.SetEnergyPassiveStateProvider(substrate.PassiveState)
	}
	if cfg.HostSink != nil {
		state.hostSink = &hostSinkDelivery{sink: cfg.HostSink}
	}
	store := output.NewSemanticCacheStore(cfg.SemanticCachePath, nil)
	hydration, loaded := preloadSemanticCache(state, store)
	hub := newPublicationHub()
	hub.state = state
	if cfg.SteppedPassObserver != nil {
		hub.observe = cfg.SteppedPassObserver.ObservePublication
	}
	var events publicationEvents = hub
	if state.hostSink != nil {
		events = hostPublicationEvents{hub: hub, delivery: state.hostSink}
	}
	poller := newVaillantSemanticPoller(cfg, substrate, state, events, acquisitionCachePersister(store, cfg.SteppedPassObserver))
	if loaded {
		poller.HydrateFromCache(hydration)
	}
	acquired := &Acquisition{
		poller:       poller,
		publications: hub,
		substrate:    substrate,
	}
	acquired.manager = newHistorySession(acquired)
	acquired.gate = &dispatcherGate{mu: &acquired.poller.readMu}
	acquired.dispatcher = newHistoryDispatcher(cfg, substrate, acquired.poller, acquired.manager, acquired.gate)
	acquired.manager.SetCleanupDispatcher(func(ctx context.Context, target byte) b503session.DispatchOutcome {
		// Only the idle timer's own disable keeps the manager's cleanup budget
		// instead of the ordinary request timeout; cleanup that follows a failed
		// enable or read stays on the ordinary request path.
		if !b503session.IsAutonomousIdleCleanup(ctx) {
			return InvokeB503Operation(ctx, acquired.dispatcher, target, b503.EncodeLiveMonitorMain())
		}
		outcome := acquired.dispatcher.invokeAutomaticCleanup(ctx, target, b503.EncodeLiveMonitorMain())
		return b503session.DispatchOutcome{
			Response: outcome.Response, Emitted: outcome.Emitted, Native: outcome.Native,
			Err: outcome.Err, Transport: outcome.Transport,
		}
	})
	return acquired
}

func newHistorySession(acquired *Acquisition) *b503session.Manager {
	manager := b503session.New(
		b503session.TransportKey{AdapterInstanceID: acquisitionAdapterID},
		historySessionIdle,
		func(context.Context) (b503session.TransportKey, error) {
			acquired.refreshCalls.Add(1)
			return b503session.TransportKey{}, b503session.ErrTransportDown
		},
	)
	manager.ResetForRestart(ConfiguredMonitorTarget)
	return manager
}

func newHistoryDispatcher(cfg Config, substrate Substrate, poller *vaillantSemanticPoller, manager *b503session.Manager, gate sync.Locker) *RawFrameDispatcher {
	var bus b503Bus
	if substrate.Bus != nil {
		bus = substrate.Bus
	}
	return NewRawFrameDispatcherWithSourceProvider(bus, func() (byte, bool) {
		source, _ := poller.sourceAndCompanion()
		return source, source != 0
	}, gate, manager, cfg.SemanticRequestTimeout)
}

// Runtime returns the lifecycle runtime shared by the owner and its dispatcher.
func (a *Acquisition) Runtime() *B503Runtime {
	if a == nil || a.dispatcher == nil {
		return nil
	}
	return a.dispatcher.runtime
}

// History returns the session manager tied to this owner.
func (a *Acquisition) History() *b503session.Manager {
	if a == nil {
		return nil
	}
	return a.manager
}

// Schedule returns a copy of the owner's recurring task intervals.
func (a *Acquisition) Schedule() map[string]time.Duration {
	if a == nil || a.poller == nil {
		return nil
	}
	schedule := a.poller.pollSchedule()
	if schedule == nil {
		return map[string]time.Duration{}
	}
	out := make(map[string]time.Duration, len(schedule.recurring))
	for _, task := range schedule.recurring {
		out[string(task.key)] = task.interval
	}
	return out
}

// Views returns the owner's source and published zone and hot-water view.
func (a *Acquisition) Views() AcquisitionView {
	if a == nil || a.poller == nil {
		return AcquisitionView{}
	}
	source, _ := a.poller.sourceAndCompanion()
	view := AcquisitionView{Source: source}
	published := publicationOwner(a.poller)
	if published == nil || published.state == nil {
		return view
	}
	view.Zones = len(published.state.Zones())
	view.HotWater = published.state.DHW() != nil
	return view
}

// SetSource rebinds the initiator the owner admits.
func (a *Acquisition) SetSource(source byte) {
	if a == nil || a.poller == nil {
		return
	}
	a.poller.SetSourceAndCompanion(source, 0)
}

// Source returns the initiator the owner admits.
func (a *Acquisition) Source() byte {
	if a == nil || a.poller == nil {
		return 0
	}
	source, _ := a.poller.sourceAndCompanion()
	return source
}

// Transport returns the substrate transport the owner was built with.
func (a *Acquisition) Transport() transport.RawTransport {
	if a == nil {
		return nil
	}
	return a.substrate.Transport
}

// LockDispatcher holds the poller exchange lock the dispatcher uses.
func (a *Acquisition) LockDispatcher() {
	if a != nil && a.gate != nil {
		a.gate.Lock()
	}
}

// UnlockDispatcher releases the poller exchange lock.
func (a *Acquisition) UnlockDispatcher() {
	if a != nil && a.gate != nil {
		a.gate.Unlock()
	}
}

// DispatcherWaiting reports how many callers are blocked on the dispatcher lock.
func (a *Acquisition) DispatcherWaiting() int {
	if a == nil || a.gate == nil {
		return 0
	}
	return int(a.gate.waiting.Load())
}

// Invoke sends one payload through the owner's dispatcher.
func (a *Acquisition) Invoke(ctx context.Context, target byte, payload []byte) ([]byte, error) {
	if a == nil || a.dispatcher == nil {
		return nil, errRawFrameMisconfigured
	}
	return a.dispatcher.Invoke(ctx, target, payload)
}

// HoldStartup keeps the owner's polling loops waiting. Call it before Begin.
func (a *Acquisition) HoldStartup() {
	if a == nil || a.poller == nil || a.poller.startupBarrier != nil {
		return
	}
	a.poller.startupBarrier = make(chan struct{})
}

// Begin starts the owner's schedule on ctx.
func (a *Acquisition) Begin(ctx context.Context) {
	if a == nil || a.poller == nil {
		return
	}
	a.poller.setInstallationContext(ctx)
	a.pollingDone = a.poller.pollSchedule().Start(ctx)
	if events := a.substrate.Router.Events(); events != nil {
		if ctx == nil {
			ctx = context.Background()
		}
		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		a.stopBroadcasts = func() {
			cancel()
			<-done
		}
		publication := publicationOwner(a.poller)
		go func() {
			defer close(done)
			publication.runBroadcasts(runCtx, events)
		}()
	}
}

// WaitPolling waits for the polling schedule started by Begin to finish.
func (a *Acquisition) WaitPolling() {
	if a.pollingDone != nil {
		<-a.pollingDone
	}
}

// AttachPassiveShadowProducer subscribes the owner to the driver's adjudicated passive feed.
func (a *Acquisition) AttachPassiveShadowProducer(ctx context.Context, deduplicator *engine.ActivePassiveDeduplicator) error {
	if a == nil {
		return nil
	}
	return a.poller.attachPassiveShadowProducer(ctx, deduplicator, &a.passiveShadowWorkers)
}

// WaitPassiveShadowProducer joins the passive subscription workers after cancellation.
func (a *Acquisition) WaitPassiveShadowProducer() {
	if a != nil {
		a.passiveShadowWorkers.Wait()
	}
}

// WatchObserver returns the shadow cache that records this owner's active watch keys.
func (a *Acquisition) WatchObserver() engine.WatchObserver {
	return a.poller.shadow
}

// Suspend stops acquisition at the next task boundary.
func (a *Acquisition) Suspend() {
	if a != nil && a.poller != nil {
		a.admissionMu.Lock()
		defer a.admissionMu.Unlock()
		a.clearAdmission()
		a.poller.SuspendAcquisition()
	}
}

// WithdrawAdmission suspends polling and withdraws the admitted boiler-flow state.
func (a *Acquisition) WithdrawAdmission() error {
	if a == nil || a.poller == nil {
		return nil
	}
	a.Suspend()
	return a.WithdrawBoilerThermal()
}

// ReleaseCatalogueState drops this owner's codebook, boiler-dictionary and energy-catalogue state.
func (a *Acquisition) ReleaseCatalogueState() {
	if a == nil || a.poller == nil {
		return
	}
	if a.stopBroadcasts != nil {
		a.stopBroadcasts()
	}
	a.poller.releaseCatalogueState()
}

// CatalogueStateReleased reports whether this owner's catalogue state has been released.
func (a *Acquisition) CatalogueStateReleased() bool {
	if a == nil || a.poller == nil {
		return false
	}
	return a.poller.catalogueStateReleased()
}

// RefreshCalls reports how often the history refresh stub has run.
func (a *Acquisition) RefreshCalls() int {
	if a == nil {
		return 0
	}
	return int(a.refreshCalls.Load())
}

// SourceUnavailable reports whether err is a source-admission failure.
func SourceUnavailable(err error) bool {
	return errors.Is(err, errRawFrameSourceNotAdmitted)
}
