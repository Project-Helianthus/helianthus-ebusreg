package driver

import (
	"context"
	"errors"
	"sync"

	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
)

var _ semdriver.Instance = (*instance)(nil)

type instance struct {
	key     semdriver.InstanceKey
	cfg     owner.Config
	open    openFunc
	factory *Factory

	mu             sync.Mutex
	started        bool
	awaitAdmission bool
	holdPolling    bool
	stepped        steppedPass
	cancel         context.CancelFunc
	runCtx         context.Context
	acquired       *owner.Acquisition
	substrate      owner.Substrate
}

// Start opens the instance transport and starts its owner. It dials nothing itself.
func (i *instance) Start(ctx context.Context, session semdriver.Session) error {
	if i == nil {
		return errors.New("nil instance")
	}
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
	substrate, err := open(ctx, cfg)
	if err != nil {
		return err
	}
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	runCtx = owner.ContextWithInstallationSession(runCtx, session)
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.started {
		cancel()
		_ = closeSubstrate(substrate)
		return errors.New("instance already started")
	}
	if i.stepped.enabled {
		cfg.SteppedPassObserver = i.stepped.observer
	}
	cfg.HostSink = i.factory.startHostSink(i.key)
	acquired := owner.NewAcquisition(cfg, substrate)
	if hold {
		acquired.HoldStartup()
	}
	if err := registerFactoryIndex(registry, i.key, acquired); err != nil {
		cancel()
		_ = closeSubstrate(substrate)
		return err
	}
	if i.awaitAdmission {
		acquired.SuspendForAdmission(runCtx)
	}
	if i.stepped.enabled {
		acquired.PrepareSteppedPass(runCtx, i.stepped.now, i.stepped.pause)
	} else {
		acquired.Begin(runCtx)
	}
	i.started = true
	i.cancel = cancel
	i.runCtx = runCtx
	i.acquired = acquired
	i.substrate = substrate
	return nil
}

// FenceWithdrawal suspends the running owner without a supervisor callback.
func (i *instance) FenceWithdrawal() {
	if i == nil {
		return
	}
	i.mu.Lock()
	acquired := i.acquired
	i.mu.Unlock()
	if acquired != nil {
		acquired.Suspend()
	}
}

// Stop cancels the owner and closes a transport it owns.
func (i *instance) Stop(context.Context) semdriver.CloseReport {
	if i == nil {
		return semdriver.CloseReport{Confirmed: false, Err: errors.New("nil instance")}
	}
	i.mu.Lock()
	cancel := i.cancel
	substrate := i.substrate
	acquired := i.acquired
	acquired.StopHostSink()
	i.cancel = nil
	i.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if acquired != nil {
		acquired.ReleaseCatalogueState()
	}
	if err := closeSubstrate(substrate); err != nil {
		return semdriver.CloseReport{Err: err}
	}
	return semdriver.CloseReport{Confirmed: true}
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
	if !substrate.Lent && substrate.Transport != nil {
		return substrate.Transport.Close()
	}
	return nil
}
