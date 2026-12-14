package driver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestStartupSelectionObserverCancellationReportsTheStartedWarmupOnce(t *testing.T) {
	stream := newPassiveFixtureStream()
	t.Cleanup(func() { _ = stream.Close() })
	built := constructAdmissionFlow(t, startupAutoEndpoint, startupWarmupOptions, stream, startupProbeReply)
	observer := newRecordingStartupObserver()
	if err := built.factory.AttachStartupSelectionObserver(built.key, observer); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- built.Start(ctx, newIndexedSession(built.key)) }()
	select {
	case <-observer.started:
	case <-time.After(10 * time.Second):
		t.Fatal("warmup did not start")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Start = %v, want cancellation", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Start did not return after cancellation")
	}
	events := observer.snapshot()
	if len(events) != 2 || events[0].finished || !events[1].finished || events[1].outcome != StartupSelectorCancelled ||
		events[1].provenance != StartupSelectionDegraded || events[0].attempt != 1 || events[1].attempt != 1 {
		t.Fatalf("events after cancellation = %+v", events)
	}
}

func TestStartupSelectionObserverRegistrationIsKeyedOptionalAndBeforeStart(t *testing.T) {
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{}, nil
	})
	if err := factory.AttachStartupSelectionObserver("left", nil); err == nil {
		t.Fatal("nil observer was accepted")
	}
	var typedNil *recordingStartupObserver
	if err := factory.AttachStartupSelectionObserver("left", typedNil); err == nil {
		t.Fatal("typed nil observer was accepted")
	}
	left, right := newRecordingStartupObserver(), newRecordingStartupObserver()
	if err := factory.AttachStartupSelectionObserver("left", left); err != nil {
		t.Fatal(err)
	}
	if err := factory.AttachStartupSelectionObserver("left", right); err == nil {
		t.Fatal("second observer for one key was accepted")
	}
	if err := factory.AttachStartupSelectionObserver("right", right); err != nil {
		t.Fatalf("independent key refused: %v", err)
	}
	hint := func() (byte, bool) { return 0, false }
	if err := factory.AttachStartupSourceHint("left", hint); err != nil {
		t.Fatalf("observer disturbed the hint registration: %v", err)
	}
	var notices [2]int
	for index, setup := range []struct {
		key       semdriver.InstanceKey
		transport string
		options   string
		observer  *recordingStartupObserver
		want      string
	}{
		{"left", `{"protocol":"ens","scan_source_auto":true}`, "", left, StartupSelectionDefaultPolicy},
		{"right", `{"protocol":"ens","scan_source_auto":true}`, `{"startup_source_override":49}`, right, StartupSelectionExplicitSource},
		{"plain", `{"protocol":"ens","scan_source":49}`, "", nil, ""},
	} {
		built, session := constructSubstrateFixture(t, factory, string(setup.key), setup.transport, setup.options)
		if index == 1 {
			if err := factory.AttachAdmittedSourceNotifier(setup.key, func(byte, byte, string) { notices[1]++ }); err != nil {
				t.Fatal(err)
			}
		}
		startSelectionFixtureWithoutAdmissionOptIn(t, built, session)
		if setup.observer != nil {
			events := setup.observer.snapshot()
			if len(events) != 1 || events[0].provenance != setup.want || events[0].attempt != 1 {
				t.Fatalf("%s events = %+v, want one %s", setup.key, events, setup.want)
			}
			if err := factory.AttachStartupSelectionObserver(setup.key, setup.observer); err == nil {
				t.Fatalf("late observer for %s was accepted", setup.key)
			}
		}
	}
	if notices[1] != 1 {
		t.Fatalf("existing admitted notifier calls = %d, want 1", notices[1])
	}
}

func startSelectionFixtureWithoutAdmissionOptIn(t *testing.T, built *instance, session *indexedSession) {
	t.Helper()
	built.HoldPolling()
	startSteppedPassFixture(t, built, session)
}

