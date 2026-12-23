package driver

import (
	"context"
	"errors"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
)

type passiveLane struct {
	cancel        context.CancelFunc
	cancelShadow  context.CancelFunc
	detach        func()
	reconstructor *engine.PassiveTransactionReconstructor
	deduplicator  *engine.ActivePassiveDeduplicator
	// listenWarmup shortens the source selection listening window for a test; zero keeps the product window.
	listenWarmup time.Duration
}

func startPassiveLane(ctx context.Context, options owner.Config, substrate owner.Substrate, acquired *owner.Acquisition, recoveryHysteresis time.Duration) (*passiveLane, error) {
	flags := engine.NormalizeObserveFirstFeatureFlags(options.ObserveFirstEnabled, options.PassiveStateDirectApply, options.PassiveConfigDirectApply, options.ExternalWritePolicy)
	laneEnabled := options.PassiveStateDirectApply || options.PassiveConfigDirectApply ||
		flags.ExternalWritePolicy() != engine.ObserveFirstExternalWritePolicyRecordOnly
	if !options.BroadcastListen || !options.ObserveFirstEnabled || !laneEnabled {
		return nil, nil
	}

	cfg := engine.DefaultConfig()
	cfg.TransportConfig = options.TransportConfig
	cfg.PassiveTransport = substrate.PassiveTransport
	cfg.ObserveFirstEnabled = options.ObserveFirstEnabled
	cfg.PassiveStateDirectApply = options.PassiveStateDirectApply
	cfg.PassiveConfigDirectApply = options.PassiveConfigDirectApply
	cfg.ExternalWritePolicy = options.ExternalWritePolicy
	cfg.Collaborator = owner.EngineCollaborator{}
	if recoveryHysteresis > 0 {
		cfg.PassiveDedupRecoveryHysteresis = recoveryHysteresis
	}
	if !engine.PassiveTransportSupported(cfg) {
		return nil, nil
	}
	if substrate.AttachActiveObserver == nil {
		return nil, errors.New("passive lane requires an active bus observer attachment")
	}

	deduplicator, err := engine.NewActivePassiveDeduplicator(cfg)
	if err != nil {
		return nil, err
	}
	laneCtx, cancel := context.WithCancel(ctx)
	lane := &passiveLane{cancel: cancel, deduplicator: deduplicator}
	deduplicator.SetWatchObserver(acquired.WatchObserver())
	lane.detach = substrate.AttachActiveObserver(deduplicator)
	if lane.detach == nil {
		_ = lane.close(acquired)
		return nil, errors.New("passive lane requires an active bus observer detach function")
	}
	lane.reconstructor, err = engine.StartPassiveTransactionReconstructorWithTransport(laneCtx, cfg, passiveFailureWrapper(laneCtx))
	if err == nil {
		lane.reconstructor.SetLocalAddressSnapshotter(deduplicator)
		err = deduplicator.AttachReconstructor(laneCtx, lane.reconstructor)
	}
	if err == nil {
		shadowCtx, cancelShadow := context.WithCancel(context.WithoutCancel(laneCtx))
		lane.cancelShadow = cancelShadow
		err = acquired.AttachPassiveShadowProducer(shadowCtx, deduplicator)
	}
	if err != nil {
		_ = lane.close(acquired)
		return nil, err
	}
	return lane, nil
}

func startReportingSourceLane(ctx context.Context, cfg owner.Config, substrate owner.Substrate) (*passiveLane, error) {
	if wrap := passiveFailureWrapper(ctx); wrap != nil {
		substrate.PassiveTransport = wrap(substrate.PassiveTransport)
	}
	return startStartupSourceLane(ctx, cfg, substrate)
}

func (lane *passiveLane) close(acquired *owner.Acquisition) error {
	if lane == nil {
		return nil
	}
	if lane.detach != nil {
		lane.detach()
	}
	lane.cancel()
	deduplicationErr := lane.deduplicator.Close()
	if lane.cancelShadow != nil {
		lane.cancelShadow()
	}
	acquired.WaitPassiveShadowProducer()
	reconstructionErr := lane.reconstructor.Close()
	return errors.Join(reconstructionErr, deduplicationErr)
}
