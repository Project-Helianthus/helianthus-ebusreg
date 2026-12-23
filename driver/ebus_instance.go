package driver

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/adaptermux"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
)

var _ semdriver.Instance = (*instance)(nil)

type instance struct {
	key           semdriver.InstanceKey
	cfg           owner.Config
	startupSource startupSourceOptions
	startupUnits  startupUnits
	open          openFunc
	factory       *Factory
	attempts      *attemptObserverRegistration
	run           *instanceRun
	adapterCarry  *adaptermux.Carry
	adapterSyn    *adapterSynCarry
	adapterMux    *adaptermux.Mux
	// enh is set for an owned ENH connection: once it is fenced the connection is closed for good, so the
	// instance cannot be admitted again and is rebuilt instead.
	enh *enhShutdown

	// listenWarmup and passiveRecoveryHysteresis shorten waits for a test; zero keeps the product waits.
	listenWarmup              time.Duration
	passiveRecoveryHysteresis time.Duration

	// beforeCloseOutcome is a test barrier between the close step's timeout and the sample of the shutdown outcome.
	beforeCloseOutcome func()
	// afterCloseOutcome is a test barrier between the stop's close-outcome snapshot and its observation of the
	// close step; it receives the close step's completion channel.
	afterCloseOutcome func(closed <-chan struct{})
	// afterCloseObservation is a test barrier after that observation and before the report is composed.
	afterCloseObservation func()

	mu               sync.Mutex
	started          bool
	awaitAdmission   bool
	holdPolling      bool
	stepped          steppedPass
	steppedWork      sync.WaitGroup
	cancel           context.CancelFunc
	runCtx           context.Context
	acquired         *owner.Acquisition
	substrate        owner.Substrate
	busDone          <-chan struct{}
	fenceOnce        sync.Once
	failure          atomic.Pointer[terminalFailure]
	passive          *passiveLane
	sourceHooks      startupSourceHooks
	admissionState   string
	busAdmission     busAdmissionTransition
	admissionDone    chan struct{}
	runtimeState     RuntimeStateHook
	addressTable     *AddressTable
	addressObserver  RuntimeStateObserver
	addressTableDone chan struct{}
	lateDevices      *lateDevicePromoter
	vendor           *vendorDevices
	revalidationDone chan struct{}
	startupScan      startupScanOptions
	scanSignals      StartupScanSignals
	scanRebuild      func() error
	scanDelayed      sync.WaitGroup
	ownedFlow        ownedBoilerFlowSlot
	explorer         *explorerScans
	fenceCleanups    fenceCleanupQueue
	// admitMu orders host admissions and withdrawals, which call the hub, without holding mu across
	// that call, so a fence never waits behind a slow host callback.
	admitMu sync.Mutex
	// beforeAdmitBind runs in Factory.Admit after the first admission check and before the owner binds the
	// admission, under admitMu alone; only tests set it.
	beforeAdmitBind func()
	// afterAdmitBind runs in Factory.Admit once the owner bound the admission and before the instance
	// marks it active, under admitMu alone; only tests set it.
	afterAdmitBind func()
	// afterWithdrawSuspend runs in Factory.Withdraw between the owner's suspension and the withdrawal of
	// its published fact, under admitMu alone; only tests set it.
	afterWithdrawSuspend func()
	// stopWithdrawPending and stopRestErr are written by the stop drain and read once it is joined.
	stopWithdrawPending error
	stopRestErr         error
}

// markStarting refuses a startup selection observer for the key until the returned release runs,
// wherever Start pauses (session lookup, transport open, the failed-attempt report) and until it returns.
func (f *Factory) markStarting(key semdriver.InstanceKey) func() {
	f.mu.Lock()
	f.startingKeys[key]++
	f.mu.Unlock()
	return func() {
		f.mu.Lock()
		if f.startingKeys[key]--; f.startingKeys[key] <= 0 {
			delete(f.startingKeys, key)
		}
		f.mu.Unlock()
	}
}

// Start opens the instance transport, prepares its passive lane and starts its owner.
func (i *instance) Start(ctx context.Context, session semdriver.Session) error {
	if i == nil {
		return errors.New("nil instance")
	}
	defer i.factory.markStarting(i.key)()
	i.startupUnits.begin()
	i.attempts.begin()
	err := i.startGeneration(ctx, session)
	if err != nil {
		i.attempts.failed(err)
	}
	return err
}

