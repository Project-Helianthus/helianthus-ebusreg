package driver

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// Startup selection provenance values reported by StartupSelectionObserver.
const (
	// StartupSelectionAutomaticWarmup means the passive warmup selector chose the source.
	StartupSelectionAutomaticWarmup = "automatic_warmup"
	// StartupSelectionDegraded means a selector ran and produced no source.
	StartupSelectionDegraded = "degraded_selection"
	// StartupSelectionDefaultPolicy means the default policy chose the source without warmup.
	StartupSelectionDefaultPolicy = "default_policy"
	// StartupSelectionConfiguredSource means the configured source was adopted without a selector.
	StartupSelectionConfiguredSource = "configured_source"
	// StartupSelectionExplicitValidation means an explicit source was configured with validation requested.
	StartupSelectionExplicitValidation = "explicit_validation"
	// StartupSelectionExplicitSource means an explicit source was configured without validation.
	StartupSelectionExplicitSource = "explicit_source"
	// StartupSelectionStaticFallback means the transport does not support source selection.
	StartupSelectionStaticFallback = "static_fallback"
	// StartupSelectionNoCandidate means no selector ran and no source was configured.
	StartupSelectionNoCandidate = "no_candidate"
)

// Startup selector outcome values reported by StartupSelectionObserver.
const (
	// StartupSelectorSelected means a selector ran and produced a source.
	StartupSelectorSelected = "selected"
	// StartupSelectorUnavailable means a selector ran and produced no source.
	StartupSelectorUnavailable = "unavailable"
	// StartupSelectorCancelled means the start context ended while a selector ran.
	StartupSelectorCancelled = "cancelled"
	// StartupSelectorNotRun means no selector ran for this startup.
	StartupSelectorNotRun = "not_run"
)

// Advisory explicit-source conflict values reported by StartupSelectionObserver.
const (
	// StartupConflictNotRequested means explicit validation was not in effect.
	StartupConflictNotRequested = "not_requested"
	// StartupConflictAgreement means the selector's preferred source equals the explicit source.
	StartupConflictAgreement = "agreement"
	// StartupConflictDiffers means the selector preferred a different source than the explicit one.
	StartupConflictDiffers = "differs"
	// StartupConflictUnavailable means validation was requested but the selector produced no source.
	StartupConflictUnavailable = "unavailable"
)

// StartupSelectionObserver receives the driver's own observations of the source selection
// that Start performs. Every method uses standard-library types only.
//
// Attempt counts the key's startup selections from one. A selection that Start skips, because the
// host took over admission, is not an attempt, and neither is SelectStartupSource.
//
// WarmupStarted is called once for each actual passive warmup, immediately before the selector runs,
// including a warmup that later fails. It is not called when no warmup runs.
//
// SelectionFinished is called once for each attempt that reaches a decision, after the selector has
// returned. Provenance, outcome and conflict take the StartupSelection*, StartupSelector* and
// StartupConflict* values. Elapsed and finishedAt cover the selector run alone, so construction,
// probing and admission delay are not included. Without a selector run elapsed is zero.
// ProbeTargets is the count of the effective probe targets of the selection decision, after the
// structural targets of a configured direct source without a list are added. It is not a count of
// targets scanned: discovery can be disabled while the decision still names targets.
//
// Calls are serialized per key and made from Start while the instance is locked. An implementation
// must return promptly and must not call the factory or the instance, including SelectStartupSource,
// Stop and Attach methods, and must not block teardown. Nothing is delivered after Start returns.
//
// A delivered observation is final. If the caller's start context ends while SelectionFinished runs,
// Start returns that context's error before registering or admitting anything, and the observation
// already delivered is neither repeated nor revised. A cancellation after Start returned does not
// affect the started instance.
type StartupSelectionObserver interface {
	WarmupStarted(attempt int, startedAt time.Time)
	SelectionFinished(attempt int, provenance, outcome, conflict string, probeTargets int, elapsed time.Duration, finishedAt time.Time)
}

// AttachStartupSelectionObserver registers the instance key's startup selection observer before Start.
func (f *Factory) AttachStartupSelectionObserver(key semdriver.InstanceKey, observer StartupSelectionObserver) error {
	if nilStartupSelectionObserver(observer) {
		return fmt.Errorf("nil startup selection observer for instance %q", key)
	}
	return f.attachStartupSourceHooks(key, startupSourceHooks{selection: &startupSelectionRegistration{observer: observer}})
}

