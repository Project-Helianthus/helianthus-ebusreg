package driver

import (
	"context"
	"fmt"

	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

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

func (i *instance) startupScanBarrier(ctx context.Context, lent bool) <-chan struct{} {
	bootstrap, hostRelease := i.scanSignals.SemanticBootstrapReady, i.lentStartupScan
	if !lent || hostRelease == nil {
		return bootstrap
	}
	ready := make(chan struct{})
	i.scanDelayed.Add(1)
	go func() {
		defer i.scanDelayed.Done()
		select {
		case <-ctx.Done():
			return
		case <-bootstrap:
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