func TestStartupSelectionObserverRecoveryAndReplacementKeepOneGenerationEach(t *testing.T) {
	var opens int
	var mu sync.Mutex
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		mu.Lock()
		opens++
		first := opens == 1
		mu.Unlock()
		if first {
			return owner.Substrate{}, errors.New("synthetic open failure")
		}
		wire := &retainedCallsWire{reply: startupProbeReply}
		devices := registry.NewDeviceRegistry(nil)
		return owner.Substrate{Bus: protocol.NewBus(wire, protocol.BusConfig{}, 0), Transport: wire, Registry: devices}, nil
	})
	plans, err := factory.Plan(semdriver.Config{
		Instance: "recover", Enabled: true, Transport: json.RawMessage(`{"protocol":"tcp-plain","scan_source":49}`),
		Options: json.RawMessage(`{"startup_probe_targets":[8]}`),
	})
	if err != nil || len(plans) != 1 {
		t.Fatalf("Plan: %v, %v", plans, err)
	}
	observer := newRecordingStartupObserver()
	if err := factory.AttachStartupSelectionObserver("recover", observer); err != nil {
		t.Fatal(err)
	}
	built := constructHeld(t, factory, plans[0])
	session := newIndexedSession("recover")
	if err := built.Start(context.Background(), session); err == nil {
		t.Fatal("start with a failing transport succeeded")
	}
	if events := observer.snapshot(); len(events) != 0 {
		t.Fatalf("a start that never reached selection was observed: %+v", events)
	}
	startSteppedPassFixtureWithoutCleanup(t, built, session)
	assertSubstrateStop(t, built)
	replacement := constructHeld(t, factory, plans[0])
	startSteppedPassFixtureWithoutCleanup(t, replacement, newIndexedSession("recover"))
	assertSubstrateStop(t, replacement)
	events := observer.snapshot()
	if len(events) != 2 || events[0].attempt != 1 || events[1].attempt != 2 || !events[0].finished || !events[1].finished {
		t.Fatalf("recovery and replacement events = %+v, want attempts 1 and 2 once each", events)
	}
}

func startSteppedPassFixtureWithoutCleanup(t *testing.T, built semdriver.Instance, session *indexedSession) {
	t.Helper()
	if err := built.Start(context.Background(), session); err != nil {
		t.Fatal(err)
	}
}

func TestStartupSelectionObserverIsRefusedWhileStartIsOpeningTheTransport(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var opens int
	var mu sync.Mutex
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		mu.Lock()
		opens++
		first := opens == 1
		mu.Unlock()
		if first {
			close(entered)
			<-release
			return owner.Substrate{}, errors.New("synthetic open failure")
		}
		wire := &retainedCallsWire{reply: startupProbeReply}
		devices := registry.NewDeviceRegistry(nil)
		return owner.Substrate{Bus: protocol.NewBus(wire, protocol.BusConfig{}, 0), Transport: wire, Registry: devices}, nil
	})
	plans, err := factory.Plan(semdriver.Config{
		Instance: "opening", Enabled: true, Transport: json.RawMessage(`{"protocol":"tcp-plain","scan_source":49}`),
		Options: json.RawMessage(`{"startup_probe_targets":[8]}`),
	})
	if err != nil || len(plans) != 1 {
		t.Fatalf("Plan: %v, %v", plans, err)
	}
	built := constructHeld(t, factory, plans[0])
	session := newIndexedSession("opening")
	done := make(chan error, 1)
	go func() { done <- built.Start(context.Background(), session) }()
	<-entered
	observer := newRecordingStartupObserver()
	if err := factory.AttachStartupSelectionObserver("opening", observer); err == nil {
		t.Fatal("an observer was accepted while Start was opening the transport")
	}
	close(release)
	if err := <-done; err == nil {
		t.Fatal("start with a failing transport succeeded")
	}
	if err := factory.AttachStartupSelectionObserver("opening", observer); err != nil {
		t.Fatalf("a failed open must leave the key open to registration: %v", err)
	}
	replacement := constructHeld(t, factory, plans[0])
	startSteppedPassFixtureWithoutCleanup(t, replacement, newIndexedSession("opening"))
	assertSubstrateStop(t, replacement)
	events := observer.snapshot()
	if len(events) != 1 || !events[0].finished || events[0].attempt != 1 {
		t.Fatalf("events after recovery = %+v, want one attempt-1 finish", events)
	}
}

// pausingNativeSession pauses inside Native(), the first thing Start asks of its session.
type pausingNativeSession struct {
	*indexedSession
	entered, release chan struct{}
	once             sync.Once
}

func (s *pausingNativeSession) Native() semdriver.NativeRegistry {
	s.once.Do(func() { close(s.entered) })
	<-s.release
	return s.indexedSession.Native()
}

