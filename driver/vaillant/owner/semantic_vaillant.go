package owner

import (
	"context"
	"sync"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/input"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/productids"
)

const (
	semanticStartupProbeTimeout        = 900 * time.Millisecond
	semanticStartupSlotFastMaxInstance = byte(0x02)
	semanticStartupSlotFullMaxInstance = byte(0x0A)
	semanticStartupCriticalDHWAttempts = 3
	semanticIdentityRecoveryTimeout    = 35 * time.Second
	semanticCircuitFullScanInterval    = 30 * time.Minute
	semanticCircuitPartialScanInterval = 5 * time.Minute
)

var (
	semanticStartupPrimingBudget     = 35 * time.Second
	semanticStartupPrimingRetryDelay = 500 * time.Millisecond
)

var (
	semanticReadBreakerTransitionsTotal  = metricMap("semantic_read_breaker_transitions_total")
	semanticReadBreakerSuppressedTotal   = metricMap("semantic_read_breaker_suppressed_total")
	semanticZonePresenceTransitionsTotal = metricMap("semantic_zone_presence_transitions_total")
	semanticZoneCount                    = metricInt("semantic_zone_count")
	semanticDHWStaleExpiryTotal          = metricInt("semantic_dhw_stale_expiry_total")
	semanticDHWUpdatesTotal              = metricInt("semantic_dhw_updates_total")
	semanticRegulatorState               = metricString("semantic_regulator_state")
	semanticRegulatorTransitionsTotal    = metricMap("semantic_regulator_transitions_total")
	// semanticB524WidthMismatchTotal counts B524 replies whose value width
	// does not match the fixed-width reader, keyed by reader kind.
	semanticB524WidthMismatchTotal = metricMap("semantic_b524_width_mismatch_total")

	passiveShadowSubscriberPriority  = engine.DedupSubscriberCritical
	passiveShadowSubscriberBuffer    = 256
	passiveShadowRetryDelay          = 100 * time.Millisecond
	defaultFunctionModuleEvidenceTTL = 30 * time.Minute
)

// sourceAndCompanion returns the initiator and companion currently selected
// for the poller under its state lock.
func (p *vaillantSemanticPoller) sourceAndCompanion() (byte, byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.source, p.companion
}

// SetSourceAndCompanion rebinds the poller to the initiator and companion
// admitted by the current generation, so a successor that selects different
// addresses is not served with the first generation's cached ones.
func (p *vaillantSemanticPoller) SetSourceAndCompanion(source, companion byte) {
	if p == nil {
		return
	}
	p.setSourceAndCompanion(source, companion, nil)
}

func (p *vaillantSemanticPoller) setSourceAndCompanion(source, companion byte, admission *admissionDispatch) {
	p.mu.Lock()
	if p.source != source {
		clear(p.dhwThermal.samples)
		clear(p.dhwThermal.sources)
		p.controllerThermal = controllerThermalState{}
		p.thermalPrograms = thermalProgramState{}
		clear(p.controllerWriteWitnesses)
		clear(p.thermalBindingWitnesses)
	}
	p.source, p.companion = source, companion
	p.sourceAdmission = admission
	p.boilerFault = boilerFaultSample{}
	p.mu.Unlock()
}

