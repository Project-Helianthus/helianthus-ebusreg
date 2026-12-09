package driver

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
)

var _ semdriver.Instance = (*instance)(nil)

type instance struct {
	key           semdriver.InstanceKey
	cfg           owner.Config
	startupSource startupSourceOptions
	open          openFunc
	factory       *Factory
	attempts      *attemptObserverRegistration

	mu               sync.Mutex
	started          bool
	awaitAdmission   bool
	holdPolling      bool
	stepped          steppedPass
	cancel           context.CancelFunc
	runCtx           context.Context
	acquired         *owner.Acquisition
	substrate        owner.Substrate
	failure          atomic.Pointer[terminalFailure]
	passive          *passiveLane
	closeLentPassive func() error
	sourceHooks      startupSourceHooks
	admissionState   string
	admissionDone    chan struct{}
	runtimeState     RuntimeStateHook
	addressTable     *AddressTable
	addressObserver  RuntimeStateObserver
	addressTableDone chan struct{}
	lateDevices      *lateDevicePromoter
	revalidationDone chan struct{}
	startupScan      startupScanOptions
	scanSignals      StartupScanSignals
	lentStartupScan  <-chan struct{}
	scanRebuild      func() error
	scanDelayed      sync.WaitGroup
	stopDone         chan struct{}
	stopReport       semdriver.CloseReport
}

// Start opens the instance transport, prepares its passive lane and starts its owner.
func (i *instance) Start(ctx context.Context, session semdriver.Session) error {
	if i == nil {
		return errors.New("nil instance")
	}
	i.attempts.begin()
	err := i.start(ctx, session)
	if err != nil {
		i.attempts.failed(err)
	}
	return err
}

func (i *instance) start(ctx context.Context, session semdriver.Session) error {
	i.mu.Lock()
	if i.started {
		i.mu.Unlock()
		return errors.New("instance already started")
	}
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
	if ctx == nil {
		ctx = context.Background()
	}
	i.factory.mu.Lock()
	planned := i.factory.planned[i.key]
	i.factory.mu.Unlock()
	failure := &terminalFailure{done: make(chan struct{})}
	substrate, err := open(failure.openContext(ctx, i.factory.ownedTransport), cfg)
	if err != nil {
		if i.factory.ownedTransport {
			return &StartFailure{err: err}
		}
		return err
	}
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	runCtx = context.WithValue(runCtx, terminalFailureKey{}, failure)
	runCtx = owner.ContextWithInstallationSession(runCtx, session)
	i.mu.Lock()
	var afterStart func()
	defer func() {
		i.mu.Unlock()
		if afterStart != nil {
			afterStart()
		}
	}()
	if i.started {
		cancel()
		_ = closeSubstrate(substrate)
		return errors.New("instance already started")
	}
	if i.stepped.enabled {
		cfg.SteppedPassObserver = i.stepped.observer
	}
	store := substrate.Observability
	if substrate.Lent {
		store = nil
	}
	if store != nil {
		cfg.WatchEfficiencyObserver = store
	}
	cfg.HostSink = i.factory.startHostSink(i.key)
	closeLentPassive := i.factory.startLentObservation(i.key, &cfg, &substrate)
	acquired := owner.NewAcquisition(cfg, substrate)
	if i.stepped.enabled {
		acquired.PrepareSteppedPass(runCtx, i.stepped.now, i.stepped.pause)
	}
	passive, err := startPassiveLane(runCtx, cfg, substrate, acquired)
	if err == nil && i.factory.ownedTransport {
		passive, err = startOwnedBroadcastRouting(runCtx, cfg, substrate, passive)
	}
	if err == nil && passive == nil && substrate.PassiveTransport != nil && closeLentPassive == nil {
		passive, err = startReportingSourceLane(runCtx, cfg, substrate)
	}
	if err == nil {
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
		decision, err = i.selectInstanceStartupSource(ctx, cfg, passiveConfig, passive, hooks, scanOptions)
	}
	if err == nil {
		err = registerFactoryIndex(registry, i.key, acquired)
	}
	if err != nil {
		acquired.StopHostSink()
		_ = passive.close(acquired)
		cancel()
		if closeLentPassive != nil {
			_ = closeLentPassive()
		}
		_ = closeSubstrate(substrate)
		return err
	}
	if planned.startupScan.enableStaticSeedTable && substrate.Registry != nil {
		applyStaticSeedTable(substrate.Registry)
	}
	acquired.Suspend()
	revalidate := !manualAdmission && i.runtimeState != nil && decision.Method != "" && substrate.Registry != nil
	if substrate.Bus != nil && (store != nil || (scanOptions.enabled || revalidate) && !substrate.Lent) {
		substrate.Bus.Run(runCtx)
	}
	if !substrate.Lent && substrate.Registry != nil {
		i.addressTable = NewAddressTable(substrate.Registry)
	}
	var localBarrier <-chan struct{}
	if manualAdmission {
		i.scanSignals = i.startScan(runCtx, cfg, scanOptions, substrate)
	} else {
		hooks = i.withAddressTable(i.withRuntimeRevalidation(hooks))
		localBarrier, afterStart = i.prepareStartupAdmission(acquired, hooks, decision)
		i.scanSignals = i.startSelectedScan(runCtx, cfg, scanOptions, substrate, decision)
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
			acquired.SetStartupScanBarrier(i.startupScanBarrier(runCtx, substrate.Lent, localBarrier))
		}
		acquired.Begin(runCtx)
	}
	i.started = true
	i.cancel = cancel
	i.runCtx = runCtx
	i.acquired = acquired
	i.substrate = substrate
	i.passive = passive
	i.closeLentPassive = closeLentPassive
	i.sourceHooks = hooks
	i.startupScan = planned.startupScan
	i.startLateDevices()
	failure.started(i.attempts)
	i.failure.Store(failure)
	return nil
}