func TestStartupSelectionObserverIsRefusedWhileStartLooksUpItsSession(t *testing.T) {
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		wire := &retainedCallsWire{reply: startupProbeReply}
		devices := registry.NewDeviceRegistry(nil)
		return owner.Substrate{Bus: protocol.NewBus(wire, protocol.BusConfig{}, 0), Transport: wire, Registry: devices}, nil
	})
	plans, err := factory.Plan(semdriver.Config{
		Instance: "lookup", Enabled: true, Transport: json.RawMessage(`{"protocol":"tcp-plain","scan_source":49}`),
		Options: json.RawMessage(`{"startup_probe_targets":[8]}`),
	})
	if err != nil || len(plans) != 1 {
		t.Fatalf("Plan: %v, %v", plans, err)
	}
	built := constructHeld(t, factory, plans[0])
	session := &pausingNativeSession{
		indexedSession: newIndexedSession("lookup"), entered: make(chan struct{}), release: make(chan struct{}),
	}
	done := make(chan error, 1)
	go func() { done <- built.Start(context.Background(), session) }()
	<-session.entered
	observer := newRecordingStartupObserver()
	attachErr := factory.AttachStartupSelectionObserver("lookup", observer)
	close(session.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	assertSubstrateStop(t, built)
	if attachErr == nil {
		t.Fatal("an observer was accepted while Start was looking up its session")
	}
	if events := observer.snapshot(); len(events) != 0 {
		t.Fatalf("a refused observer received callbacks: %+v", events)
	}
}

// pausingFailedAttempts pauses inside the failed-attempt report Start makes after a failed open.
type pausingFailedAttempts struct {
	entered, release chan struct{}
	once             sync.Once
}

func (p *pausingFailedAttempts) Started(int) {}

func (p *pausingFailedAttempts) Failed(string, string, string, bool) {
	p.once.Do(func() { close(p.entered) })
	<-p.release
}

func (p *pausingFailedAttempts) Lost(string, int) {}

func TestStartupSelectionObserverIsRefusedWhileStartReportsAFailedAttempt(t *testing.T) {
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{}, errors.New("synthetic open failure")
	})
	plans, err := factory.Plan(semdriver.Config{
		Instance: "failed", Enabled: true, Transport: json.RawMessage(`{"protocol":"tcp-plain","scan_source":49}`),
		Options: json.RawMessage(`{"startup_probe_targets":[8]}`),
	})
	if err != nil || len(plans) != 1 {
		t.Fatalf("Plan: %v, %v", plans, err)
	}
	attempts := &pausingFailedAttempts{entered: make(chan struct{}), release: make(chan struct{})}
	if err := factory.AttachAttemptObserver("failed", attempts); err != nil {
		t.Fatal(err)
	}
	built := constructHeld(t, factory, plans[0])
	done := make(chan error, 1)
	go func() { done <- built.Start(context.Background(), newIndexedSession("failed")) }()
	<-attempts.entered
	observer := newRecordingStartupObserver()
	refused := factory.AttachStartupSelectionObserver("failed", observer)
	close(attempts.release)
	if err := <-done; err == nil {
		t.Fatal("start with a failing transport succeeded")
	}
	if refused == nil {
		t.Fatal("an observer was accepted while Start was still reporting its failed attempt")
	}
	if err := factory.AttachStartupSelectionObserver("failed", observer); err != nil {
		t.Fatalf("a returned failed start must leave the key open to registration: %v", err)
	}
}

// finishCancelObserver ends the start context from inside SelectionFinished, as a deadline that
// expires during a slow host callback would.
type finishCancelObserver struct {
	*recordingStartupObserver
	cancel context.CancelFunc
}

func (o finishCancelObserver) SelectionFinished(attempt int, provenance, outcome, conflict string, probeTargets int, elapsed time.Duration, finishedAt time.Time) {
	o.recordingStartupObserver.SelectionFinished(attempt, provenance, outcome, conflict, probeTargets, elapsed, finishedAt)
	o.cancel()
}