func nilStartupSelectionObserver(observer StartupSelectionObserver) bool {
	if observer == nil {
		return true
	}
	value := reflect.ValueOf(observer)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice:
		return value.IsNil()
	default:
		return false
	}
}

type startupSelectionRegistration struct {
	mu       sync.Mutex
	observer StartupSelectionObserver
	attempts int
	current  *startupSelectionRecorder
}

// startupSelectionRecorder observes one startup selection attempt. A nil recorder observes nothing.
type startupSelectionRecorder struct {
	registration *startupSelectionRegistration
	attempt      int
	now          func() time.Time

	selectorStart, selectorEnd time.Time
	selectorRan                bool
	outcome                    string
	provenance, conflict       string
	finished, closed           bool
}

func (registration *startupSelectionRegistration) begin(now func() time.Time) *startupSelectionRecorder {
	if registration == nil {
		return nil
	}
	if now == nil {
		now = time.Now
	}
	registration.mu.Lock()
	defer registration.mu.Unlock()
	if previous := registration.current; previous != nil {
		previous.closed = true
	}
	registration.attempts++
	recorder := &startupSelectionRecorder{
		registration: registration, attempt: registration.attempts, now: now,
		outcome: StartupSelectorNotRun, conflict: StartupConflictNotRequested,
	}
	registration.current = recorder
	return recorder
}

func (recorder *startupSelectionRecorder) close() {
	if recorder == nil {
		return
	}
	recorder.registration.mu.Lock()
	recorder.closed = true
	recorder.registration.mu.Unlock()
}

func (recorder *startupSelectionRecorder) warmupStarted() {
	if recorder == nil {
		return
	}
	recorder.registration.mu.Lock()
	defer recorder.registration.mu.Unlock()
	recorder.selectorRan = true
	startedAt := recorder.now()
	if !recorder.closed {
		recorder.registration.observer.WarmupStarted(recorder.attempt, startedAt)
	}
	// The selector clock starts after the observer returns, so its own time is not selector time.
	recorder.selectorStart = recorder.now()
}

// defaultPolicyStarted times a selector that is not a warmup and is not announced.
func (recorder *startupSelectionRecorder) defaultPolicyStarted() {
	if recorder == nil {
		return
	}
	recorder.selectorRan = true
	recorder.selectorStart = recorder.now()
}

// selectorReturned records the selector's own end time and outcome. cancelled is true when the
// start context had ended. It makes the outcome cancelled only when the selector itself failed with a
// cancellation or deadline error (also when wrapped); the selector's own "no available source address"
// result, a subscription or transport failure, and success are complete and keep their result.
func (recorder *startupSelectionRecorder) selectorReturned(selectorErr error, cancelled bool) {
	if recorder == nil {
		return
	}
	recorder.selectorEnd = recorder.now()
	var noSource *protocol.ErrNoAvailableSourceAddress
	switch {
	case selectorErr == nil:
		recorder.outcome = StartupSelectorSelected
	case cancelled && !errors.As(selectorErr, &noSource) &&
		(errors.Is(selectorErr, context.Canceled) || errors.Is(selectorErr, context.DeadlineExceeded)):
		recorder.outcome = StartupSelectorCancelled
	default:
		recorder.outcome = StartupSelectorUnavailable
	}
}

func (recorder *startupSelectionRecorder) classify(provenance string) {
	if recorder != nil {
		recorder.provenance = provenance
	}
}

func (recorder *startupSelectionRecorder) classifyUnset(provenance string) {
	if recorder != nil && recorder.provenance == "" {
		recorder.provenance = provenance
	}
}

func (recorder *startupSelectionRecorder) setConflict(conflict string) {
	if recorder != nil {
		recorder.conflict = conflict
	}
}

func (recorder *startupSelectionRecorder) finish(probeTargets int) {
	if recorder == nil {
		return
	}
	recorder.registration.mu.Lock()
	defer recorder.registration.mu.Unlock()
	if recorder.finished || recorder.closed {
		return
	}
	recorder.finished = true
	var elapsed time.Duration
	finishedAt := recorder.now()
	if recorder.selectorRan && !recorder.selectorEnd.IsZero() {
		elapsed = recorder.selectorEnd.Sub(recorder.selectorStart)
		finishedAt = recorder.selectorEnd
	}
	recorder.registration.observer.SelectionFinished(recorder.attempt, recorder.provenance, recorder.outcome,
		recorder.conflict, probeTargets, elapsed, finishedAt)
}
