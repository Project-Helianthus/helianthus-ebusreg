package driver

import (
	"context"
	"expvar"
	"fmt"
	"log"
	"slices"
	"sync"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

const (
	runtimeRevalidationInterval = 15 * time.Minute
	runtimeRevalidationCap      = 32

	runtimeSourcePassiveObserved = "passive_observed"
	runtimeSourceDirectedScan    = "directed_07_04"
	runtimeConfidenceVerified    = "verified"
)

// RuntimeStateHook owns the saved runtime state for one eBUS instance.
// State returns a detached snapshot of its known bus members. Refresh updates
// presence while preserving identity, companion address and confidence.
// Hook methods must return before Stop can join the revalidation worker.
type RuntimeStateHook interface {
	State() []KnownBusMember
	UpsertKnownBusMember(KnownBusMember)
	RefreshKnownBusMemberPresence(addr byte, observedAt time.Time, source string)
	EvictKnownBusMember(addr byte)
	UpdateSelf(RuntimeBusSelf)
}

// KnownBusMember is the runtime record for an address on the bus.
type KnownBusMember struct {
	Addr          byte
	CompanionAddr *byte
	Identity      *KnownBusMemberIdentity
	LastSeenAt    time.Time
	LastSource    string
	Confidence    string
}

// KnownBusMemberIdentity holds the optional identity of a recorded bus member.
type KnownBusMemberIdentity struct {
	Manufacturer string
	DeviceID     string
	SN           string
}

// RuntimeBusSelf records the most recently admitted startup source.
type RuntimeBusSelf struct {
	LastAdmittedSource byte
	LastAdmittedAt     time.Time
	SelectionMethod    StartupSourceMethod
	CompanionTarget    *byte
}

// AttachRuntimeState installs the runtime state hook for automatic startup
// admission before the instance starts.
func (f *Factory) AttachRuntimeState(key semdriver.InstanceKey, hook RuntimeStateHook) error {
	if hook == nil {
		return fmt.Errorf("nil runtime state hook for instance %q", key)
	}
	built, err := f.admissionInstance(key)
	if err != nil {
		return err
	}
	built.mu.Lock()
	defer built.mu.Unlock()
	if built.started {
		return fmt.Errorf("instance %q already started", key)
	}
	if built.runtimeState != nil {
		return fmt.Errorf("instance %q already has a runtime state hook", key)
	}
	built.runtimeState = hook
	return nil
}

func (i *instance) withRuntimeRevalidation(hooks startupSourceHooks) startupSourceHooks {
	if i.runtimeState == nil {
		return hooks
	}
	notify := hooks.admitted
	hooks.admitted = func(source, companion byte, method string) {
		i.startRuntimeRevalidation(source, companion, StartupSourceMethod(method))
		if notify != nil {
			notify(source, companion, method)
		}
	}
	return hooks
}

func (i *instance) startRuntimeRevalidation(source, companion byte, method StartupSourceMethod) {
	i.mu.Lock()
	if i.cancel == nil || i.admissionState != "active" || i.acquired.Source() != source {
		i.mu.Unlock()
		return
	}
	runCtx := i.runCtx
	ctx, cancel := i.acquired.AdmissionContext(runCtx)
	if ctx == nil {
		i.mu.Unlock()
		return
	}
	hook, signals, substrate, timeout := i.runtimeState, i.scanSignals, i.substrate, i.cfg.ScanRequestTimeout
	done := make(chan struct{})
	i.revalidationDone = done
	i.mu.Unlock()

	if ctx.Err() != nil {
		cancel()
		close(done)
		return
	}
	self := RuntimeBusSelf{LastAdmittedSource: source, LastAdmittedAt: time.Now().UTC(), SelectionMethod: method}
	if method == StartupSourceWarmup {
		self.CompanionTarget = &companion
	}
	hook.UpdateSelf(self)

	cycle := runtimeRevalidation{
		hook: hook, registry: substrate.Registry, source: source,
		rotation: newRevalidationRotation(), blocklist: newEvictionBlocklist(),
		runCtx: runCtx,
	}
	if substrate.Bus != nil {
		cycle.bus = &timeoutBus{bus: substrate.Bus, timeout: timeout}
	}
	go func() {
		defer close(done)
		defer cancel()
		if cycle.bus != nil && cycle.registry != nil && waitRevalidationAdmission(ctx, method, signals) {
			cycle.run(ctx, runtimeRevalidationInterval)
		}
	}()
}

func waitRevalidationAdmission(ctx context.Context, method StartupSourceMethod, signals StartupScanSignals) bool {
	if method == StartupSourceWarmup {
		return ctx.Err() == nil
	}
	select {
	case <-ctx.Done():
		return false
	case <-signals.AdmissionFailed:
		return false
	case <-signals.ActiveProbePassed:
		return true
	case <-signals.Done:
		select {
		case <-signals.ActiveProbePassed:
			return true
		default:
			return false
		}
	}
}

type evictionBlocklist map[byte]time.Time

func newEvictionBlocklist() evictionBlocklist {
	return make(evictionBlocklist)
}

func (b evictionBlocklist) markEvicted(addr byte, at time.Time) {
	b[addr] = at
}

func (b evictionBlocklist) clear(addr byte) {
	delete(b, addr)
}

func (b evictionBlocklist) evictionTime(addr byte) (time.Time, bool) {
	at, ok := b[addr]
	return at, ok
}

type revalidationRotation map[byte]struct{}

func newRevalidationRotation() revalidationRotation {
	return make(revalidationRotation)
}

func (r revalidationRotation) shouldSkip(addr byte) bool {
	_, ok := r[addr]
	return ok
}

func (r revalidationRotation) markProbed(addr byte) {
	r[addr] = struct{}{}
}

func (r revalidationRotation) resetIfRoundComplete(addrs []byte) bool {
	if len(addrs) == 0 {
		return false
	}
	for _, addr := range addrs {
		if !r.shouldSkip(addr) {
			return false
		}
	}
	clear(r)
	return true
}

var runtimeRevalidationOutcomes = sync.OnceValue(func() *expvar.Map {
	const name = "ebus_runtime_state_revalidate_total"
	if counter, ok := expvar.Get(name).(*expvar.Map); ok {
		return counter
	}
	return expvar.NewMap(name)
})

type runtimeRevalidation struct {
	hook      RuntimeStateHook
	registry  *registry.DeviceRegistry
	bus       registry.ScanBus
	source    byte
	rotation  revalidationRotation
	blocklist evictionBlocklist
	runCtx    context.Context
}

// AdmissionContext propagates instance cancellation asynchronously. Check the
// run context directly before acting on a snapshot or a probe result.
func (r runtimeRevalidation) admissionEnded(ctx context.Context) bool {
	return r.runCtx != nil && (r.runCtx.Err() != nil || ctx.Err() != nil)
}

func (r runtimeRevalidation) run(ctx context.Context, interval time.Duration) {
	r.revalidateRuntimeStateMembers(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.revalidateRuntimeStateMembers(ctx)
		}
	}
}