// A context that ends during the SelectionFinished callback does not change the completed selection
// result the helper returns; the unobserved helper returns the same decision. Whether Start continues
// for a caller that stopped is decided by Start at its handoff, not by this helper.
func TestStartupSelectionObserverCallbackExpiringTheContextDoesNotRejectTheSelection(t *testing.T) {
	built := constructAdmissionFlow(t, `{"protocol":"tcp-plain","scan_source":49}`, startupDirectOptions, nil, startupProbeReply)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	observer := finishCancelObserver{recordingStartupObserver: newRecordingStartupObserver(), cancel: cancel}
	if err := built.factory.AttachStartupSelectionObserver(built.key, observer); err != nil {
		t.Fatal(err)
	}
	cfg := built.cfg
	hooks := built.factory.startupSourceHooksFor(built.key)
	decision, _, err := built.selectInstanceStartupSource(ctx, cfg, built.sourceSelectionEngineConfig(cfg, owner.Substrate{}), nil, hooks, discoveryScanOptions{})
	if err != nil {
		t.Fatalf("selection after a callback that ended the context: %v", err)
	}
	if ctx.Err() == nil {
		t.Fatal("the callback did not end the context")
	}
	if decision.Source != 49 || decision.Method == "" {
		t.Fatalf("decision = %+v, want the configured source admitted", decision)
	}
	if events := observer.snapshot(); len(events) != 1 || !events[0].finished || events[0].outcome != StartupSelectorNotRun {
		t.Fatalf("events = %+v, want one finish without a selector run", events)
	}
}

// The selector's own "no available source address" result is complete: a context that ended
// afterwards does not turn it into a cancellation.
func TestStartupSelectionRecorderKeepsNoAvailableSourceUnavailableWhenTheContextEnded(t *testing.T) {
	cases := []struct {
		name      string
		err       error
		cancelled bool
		want      string
	}{
		{"no source, context ended", &protocol.ErrNoAvailableSourceAddress{}, true, StartupSelectorUnavailable},
		{"no source, context live", &protocol.ErrNoAvailableSourceAddress{}, false, StartupSelectorUnavailable},
		{"wrapped no source, context ended", errors.Join(errors.New("wrap"), &protocol.ErrNoAvailableSourceAddress{}), true, StartupSelectorUnavailable},
		{"cancellation, context ended", context.Canceled, true, StartupSelectorCancelled},
		{"wrapped cancellation, context ended", fmt.Errorf("select: %w", context.Canceled), true, StartupSelectorCancelled},
		{"deadline, context ended", context.DeadlineExceeded, true, StartupSelectorCancelled},
		{"wrapped deadline, context ended", fmt.Errorf("select: %w", context.DeadlineExceeded), true, StartupSelectorCancelled},
		{"selector-local deadline, context live", fmt.Errorf("select: %w", context.DeadlineExceeded), false, StartupSelectorUnavailable},
		{"independent failure, context ended", errors.New("subscription failed"), true, StartupSelectorUnavailable},
		{"wrapped independent failure, context ended", fmt.Errorf("select: %w", errors.New("transport failed")), true, StartupSelectorUnavailable},
		{"joined independent failure, context ended", errors.Join(errors.New("a"), errors.New("b")), true, StartupSelectorUnavailable},
		{"other failure, context live", errors.New("failed"), false, StartupSelectorUnavailable},
		{"selected, context ended", nil, true, StartupSelectorSelected},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recorder := (&startupSelectionRegistration{observer: newRecordingStartupObserver()}).begin(nil)
			recorder.selectorReturned(tc.err, tc.cancelled)
			if recorder.outcome != tc.want {
				t.Fatalf("outcome = %q, want %q", recorder.outcome, tc.want)
			}
		})
	}
}

// expiringContext is a start context whose deadline expires when the test says so, without a clock.
type expiringContext struct {
	context.Context
	done     chan struct{}
	once     sync.Once
	deadline time.Time
}

func newExpiringContext() *expiringContext {
	return &expiringContext{Context: context.Background(), done: make(chan struct{}), deadline: time.Now().Add(time.Hour)}
}

func (c *expiringContext) Deadline() (time.Time, bool) { return c.deadline, true }
func (c *expiringContext) Done() <-chan struct{}       { return c.done }
func (c *expiringContext) expire()                     { c.once.Do(func() { close(c.done) }) }
func (c *expiringContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// handoffFixture is a configured-source instance whose substrate counts opens and closes.
type handoffFixture struct {
	built         *instance
	wire          *retainedCallsWire
	opens, closes atomic.Int32
	onOpen        func()
}

func newHandoffFixture(t *testing.T) *handoffFixture {
	t.Helper()
	fixture := &handoffFixture{wire: &retainedCallsWire{reply: startupProbeReply}}
	devices := registry.NewDeviceRegistry(nil)
	devices.Register(registry.DeviceInfo{Address: 0x26, Manufacturer: "Synthetic"})
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		fixture.opens.Add(1)
		if fixture.onOpen != nil {
			fixture.onOpen()
		}
		return owner.Substrate{
			Bus: protocol.NewBus(fixture.wire, protocol.BusConfig{}, 0), Transport: fixture.wire, Registry: devices,
			CloseTransport: func() error { fixture.closes.Add(1); return nil },
		}, nil
	})
	plans, err := factory.Plan(semdriver.Config{
		Instance: "handoff", Enabled: true, Transport: json.RawMessage(`{"protocol":"tcp-plain","scan_source":49}`),
		Options: json.RawMessage(startupDirectOptions),
	})
	if err != nil || len(plans) != 1 {
		t.Fatalf("Plan: %v, %v", plans, err)
	}
	fixture.built = constructHeld(t, factory, plans[0])
	fixture.built.SetPollTiming(nil, func(context.Context, time.Duration) bool { return true })
	return fixture
}