// FenceWithdrawal suspends the running owner without a supervisor callback.
func (i *instance) FenceWithdrawal() {
	if i == nil {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.cancel != nil {
		i.acquired.Suspend()
		i.admissionState = ""
	}
}

// Stop cancels the owner and closes a transport it owns.
func (i *instance) Stop(context.Context) semdriver.CloseReport {
	if i == nil {
		return semdriver.CloseReport{Confirmed: false, Err: errors.New("nil instance")}
	}
	i.mu.Lock()
	cancel := i.cancel
	if cancel == nil {
		done := i.stopDone
		i.mu.Unlock()
		if done != nil {
			<-done
			return i.stopReport
		}
		return semdriver.CloseReport{Confirmed: true}
	}
	done := make(chan struct{})
	i.stopDone = done
	substrate := i.substrate
	acquired := i.acquired
	passive := i.passive
	closeLentPassive := i.closeLentPassive
	scanDone := i.scanSignals.Done
	admissionDone := i.admissionDone
	revalidationDone := i.revalidationDone
	addressTableDone := i.addressTableDone
	lateDevices := i.lateDevices
	i.failure.Load().stop()
	withdrawErr := acquired.WithdrawAdmission()
	acquired.StopHostSink()
	i.cancel = nil
	i.passive = nil
	i.mu.Unlock()
	defer close(done)
	cancel()
	acquired.ReleaseStoppedAdmission()
	if admissionDone != nil {
		<-admissionDone
	}
	if revalidationDone != nil {
		<-revalidationDone
	}
	if addressTableDone != nil {
		<-addressTableDone
	}
	if lateDevices != nil {
		<-lateDevices.done
		substrate.Observability.SetAdmittedSourceProvider(nil)
	}
	<-scanDone
	i.scanDelayed.Wait()
	passiveErr := passive.close(acquired)
	if closeLentPassive != nil {
		passiveErr = errors.Join(passiveErr, closeLentPassive())
	}
	acquired.ReleaseCatalogueState()
	err := errors.Join(withdrawErr, passiveErr, closeSubstrate(substrate))
	i.stopReport = semdriver.CloseReport{Confirmed: err == nil, Err: err}
	return i.stopReport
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
	if substrate.Lent {
		return nil
	}
	var storeErr error
	if store := substrate.Observability; store != nil {
		store.SetPassiveStateCallback(nil)
		storeErr = store.Close()
	}
	if substrate.CloseTransport != nil {
		return errors.Join(storeErr, substrate.CloseTransport())
	}
	if substrate.Transport != nil {
		return errors.Join(storeErr, substrate.Transport.Close())
	}
	return storeErr
}
