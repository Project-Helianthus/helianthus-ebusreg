package driver

import (
	"context"
	"errors"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
)

type steppedPass struct {
	enabled bool
	now     func() time.Time
	pause   func(context.Context, time.Duration) bool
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
	acquired, err := i.steppedAcquisition()
	if err != nil {
		return err
	}
	acquired.HydrateFromCache(hydration)
	return nil
}

// RunRefreshStep runs one named refresh on the stepped acquisition and waits for it to finish.
func (i *instance) RunRefreshStep(ctx context.Context, name string) error {
	acquired, err := i.steppedAcquisition()
	if err != nil {
		return err
	}
	return acquired.RunRefreshStep(ctx, name)
}

func (i *instance) steppedAcquisition() (*owner.Acquisition, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if !i.stepped.enabled || i.cancel == nil {
		return nil, errors.New("stepped acquisition is not running")
	}
	return i.acquired, nil
}