func (f *handoffFixture) frames() int {
	f.wire.framesMu.Lock()
	defer f.wire.framesMu.Unlock()
	return len(f.wire.frames)
}

func registeredMembers(session *indexedSession) int {
	return len(session.registry.(*indexedRegistry).members)
}

// A caller that stopped while the selection result was delivered gets its error from Start, with the
// completed observation unchanged and nothing admitted, scanned or left open; the next start is normal.
func TestStartupSelectionHandoffStopsStartForACallerThatStopped(t *testing.T) {
	cases := []struct {
		name     string
		observed bool
		start    func(*handoffFixture, *recordingStartupObserver) (context.Context, func())
		want     error
	}{
		{"cancelled from SelectionFinished", true, func(f *handoffFixture, o *recordingStartupObserver) (context.Context, func()) {
			ctx, cancel := context.WithCancel(context.Background())
			attachHandoffObserver(f, finishCancelObserver{recordingStartupObserver: o, cancel: cancel})
			return ctx, cancel
		}, context.Canceled},
		{"deadline expired from SelectionFinished", true, func(f *handoffFixture, o *recordingStartupObserver) (context.Context, func()) {
			ctx := newExpiringContext()
			attachHandoffObserver(f, finishCancelObserver{recordingStartupObserver: o, cancel: ctx.expire})
			return ctx, ctx.expire
		}, context.DeadlineExceeded},
		{"unobserved, cancelled before the handoff", false, func(f *handoffFixture, _ *recordingStartupObserver) (context.Context, func()) {
			ctx, cancel := context.WithCancel(context.Background())
			f.onOpen = func() {
				if f.opens.Load() == 1 {
					cancel()
				}
			}
			return ctx, cancel
		}, context.Canceled},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newHandoffFixture(t)
			t.Cleanup(func() { assertSubstrateStop(t, fixture.built) })
			transitions, notices := observeAdmissionFlow(t, fixture.built)
			observer := newRecordingStartupObserver()
			ctx, stop := tc.start(fixture, observer)
			defer stop()
			failed := newIndexedSession(fixture.built.key)
			if err := fixture.built.Start(ctx, failed); !errors.Is(err, tc.want) {
				t.Fatalf("Start = %v, want %v", err, tc.want)
			}
			if tc.observed {
				events := observer.snapshot()
				if len(events) != 1 || !events[0].finished || events[0].attempt != 1 || events[0].provenance != StartupSelectionConfiguredSource ||
					events[0].outcome != StartupSelectorNotRun || events[0].conflict != StartupConflictNotRequested || events[0].probeTargets != 1 {
					t.Fatalf("delivered observation = %+v, want the completed configured selection once", events)
				}
			}
			if len(transitions) != 0 || len(notices) != 0 {
				t.Fatalf("a stopped start admitted: %d transitions, %d notices", len(transitions), len(notices))
			}
			if fixture.opens.Load() != 1 || fixture.closes.Load() != 1 || fixture.built.started || fixture.built.acquired != nil {
				t.Fatalf("stranded start: opens=%d closes=%d started=%v", fixture.opens.Load(), fixture.closes.Load(), fixture.built.started)
			}
			if registeredMembers(failed) != 0 || fixture.frames() != 0 {
				t.Fatalf("a stopped start registered %d members and sent %d frames", registeredMembers(failed), fixture.frames())
			}
			next := newIndexedSession(fixture.built.key)
			if err := fixture.built.Start(context.Background(), next); err != nil {
				t.Fatalf("next eligible start: %v", err)
			}
			receiveAdmissionEvent(t, transitions, admissionTransition{"pending", 49, 54, "active_probe_pending"})
			if registeredMembers(next) == 0 || fixture.opens.Load() != 2 {
				t.Fatalf("next start registered %d members, opens=%d", registeredMembers(next), fixture.opens.Load())
			}
			if tc.observed {
				if events := observer.snapshot(); len(events) != 2 || events[1].attempt != 2 || events[1].provenance != StartupSelectionConfiguredSource {
					t.Fatalf("events after the next start = %+v, want attempt 2 once", events)
				}
			}
		})
	}
}

