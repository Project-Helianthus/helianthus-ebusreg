package driver

import (
	"context"
	"fmt"

	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// AttachLentStartupScanBarrier registers the host's scan release signal before Start.
// The lent instance waits for both this signal and its local startup barrier before polling.
func (f *Factory) AttachLentStartupScanBarrier(key string, release <-chan struct{}) error {
	built, err := f.admissionInstance(semdriver.InstanceKey(key))
	if err != nil {
		return err
	}
	built.mu.Lock()
	defer built.mu.Unlock()
	if built.started {
		return fmt.Errorf("instance %q already started", key)
	}
	built.lentStartupScan = release
	return nil
}

func (i *instance) startupScanBarrier(ctx context.Context, lent bool, localReady <-chan struct{}) <-chan struct{} {
	if !lent && i.scanSignals.SemanticBootstrapReady != nil {
		return i.ownedPollingBarrier(ctx, localReady)
	}
	hostRelease := i.lentStartupScan
	if !lent || hostRelease == nil {
		return localReady
	}
	ready := make(chan struct{})
	i.scanDelayed.Add(1)
	go func() {
		defer i.scanDelayed.Done()
		select {
		case <-ctx.Done():
			return
		case <-localReady:
		}
		select {
		case <-ctx.Done():
			return
		case <-hostRelease:
		}
		if ctx.Err() == nil {
			close(ready)
		}
	}()
	return ready
}