func (i *instance) start(ctx context.Context, session semdriver.Session, run *instanceRun) error {
	i.mu.Lock()
	if i.open == nil {
		i.mu.Unlock()
		return errors.New("ebus transport is not open")
	}
	cfg, open, hold := i.cfg, i.open, i.holdPolling
	i.mu.Unlock()

	if session == nil {
		return errors.New("ebus factory requires a session")
	}
	registry := session.Native()
	if registry == nil {
		return errors.New("ebus factory requires a native registry")
	}
	i.factory.mu.Lock()
	planned := i.factory.planned[i.key]
	i.factory.mu.Unlock()
	ctx = i.factory.teardownFixture.withContext(ctx)
	failure := &terminalFailure{done: make(chan struct{})}
	adapter := &adapterOpen{carry: i.adapterCarry, syn: i.adapterSyn}
	openCtx := failure.openContext(ctx, i.factory.ownedTransport)
	if i.factory.ownedTransport {
		openCtx = context.WithValue(openCtx, adapterOpenKey{}, adapter)
	}
	substrate, err := open(openCtx, cfg)
	if err != nil {
		if i.factory.ownedTransport {
			return &StartFailure{err: err}
		}
		return err
	}
	if substrate.Bus != nil {
		i.factory.mu.Lock()
		run.rolloutBus = substrate.Bus
		i.factory.mu.Unlock()
	}
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	runCtx = context.WithValue(runCtx, terminalFailureKey{}, failure)
	runCtx = owner.ContextWithInstallationSession(runCtx, session)
	i.mu.Lock()
	var reportUnitFailure, reportScanFailure, afterStart func()
	defer func() {
		i.mu.Unlock()
		if reportUnitFailure != nil {
			reportUnitFailure()
		}
		if reportScanFailure != nil {
			reportScanFailure()
		}
		if afterStart != nil {
			afterStart()
		}
	}()
	if i.stepped.enabled {
		cfg.SteppedPassObserver = i.stepped.observer
	}
	store := substrate.Observability
	if store != nil {
		cfg.WatchEfficiencyObserver = store
	}
	cfg.HostSink = i.factory.startHostSink(i.key)
	acquired := owner.NewAcquisition(cfg, substrate)
	if i.stepped.enabled {
		acquired.PrepareSteppedPass(runCtx, i.stepped.now, i.stepped.pause)
	}
	passive, err := i.startInstancePassiveLane(runCtx, cfg, substrate, acquired)
	if err != nil {
		reportUnitFailure = i.startupUnits.fail(passiveObserveFirstUnit, err)
	} else {
		err = bindSubstrateObservability(runCtx, store, acquired, passive)
	}
	manualAdmission := i.awaitAdmission
	hooks := i.factory.startupSourceHooksFor(i.key)
	passiveConfig := i.sourceSelectionEngineConfig(cfg, substrate)
	scanOptions := planned.discoveryScan
	if (hold || i.stepped.enabled) && !scanOptions.explicit {
		scanOptions.enabled = false
	}
	var decision StartupSourceSelection
	if err == nil && !manualAdmission {
		decision, reportUnitFailure, err = i.selectStartupSourceForHandoff(ctx, cfg, passiveConfig, passive, hooks, scanOptions)
	}
	inventory := newDeviceViewSource(substrate.Registry, acquired.RetainedView())
	if err == nil {
		roots := i.startBusViewRoots(runCtx, acquired, manualAdmission)
		roots = append(roots, inventory.roots(runCtx)...)
		err = i.registerNative(runCtx, session, registry, substrate, acquired, roots)
	}
	if err != nil {
		rollbackStart(acquired, passive, cancel, substrate, adapter)
		return err
	}
	if planned.startupScan.enableStaticSeedTable && substrate.Registry != nil {
		applyStaticSeedTable(substrate.Registry)
	}
	inventory.retainStartup()
	acquired.Suspend()
	revalidate := !manualAdmission && i.runtimeState != nil && decision.Method != "" && substrate.Registry != nil
	if substrate.Bus != nil && (store != nil || scanOptions.enabled || revalidate) {
		substrate.Bus.Run(runCtx)
		i.busDone = substrate.Bus.Done()
	}
	if substrate.Registry != nil {
		i.addressTable = NewAddressTable(substrate.Registry)
	}
	var localBarrier <-chan struct{}
	if manualAdmission {
		i.scanSignals, reportScanFailure = i.startScan(runCtx, cfg, scanOptions, substrate)
	} else {
		hooks = i.withAddressTable(i.withRuntimeRevalidation(hooks))
		localBarrier, afterStart = i.prepareStartupAdmission(acquired, hooks, decision)
		i.scanSignals, reportScanFailure = i.startSelectedScan(runCtx, cfg, scanOptions, substrate, decision)
		hold = hold || !admissionReleasesBarrier(passiveConfig, decision)
	}
	if hold {
		acquired.HoldStartup()
	}
	if !i.stepped.enabled {
		if !hold {
			if localBarrier == nil {
				localBarrier = i.scanSignals.SemanticBootstrapReady
			}
			if i.scanSignals.SemanticBootstrapReady != nil {
				localBarrier = i.ownedPollingBarrier(runCtx, localBarrier)
			}
			acquired.SetStartupScanBarrier(localBarrier)
		}
		acquired.Begin(runCtx)
	}
	i.started = true
	i.cancel = cancel
	i.runCtx = runCtx
	i.acquired = acquired
	i.substrate = substrate
	i.adapterMux, i.enh = adapter.mux, adapter.enh
	i.passive = passive
	i.startVendorConsumer(runCtx)
	i.sourceHooks = hooks
	i.startupScan = planned.startupScan
	i.startLateDevices()
	failure.started(i.attempts)
	i.failure.Store(failure)
	return nil
}

