package driver

import (
	"context"
	"errors"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
)

type passiveLane struct {
	cancel        context.CancelFunc
	detach        func()
	reconstructor *engine.PassiveTransactionReconstructor
	deduplicator  *engine.ActivePassiveDeduplicator
}

func startPassiveLane(ctx context.Context, options owner.Config, substrate owner.Substrate, acquired *owner.Acquisition) (*passiveLane, error) {
	flags := engine.NormalizeObserveFirstFeatureFlags(options.ObserveFirstEnabled, options.PassiveStateDirectApply, options.PassiveConfigDirectApply, options.ExternalWritePolicy)
	laneEnabled := options.PassiveStateDirectApply || options.PassiveConfigDirectApply ||
		flags.ExternalWritePolicy() != engine.ObserveFirstExternalWritePolicyRecordOnly
	if !options.BroadcastListen || !options.ObserveFirstEnabled || !laneEnabled || (substrate.Lent && substrate.PassiveTransport == nil) {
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
	lane.reconstructor, err = engine.StartPassiveTransactionReconstructor(laneCtx, cfg)
	if err == nil {
		lane.reconstructor.SetLocalAddressSnapshotter(deduplicator)
		err = deduplicator.AttachReconstructor(laneCtx, lane.reconstructor)
	}
	if err == nil {
		err = acquired.AttachPassiveShadowProducer(laneCtx, deduplicator)
	}
	if err != nil {
		_ = lane.close(acquired)
		return nil, err
	}
	return lane, nil
}

func (lane *passiveLane) close(acquired *owner.Acquisition) error {
	if lane == nil {
		return nil
	}
	if lane.detach != nil {
		lane.detach()
	}
	lane.cancel()
	acquired.WaitPassiveShadowProducer()
	reconstructionErr := lane.reconstructor.Close()
	deduplicationErr := lane.deduplicator.Close()
	return errors.Join(reconstructionErr, deduplicationErr)
}