// firstFinishCancelObserver cancels the start context on the first delivered selection only.
type firstFinishCancelObserver struct {
	*recordingStartupObserver
	cancel context.CancelFunc
	calls  *atomic.Int32
}

func (o firstFinishCancelObserver) SelectionFinished(attempt int, provenance, outcome, conflict string, probeTargets int, elapsed time.Duration, finishedAt time.Time) {
	o.recordingStartupObserver.SelectionFinished(attempt, provenance, outcome, conflict, probeTargets, elapsed, finishedAt)
	if o.calls.Add(1) == 1 {
		o.cancel()
	}
}

// A no-candidate selection whose handoff was cancelled books no failure: no report, no stored
// condition, no admission and no registration. The retry on the same instance then reports the
// genuine no-candidate failure exactly once.
func TestStartupSelectionHandoffCancelledNoCandidateBooksNoFailureUntilTheRetry(t *testing.T) {
	built := constructAdmissionFlow(t, `{"protocol":"tcp-plain"}`,
		`{"scan":true,"startup_probe_targets":[8]}`, nil, func(protocol.Frame) []byte {
			return []byte{1, 'D', 'E', 'V', '0', '8', 1, 0, 1, 0}
		})
	failures := observeStartupFailures(t, built)
	transitions, notices := observeAdmissionFlow(t, built)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	observer := newRecordingStartupObserver()
	if err := built.factory.AttachStartupSelectionObserver(built.key, firstFinishCancelObserver{
		recordingStartupObserver: observer, cancel: cancel, calls: new(atomic.Int32),
	}); err != nil {
		t.Fatal(err)
	}
	cancelled := newIndexedSession(built.key)
	if err := built.Start(ctx, cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Start = %v, want context.Canceled", err)
	}
	expectNoStartupFailure(t, failures)
	if got := built.factory.Condition(built.key); got != "" {
		t.Fatalf("condition after the cancelled attempt = %q, want none", got)
	}
	if len(transitions) != 0 || len(notices) != 0 || built.started || built.acquired != nil || registeredMembers(cancelled) != 0 {
		t.Fatalf("cancelled attempt admitted or discovered: %d transitions, %d notices, %d members",
			len(transitions), len(notices), registeredMembers(cancelled))
	}
	retry := newIndexedSession(built.key)
	if err := built.Start(context.Background(), retry); err != nil {
		t.Fatalf("retry Start: %v", err)
	}
	const unit = "ebus.source-admission"
	if got := expectStartupFailure(t, failures, unit, unit); got.err.Error() != "startup source selection produced no candidate" {
		t.Fatalf("retry failure error = %v", got.err)
	}
	expectNoStartupFailure(t, failures)
	if events := observer.snapshot(); len(events) != 2 || events[1].attempt != 2 {
		t.Fatalf("selection events = %+v, want attempts 1 and 2 once", events)
	}
}

func attachHandoffObserver(f *handoffFixture, observer StartupSelectionObserver) {
	if err := f.built.factory.AttachStartupSelectionObserver(f.built.key, observer); err != nil {
		panic(err)
	}
}

// Cancellation after Start returned does not undo a started instance.
func TestStartupSelectionHandoffKeepsASuccessfulStartAfterLaterCancellation(t *testing.T) {
	fixture := newHandoffFixture(t)
	t.Cleanup(func() { assertSubstrateStop(t, fixture.built) })
	transitions, _ := observeAdmissionFlow(t, fixture.built)
	observer := newRecordingStartupObserver()
	if err := fixture.built.factory.AttachStartupSelectionObserver(fixture.built.key, observer); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	session := newIndexedSession(fixture.built.key)
	if err := fixture.built.Start(ctx, session); err != nil {
		t.Fatal(err)
	}
	cancel()
	receiveAdmissionEvent(t, transitions, admissionTransition{"pending", 49, 54, "active_probe_pending"})
	if !fixture.built.started || fixture.closes.Load() != 0 || registeredMembers(session) == 0 {
		t.Fatalf("a later cancellation disturbed the started instance: closes=%d", fixture.closes.Load())
	}
}
