package driver

import (
	"context"
	"fmt"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner/b503session"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type ownedBootstrap struct {
	ctx                                     context.Context
	ready, refused, stopping, lost, busDone <-chan struct{}
	units                                   *startupUnits
}

func (i *instance) ownedBootstrapFor(ctx context.Context) ownedBootstrap {
	bootstrap := ownedBootstrap{
		ctx: ctx, ready: i.scanSignals.SemanticBootstrapReady,
		stopping: i.run.stopping, lost: terminalFailureFromContext(ctx).done,
		busDone: i.busDone, units: &i.startupUnits,
	}
	if i.startupSource.override != nil {
		bootstrap.refused = i.scanSignals.AdmissionFailed
	}
	return bootstrap
}

func (b ownedBootstrap) available() bool {
	select {
	case <-b.ready:
	default:
		return false
	}
	b.units.mu.Lock()
	_, failed := b.units.failed[startupScanUnit]
	b.units.mu.Unlock()
	select {
	case <-b.refused:
		return false
	case <-b.ctx.Done():
		return false
	case <-b.stopping:
		return false
	case <-b.lost:
		return false
	case <-b.busDone:
		return false
	default:
		return !failed
	}
}

// transportEnded reports a real end of the owned transport (loss, bus end or
// shutdown), which is distinct from a bootstrap that is merely still pending.
func (b ownedBootstrap) transportEnded() bool {
	for _, done := range []<-chan struct{}{b.ctx.Done(), b.stopping, b.lost, b.busDone} {
		select {
		case <-done:
			return true
		default:
		}
	}
	return false
}

func (i *instance) ownedPollingBarrier(ctx context.Context, localReady <-chan struct{}) <-chan struct{} {
	bootstrap := i.ownedBootstrapFor(ctx)
	ready := make(chan struct{})
	i.scanDelayed.Add(1)
	go func() {
		defer i.scanDelayed.Done()
		for _, signal := range []<-chan struct{}{localReady, bootstrap.ready} {
			select {
			case <-ctx.Done():
				return
			case <-bootstrap.stopping:
				return
			case <-bootstrap.lost:
				return
			case <-bootstrap.busDone:
				return
			case <-signal:
			}
		}
		if bootstrap.available() {
			close(ready)
		}
	}()
	return ready
}

func (f *Factory) historyAcquisition(key string, ctx context.Context) (*owner.Acquisition, context.Context, error) {
	built, err := f.admissionInstance(semdriver.InstanceKey(key))
	if err != nil {
		return nil, ctx, err
	}
	built.mu.Lock()
	defer built.mu.Unlock()
	if built.cancel == nil {
		return nil, ctx, fmt.Errorf("instance %q is not running", key)
	}
	bootstrap := built.ownedBootstrapFor(built.runCtx)
	if !built.substrate.Lent && !bootstrap.available() {
		if ctx == nil {
			ctx = context.Background()
		}
		cause := owner.ErrB503SourcePending
		if bootstrap.transportEnded() {
			cause = b503session.ErrTransportDown
		}
		blocked, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
		cancel(cause)
		ctx = blocked
	}
	return built.acquired, ctx, nil
}