// vaillantSemanticPoller is the acquisition owner of the Vaillant semantic
// planes: it reads, refreshes, discovers and writes over the bus, keeps the
// native snapshots and the native qualification state, and hands native
// views to its publication owner through vaillantSemanticPublisher. It
// imports neither the GraphQL, the MCP nor the Portal package; a test pins
// that boundary.
//
// Locks and the state each guards:
//   - pollMu serializes acquisition passes: every task of the poll
//     schedule and every direct acquisition caller hold it for the whole
//     pass, and a source rebind holds it so that a pass in flight never
//     continues with the successor's source. It guards no field by itself;
//     it orders the passes that change the snapshots.
//   - readMu serializes the semantic bus exchanges that take it: the B509
//     and B524 reads, the B524 register probe, the B509 write and the B555
//     reads and writes. It is held only around building and sending one
//     frame with its timeout context, never across a retry pause, a
//     snapshot change or a publication.
//   - mu guards the native snapshot and qualification state: every field
//     declared from mu down to solarCylinders, the installation session and
//     context, the thermal publisher, and the source, companion and admission. It
//     is held for short copies and updates; the views for the publication
//     owner are built under it and handed over after it is released.
//   - b524WidthMismatchMu guards b524WidthMismatchLoggedAt only.
//
// pollMu is the outermost of these locks. The publication owner's
// boilerPublishMu, reached through boilerPublishLock, is taken before mu.
type vaillantSemanticPoller struct {
	registerSweep        registerSweepState
	idleWork             func(context.Context, IdleWork)
	registerNativeDevice func(NativeDevice) error
	busDeviceMu          sync.Mutex
	busDeviceNames       []busDeviceName

	scheduler *engine.SemanticReadScheduler
	tasks     *semanticTaskScheduler

	reg    *registry.DeviceRegistry
	bus    *protocol.Bus
	shadow *engine.ShadowCache

	// publication is the publication owner, reached only through native
	// values; nil for a registry-only poller, which then publishes nothing.
	publication vaillantSemanticPublisher

	transportConfig engine.TransportConfig
	watchObserver   engine.WatchObserver
	watchEfficiency engine.WatchEfficiencyObserver

	source                    byte
	companion                 byte
	sourceAdmission           *admissionDispatch
	requestTimeout            time.Duration
	discoveryInterval         time.Duration
	configInterval            time.Duration
	stateInterval             time.Duration
	energyInterval            time.Duration
	scheduleInterval          time.Duration
	boilerFastInterval        time.Duration
	boilerMediumInterval      time.Duration
	boilerSlowInterval        time.Duration
	zoneMissThreshold         int
	zoneHitThreshold          int
	dhwStaleTTL               time.Duration
	deviceSlotRediscoveryTTL  time.Duration
	functionModuleEvidenceTTL time.Duration
	circuitFullScanInterval   time.Duration

	// pollMu serializes acquisition passes and source rebinds.
	pollMu sync.Mutex
	// readMu serializes one semantic bus exchange at a time.
	readMu sync.Mutex

	// identityProbedAddresses tracks per-address probe attempts for
	// EnqueueAddressIdentityProbe (P5). Each address is probed at
	// most once per gateway lifetime; failures are not retried.
	identityProbedAddresses sync.Map // map[byte]struct{}

	catalog    productids.Catalog
	catalogErr error

	// mu guards the native snapshot and qualification state below, down to
	// solarCylinders, the installation session, context and thermal publisher
	// after the startup barrier, and source and companion above.
	mu                                    sync.Mutex
	dhwThermal                            dhwThermalState
	controllerThermal                     controllerThermalState
	refrigerantThermal                    refrigerantThermalState
	thermalPrograms                       thermalProgramState
	controllerWriteWitnesses              map[input.B524Selector]controllerWriteWitness
	thermalBindingWitnesses               map[thermalBindingPosition]registry.QualifiedIdentityWitness
	controller                            byte
	boilerAddress                         byte
	boilerThermal                         *boilerThermalPublisher
	boilerCeilings                        map[uint16]boilerCeilingSample
	boilerCeilingClock                    time.Time
	regulatorCapability                   productids.ControllerCapability
	regAbsenceState                       regulatorAbsenceState
	discoveryFallbackSuspended            bool
	controllerEverDiscovered              bool
	regAbsenceSince                       time.Time
	registryDeviceCount                   int
	regulatorRecheckInterval              time.Duration
	regulatorAbsenceGrace                 time.Duration
	zones                                 map[byte]*vaillantZoneSnapshot
	presence                              map[byte]*zonePresenceRecord
	dhw                                   *vaillantDhwSnapshot
	dhwLastUpdateAt                       time.Time
	boiler                                *vaillantBoilerSnapshot
	boilerFlowCached                      bool
	boilerFlowObservedAt                  time.Time
	boilerMeasuredFlow                    *boilerFlowSample
	boilerMeasuredFlowClock               time.Time
	currentErrorFault                     string
	boilerFault                           boilerFaultSample
	boilerFaultClock                      time.Time
	system                                *vaillantSystemSnapshot
	circuits                              map[byte]*vaillantCircuitSnapshot
	lastCircuitFullScanAt                 time.Time
	lastCircuitFullScanComplete           bool
	radioDevices                          map[radioDeviceKey]*vaillantRadioDeviceSnapshot
	deviceSlotCache                       map[deviceSlotKey]bool // OP=0x06 slots retained for steady-state detail refresh
	deviceSlotDiscoveryDone               bool
	deviceSlotDiscoveryAt                 time.Time
	startupSemanticPrimed                 bool
	startupRadioDevicesProbed             bool
	functionModuleMode                    vaillantFunctionModuleMode
	functionModuleInterpretation          vaillantFunctionModuleInterpretation
	functionModuleEvidenceRevision        uint64
	functionModuleEvidenceGeneration      uint64
	functionModuleIdentityScanComplete    bool
	functionModuleIdentityIncoherent      bool
	functionModuleConfigurationFailed     bool
	functionModuleRegistryEvidenceIgnored bool
	functionModuleIdentityObservedAt      time.Time
	solar                                 *vaillantSolarSnapshot
	solarCylinders                        map[byte]*vaillantCylinderSnapshot

	adapterInfo    *vaillantAdapterInfoState
	startupBarrier <-chan struct{}

	installationSession semdriver.Session
	installationCtx     context.Context
	thermalGraph        thermalGraphPublisher

	refreshFromEbusdGrabFn                  func(context.Context) (map[byte]bool, bool)
	b524ProbeFn                             func(ctx context.Context, target, opcode, group, instance byte, addr uint16) bool
	sendFrameFn                             func(ctx context.Context, frame protocol.Frame) (*protocol.Frame, error)
	routerPlanesRefreshFn                   func()
	withFunctionModuleObservationGeneration func(func(uint64)) bool
	nowFn                                   func() time.Time
	// pauseFn replaces the waits between and after semantic read attempts;
	// nil waits on the wall clock. Offline scenarios keep pauses on a
	// simulated clock.
	pauseFn func(context.Context, time.Duration) bool
	// startupPrimingBudget shortens the startup priming retries for an
	// offline scenario; zero keeps semanticStartupPrimingBudget.
	startupPrimingBudget time.Duration

	// b524WidthMismatchLoggedAt holds, per logged selector, when the last
	// width mismatch line was written.
	b524WidthMismatchMu       sync.Mutex
	b524WidthMismatchLoggedAt map[b524WidthMismatchSelector]time.Time
}

func (p *vaillantSemanticPoller) Start(ctx context.Context) {
	if p != nil {
		p.setInstallationContext(ctx)
	}
	p.pollSchedule().Start(ctx)
}

func (p *vaillantSemanticPoller) setInstallationContext(ctx context.Context) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.installationSession = InstallationSessionFromContext(ctx)
	p.installationCtx = ctx
}

func (p *vaillantSemanticPoller) enqueueTask(key semanticTaskKey, priority semanticTaskPriority, fn func(context.Context)) {
	p.pollSchedule().enqueueTask(key, priority, fn)
}

func (p *vaillantSemanticPoller) withPollLock(ctx context.Context, fn func(context.Context)) {
	p.pollSchedule().withPollLock(ctx, fn)
}

// pause waits d, or until ctx ends, and reports whether the full pause
// elapsed.
func (p *vaillantSemanticPoller) pause(ctx context.Context, d time.Duration) bool {
	if p != nil && p.pauseFn != nil {
		return p.pauseFn(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (p *vaillantSemanticPoller) now() time.Time {
	if p == nil || p.nowFn == nil {
		return time.Now()
	}
	return p.nowFn()
}
