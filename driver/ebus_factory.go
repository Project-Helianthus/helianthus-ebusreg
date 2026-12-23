// Package driver is the public constructor of the eBUS driver.
package driver

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/adaptermux"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
)

// Kind is the driver kind of every instance this factory plans.
const Kind semdriver.DriverKind = "ebusreg"

const (
	transportProvider     = "helianthus-ebusgo"
	transportAccessDomain = "ebus"
)

// Factory is the SemReg constructor of the eBUS driver.
type Factory struct {
	mu               sync.Mutex
	planned          map[semdriver.InstanceKey]instanceConfig
	instances        map[semdriver.InstanceKey]*instance
	open             openFunc
	hostSinks        map[semdriver.InstanceKey]hostSinkRegistration
	attemptObservers map[semdriver.InstanceKey]*attemptObserverRegistration
	sourceHooks      map[semdriver.InstanceKey]startupSourceHooks
	startingKeys     map[semdriver.InstanceKey]int
	startOptions     map[semdriver.InstanceKey]instanceStartOptions
	adapterCarries   map[semdriver.InstanceKey]*adaptermux.Carry
	adapterSyn       map[semdriver.InstanceKey]*adapterSynCarry
	retiredRollout   map[semdriver.InstanceKey]BusRolloutCounters
	ownedTransport   bool
	startupClock     func() time.Time
	teardownFixture  ownedTeardownFixture
}

type openFunc func(context.Context, owner.Config) (owner.Substrate, error)

var _ semdriver.Factory = (*Factory)(nil)

// NewFactory returns an eBUS factory that opens the configured transport at Start.
func NewFactory() *Factory {
	factory := NewFactoryWithTransport(openOwnedSubstrate)
	factory.ownedTransport = true
	return factory
}

// NewFactoryWithTransport constructs an eBUS factory with the supplied transport connector.
func NewFactoryWithTransport(open func(context.Context, owner.Config) (owner.Substrate, error)) *Factory {
	return &Factory{
		planned:          make(map[semdriver.InstanceKey]instanceConfig),
		instances:        make(map[semdriver.InstanceKey]*instance),
		hostSinks:        make(map[semdriver.InstanceKey]hostSinkRegistration),
		attemptObservers: make(map[semdriver.InstanceKey]*attemptObserverRegistration),
		sourceHooks:      make(map[semdriver.InstanceKey]startupSourceHooks),
		startingKeys:     make(map[semdriver.InstanceKey]int),
		startOptions:     make(map[semdriver.InstanceKey]instanceStartOptions),
		adapterCarries:   make(map[semdriver.InstanceKey]*adaptermux.Carry),
		adapterSyn:       make(map[semdriver.InstanceKey]*adapterSynCarry),
		retiredRollout:   make(map[semdriver.InstanceKey]BusRolloutCounters),
		open:             open,
	}
}

// Descriptor returns the families the factory declares.
func (f *Factory) Descriptor() semdriver.Descriptor {
	return semdriver.Descriptor{Kinds: []semdriver.DriverKind{Kind}}
}

// Plan plans one enabled instance. It dials nothing and does not read SecretRef.
func (f *Factory) Plan(cfg semdriver.Config) ([]semdriver.InstancePlan, error) {
	if f == nil {
		return nil, errors.New("nil factory")
	}
	if err := semdriver.InstanceKey(cfg.Instance).Validate(); err != nil {
		return nil, err
	}
	if !cfg.Enabled {
		return nil, nil
	}
	decoded, err := decodeOwnerConfig(cfg.Transport, cfg.Options)
	if err != nil {
		return nil, err
	}
	plan := semdriver.InstancePlan{
		Driver:   Kind,
		Instance: semdriver.InstanceKey(cfg.Instance),
		RetryPolicy: semdriver.RetryPolicy{
			Budget:       5,
			InitialDelay: time.Second,
			MaxDelay:     30 * time.Second,
			JitterRatio:  0.2,
			Persistent: semdriver.PersistentRetry{
				Enabled:      true,
				InitialDelay: time.Second,
				MaxDelay:     5 * time.Minute,
			},
		},
		Transports: []semdriver.TransportClaim{{
			Provider:     transportProvider,
			ConfigKey:    cfg.Instance,
			AccessDomain: transportAccessDomain,
			Share:        semdriver.ShareSerialized,
		}},
	}
	if err := plan.Validate(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.planned[plan.Instance] = decoded
	if f.adapterCarries[plan.Instance] == nil {
		f.adapterCarries[plan.Instance] = &adaptermux.Carry{}
		f.adapterSyn[plan.Instance] = &adapterSynCarry{}
	}
	f.mu.Unlock()
	return []semdriver.InstancePlan{plan}, nil
}

// Construct builds one planned instance. It opens nothing.
func (f *Factory) Construct(ctx context.Context, plan semdriver.InstancePlan) (semdriver.Instance, error) {
	if f == nil {
		return nil, errors.New("nil factory")
	}
	if err := plan.Validate(); err != nil {
		return nil, err
	}
	if plan.Driver != Kind {
		return nil, fmt.Errorf("plan is for driver %q, not %q", plan.Driver, Kind)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	key := plan.Instance
	for {
		f.mu.Lock()
		if previous := f.instances[key]; previous != nil && previous.run != nil {
			ready, err := previous.run.canReplace()
			if err != nil {
				f.mu.Unlock()
				return nil, fmt.Errorf("instance %q: %w", key, err)
			}
			if !ready {
				joined := previous.run.joined
				f.mu.Unlock()
				if err := waitForStop(ctx, joined); err != nil {
					return nil, err
				}
				continue
			}
		}
		built, err := f.constructLocked(key)
		f.mu.Unlock()
		return built, err
	}
}

func (f *Factory) constructLocked(key semdriver.InstanceKey) (semdriver.Instance, error) {
	cfg, ok := f.planned[key]
	if !ok {
		return nil, fmt.Errorf("instance %q was not planned by this factory", key)
	}
	options := f.startOptions[key]
	built := &instance{
		key: key, cfg: cfg.Config, startupSource: cfg.startupSource,
		open: f.open, factory: f, attempts: f.attemptObserverFor(key),
		awaitAdmission: options.awaitAdmission,
		stepped:        steppedPass{enabled: options.holdPolling},
		adapterCarry:   f.adapterCarries[key],
		adapterSyn:     f.adapterSyn[key],
	}
	f.instances[key] = built
	return built, nil
}