func (r runtimeRevalidation) reconcilePresence(ctx context.Context) {
	now := time.Now().UTC()
	r.registry.IterateSnapshots(func(snap registry.DeviceEntrySnapshot) bool {
		for _, addr := range snap.Addresses {
			if ctx.Err() != nil || r.admissionEnded(ctx) {
				return false
			}
			if addr == r.source || addr == 0xFE || addr == 0x00 {
				continue
			}
			if evictedAt, evicted := r.blocklist.evictionTime(addr); evicted {
				slot, observed := r.registry.LookupSlotSnapshot(addr)
				if !observed || !slot.LastObservedAt.After(evictedAt) {
					continue
				}
				r.blocklist.clear(addr)
			}
			r.hook.RefreshKnownBusMemberPresence(addr, now, runtimeSourcePassiveObserved)
		}
		return true
	})
}

func (r runtimeRevalidation) revalidateRuntimeStateMembers(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	r.reconcilePresence(ctx)
	if ctx.Err() != nil {
		return
	}
	members := r.hook.State()
	if ctx.Err() != nil || r.admissionEnded(ctx) {
		return
	}
	addrs := make([]byte, len(members))
	for i, member := range members {
		addrs[i] = member.Addr
	}
	r.rotation.resetIfRoundComplete(addrs)
	eligible := make([]KnownBusMember, 0, len(members))
	for _, member := range members {
		if !r.rotation.shouldSkip(member.Addr) {
			eligible = append(eligible, member)
		}
	}
	slices.SortStableFunc(eligible, func(a, b KnownBusMember) int {
		if bySeen := b.LastSeenAt.Compare(a.LastSeenAt); bySeen != 0 {
			return bySeen
		}
		return int(a.Addr) - int(b.Addr)
	})
	outcomes := r.probeRuntimeMembers(ctx, eligible)
	for idx, outcome := range outcomes {
		if r.admissionEnded(ctx) {
			return
		}
		member := eligible[idx]
		if outcome.responded {
			member.LastSource = runtimeSourceDirectedScan
			member.Confidence = runtimeConfidenceVerified
			r.hook.UpsertKnownBusMember(member)
		} else if slot, observed := r.registry.LookupSlotSnapshot(member.Addr); !observed || !slot.LastObservedAt.After(outcome.completedAt) {
			r.hook.EvictKnownBusMember(member.Addr)
			r.blocklist.markEvicted(member.Addr, outcome.completedAt)
		}
		r.rotation.markProbed(member.Addr)
	}
	if postponed := len(eligible) - len(outcomes); postponed > 0 {
		log.Printf("runtime state revalidation: %d cached members postponed (cap=%d)", postponed, runtimeRevalidationCap)
	}
}

type runtimeMemberProbeOutcome struct {
	responded   bool
	completedAt time.Time
}

func (r runtimeRevalidation) probeRuntimeMembers(ctx context.Context, members []KnownBusMember) []runtimeMemberProbeOutcome {
	limit := min(len(members), runtimeRevalidationCap)
	outcomes := make([]runtimeMemberProbeOutcome, 0, limit)
	for _, member := range members[:limit] {
		if ctx.Err() != nil || r.admissionEnded(ctx) {
			break
		}
		responded, err := r.probeRuntimeMember(ctx, member.Addr)
		completedAt := time.Now().UTC()
		if err != nil {
			log.Printf("runtime state revalidation: directed scan failed: %v", err)
			break
		}
		if !responded && ctx.Err() != nil {
			break
		}
		outcome := "no_reply"
		if responded {
			outcome = "responder"
		}
		runtimeRevalidationOutcomes().Add(outcome, 1)
		outcomes = append(outcomes, runtimeMemberProbeOutcome{responded: responded, completedAt: completedAt})
	}
	return outcomes
}

func (r runtimeRevalidation) probeRuntimeMember(ctx context.Context, target byte) (bool, error) {
	entries, err := registry.ScanDirected(ctx, r.bus, r.registry, r.source, []byte{target})
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if slices.Contains(entry.Addresses(), target) {
			return true, nil
		}
	}
	return false, nil
}
