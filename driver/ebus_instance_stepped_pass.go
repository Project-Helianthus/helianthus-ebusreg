package driver

import (
	"context"
	"errors"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
)

type steppedPassObserver = interface {
	ObservePublication(kind string, payload any)
	output.SemanticCachePersister
}

type steppedPass struct {
	enabled  bool
	now      func() time.Time
	pause    func(context.Context, time.Duration) bool
	observer steppedPassObserver
}

func (i *instance) SetSteppedPassObserver(observer steppedPassObserver) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.stepped.observer = observer
}

// HoldPolling selects one-at-a-time refreshes before Start.
func (i *instance) HoldPolling() {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.stepped.enabled = true
}

// SetPollTiming supplies the clock and pause for a stepped pass before Start.
func (i *instance) SetPollTiming(now func() time.Time, pause func(context.Context, time.Duration) bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.stepped.now = now
	i.stepped.pause = pause
}

// HydrateFromCache seeds the running stepped acquisition before its first refresh.
func (i *instance) HydrateFromCache(hydration owner.VaillantCacheHydration) error {
	acquired, _, err := i.steppedAcquisition()
	if err != nil {
		return err
	}
	acquired.HydrateFromCache(hydration)
	return nil
}

// RunRefreshStep runs one named refresh with cancellation from the caller or Stop.
func (i *instance) RunRefreshStep(ctx context.Context, name string) error {
	acquired, runCtx, err := i.steppedAcquisition()
	if err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	stepCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(runCtx, cancel)
	defer stop()
	if err := runCtx.Err(); err != nil {
		return err
	}
	return acquired.RunRefreshStep(stepCtx, name)
}

func (i *instance) steppedAcquisition() (*owner.Acquisition, context.Context, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if !i.stepped.enabled || i.cancel == nil {
		return nil, nil, errors.New("stepped acquisition is not running")
	}
	return i.acquired, i.runCtx, nil
}