// rollbackStart undoes a start that failed before the substrate was installed. Nothing was admitted to the
// bus, so an owned ENH connection is rolled back without launching a write deadline call for work that never
// existed; its Close is still joined. Other substrates close as before.
func rollbackStart(acquired *owner.Acquisition, passive *passiveLane, cancel context.CancelFunc, substrate owner.Substrate, adapter *adapterOpen) {
	acquired.StopHostSink()
	_ = passive.close(acquired)
	cancel()
	if adapter.enh != nil {
		substrate.CloseTransport = adapter.enh.rollback
	}
	_ = closeSubstrate(substrate)
}

// registerNative registers the indexed views and device rows first, then the root-node methods and streams.
func (i *instance) registerNative(runCtx context.Context, session semdriver.Session, registry semdriver.NativeRegistry,
	substrate owner.Substrate, acquired *owner.Acquisition, roots []output.QueryViewRoot) error {
	nodes, err := registerFactoryDevices(registry, i.key, acquired, roots...)
	if err != nil {
		return err
	}
	// The other makers' devices are read after the scheduled reads, in the
	// idle time of the scheduler.
	i.vendor = newVendorDevices(substrate.Registry, nodes, newVendorFlow(session, i.key))
	i.vendor.send = i.sendVendorWrite
	acquired.BindIdleWork(i.vendor.idle)
	if err := registerInstanceMethods(registry, i, acquired); err != nil {
		return err
	}
	if err := registerInstanceStreams(runCtx, registry, i, acquired); err != nil {
		return err
	}
	return registerInstanceExplorer(runCtx, registry, i)
}

func (i *instance) startBusViewRoots(runCtx context.Context, acquired *owner.Acquisition, manualAdmission bool) []output.QueryViewRoot {
	var admission func() busAdmissionTransition
	if !manualAdmission {
		admission = i.busAdmissionSnapshot
	}
	bus := busViewSource{acquired: acquired, cadence: acquired.Schedule()["refresh_state"], admission: admission}
	return bus.roots(runCtx)
}

// FenceWithdrawal suspends the running owner without a supervisor callback.
//
// The call returns after the local fence alone: the transport is fenced, the source admission is
// suspended, the history ownership is reset and the admission state is cleared, all before it returns.
// It never waits for the host. Completing the withdrawal of an owned boiler flow fact that the fence
// ends calls the host's hub, so that work is queued for the exact admission that was current at the fence
// and runs on the instance's single tracked cleanup worker; Stop waits for it. The fence is therefore
// immediate and local, the withdrawal of the published fact is complete only once that cleanup ran.
func (i *instance) FenceWithdrawal() {
	i.fence(true)
}

// fenceCleanupTarget is the exact owner and source admission a fence ended.
type fenceCleanupTarget struct {
	acquired  *owner.Acquisition
	admission context.Context
}

// fenceWithdrawal fences the owner and returns the withdrawal of the owned boiler flow fact that the
// fence ends, or nil, for the caller to run. The withdrawal reaches only the binding of the admission
// that was current at the fence: a binding of a newer admission is left alone.
func (i *instance) fenceWithdrawal() func() {
	target := i.fence(false)
	if target == nil {
		return nil
	}
	return func() { i.withdrawFenced(target.acquired, target.admission) }
}

// fence performs the local fence under the instance lock and calls no host function. With queue the
// withdrawal of the fact of the admission that was current at the fence is queued before the lock is
// released, so a Stop that begins afterwards finds it. It returns nil for a stopped instance.
func (i *instance) fence(queue bool) *fenceCleanupTarget {
	if i == nil {
		return nil
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.cancel == nil {
		return nil
	}
	acquired := i.acquired
	i.fenceTransport()
	// The owner captures the admission it cancels and suspends in one step, after the transport fence, so
	// an admission that bound while the transport was being fenced is the one that ends, and the
	// cleanup targets exactly it.
	admission := acquired.SuspendForFence()
	i.acquired.History().ResetForRestart()
	i.admissionState = ""
	target := &fenceCleanupTarget{acquired: acquired, admission: admission}
	if queue && admission != nil {
		i.fenceCleanups.submit(i, target)
	}
	return target
}

func (i *instance) running() bool {
	if i == nil {
		return false
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.runCtx != nil && i.runCtx.Err() == nil
}

func closeSubstrate(substrate owner.Substrate) error {
	return errors.Join(closeObservability(substrate), closeTransport(substrate))
}

func closeObservability(substrate owner.Substrate) error {
	if store := substrate.Observability; store != nil {
		store.SetPassiveStateCallback(nil)
		return store.Close()
	}
	return nil
}

func closeTransport(substrate owner.Substrate) error {
	if substrate.CloseTransport != nil {
		return substrate.CloseTransport()
	}
	if substrate.Transport != nil {
		return substrate.Transport.Close()
	}
	return nil
}
