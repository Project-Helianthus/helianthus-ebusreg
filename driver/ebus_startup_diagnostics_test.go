package driver

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type startupObservation struct {
	finished           bool
	attempt            int
	at                 time.Time
	provenance         string
	outcome, conflict  string
	probeTargets       int
	elapsed            time.Duration
	warmupBeforeFinish bool
}

type recordingStartupObserver struct {
	mu      sync.Mutex
	events  []startupObservation
	warmups int
	started chan struct{}
	once    sync.Once
	// onWarmup, when set, runs inside WarmupStarted to model a slow host callback.
	onWarmup func()
}

func newRecordingStartupObserver() *recordingStartupObserver {
	return &recordingStartupObserver{started: make(chan struct{})}
}

func (o *recordingStartupObserver) WarmupStarted(attempt int, startedAt time.Time) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.onWarmup != nil {
		o.onWarmup()
	}
	o.warmups++
	o.events = append(o.events, startupObservation{attempt: attempt, at: startedAt})
	o.once.Do(func() { close(o.started) })
}

func (o *recordingStartupObserver) SelectionFinished(attempt int, provenance, outcome, conflict string, probeTargets int, elapsed time.Duration, finishedAt time.Time) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.events = append(o.events, startupObservation{
		finished: true, attempt: attempt, at: finishedAt, provenance: provenance, outcome: outcome,
		conflict: conflict, probeTargets: probeTargets, elapsed: elapsed, warmupBeforeFinish: o.warmups > 0,
	})
}

func (o *recordingStartupObserver) snapshot() []startupObservation {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]startupObservation(nil), o.events...)
}

type startupTestClock struct {
	mu   sync.Mutex
	now  time.Time
	step time.Duration // when set, every reading advances the clock by step after returning
}

func newStartupTestClock() *startupTestClock {
	return &startupTestClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
}

func (c *startupTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	reading := c.now
	c.now = c.now.Add(c.step)
	return reading
}

func (c *startupTestClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

const (
	startupHintDelay      = 10 * time.Second
	startupAdmissionDelay = time.Hour
	startupTickStep       = time.Millisecond
)

type startupCase struct {
	name, endpoint, options string
	stream                  bool
	occupied                []byte
	hint                    byte
	hintSet                 bool
	want                    startupObservation
	warmups                 int
}

const (
	startupWarmupOptions = `{"broadcast_listen":true,"scan":true,"startup_probe_targets":[8]}`
	startupDirectOptions = `{"scan":true,"startup_probe_targets":[8]}`
	startupAutoEndpoint  = `{"protocol":"tcp-plain","scan_source_auto":true}`
)

func startupCases() []startupCase {
	validate := func(source string) string {
		return `{"broadcast_listen":true,"scan":true,"startup_source_override":` + source + `,"startup_source_override_validate":true,"startup_probe_targets":[8]}`
	}
	free := []byte{0x10}
	return []startupCase{
		{name: "automatic warmup", endpoint: startupAutoEndpoint, options: startupWarmupOptions, stream: true, occupied: free,
			want: startupObservation{provenance: StartupSelectionAutomaticWarmup, outcome: StartupSelectorSelected, conflict: StartupConflictNotRequested, probeTargets: 1}, warmups: 1},
		{name: "degraded warmup", endpoint: startupAutoEndpoint, options: startupWarmupOptions, stream: true, occupied: protocol.HelianthusGatewayDefaultPolicy(),
			want: startupObservation{provenance: StartupSelectionDegraded, outcome: StartupSelectorUnavailable, conflict: StartupConflictNotRequested, probeTargets: 1}, warmups: 1},
		{name: "default policy", endpoint: startupAutoEndpoint, options: startupDirectOptions,
			want: startupObservation{provenance: StartupSelectionDefaultPolicy, outcome: StartupSelectorSelected, conflict: StartupConflictNotRequested, probeTargets: 3}},
		{name: "configured source", endpoint: `{"protocol":"tcp-plain","scan_source":49}`, options: startupDirectOptions,
			want: startupObservation{provenance: StartupSelectionConfiguredSource, outcome: StartupSelectorNotRun, conflict: StartupConflictNotRequested, probeTargets: 1}},
		{name: "configured source duplicate targets", endpoint: `{"protocol":"tcp-plain","scan_source":49}`, options: `{"scan":true,"startup_probe_targets":[8,8]}`,
			want: startupObservation{provenance: StartupSelectionConfiguredSource, outcome: StartupSelectorNotRun, conflict: StartupConflictNotRequested, probeTargets: 1}},
		{name: "no candidate", endpoint: `{"protocol":"ens"}`, options: startupDirectOptions,
			want: startupObservation{provenance: StartupSelectionNoCandidate, outcome: StartupSelectorNotRun, conflict: StartupConflictNotRequested, probeTargets: 1}},
		{name: "explicit source without validation", endpoint: `{"protocol":"ens","scan_source_auto":true,"companion_target":54}`,
			options: `{"scan":true,"startup_source_override":49,"startup_probe_targets":[8]}`,
			want:    startupObservation{provenance: StartupSelectionExplicitSource, outcome: StartupSelectorNotRun, conflict: StartupConflictNotRequested, probeTargets: 1}},
		{name: "validation without observe first", endpoint: `{"protocol":"ens","scan_source_auto":true,"companion_target":54}`,
			options: `{"scan":true,"startup_source_override":49,"startup_source_override_validate":true,"startup_probe_targets":[8]}`,
			want:    startupObservation{provenance: StartupSelectionExplicitValidation, outcome: StartupSelectorNotRun, conflict: StartupConflictUnavailable, probeTargets: 1}},
		{name: "validation agrees", endpoint: startupAutoEndpoint, options: validate("127"), stream: true, occupied: free,
			want: startupObservation{provenance: StartupSelectionExplicitValidation, outcome: StartupSelectorSelected, conflict: StartupConflictAgreement, probeTargets: 1}, warmups: 1},
		{name: "validation differs", endpoint: startupAutoEndpoint, options: validate("49"), stream: true, occupied: free,
			want: startupObservation{provenance: StartupSelectionExplicitValidation, outcome: StartupSelectorSelected, conflict: StartupConflictDiffers, probeTargets: 1}, warmups: 1},
		{name: "validation unavailable", endpoint: startupAutoEndpoint, options: validate("49"), stream: true, occupied: protocol.HelianthusGatewayDefaultPolicy(),
			want: startupObservation{provenance: StartupSelectionExplicitValidation, outcome: StartupSelectorUnavailable, conflict: StartupConflictUnavailable, probeTargets: 1}, warmups: 1},
		{name: "static fallback", endpoint: `{"protocol":"ebusd-tcp","scan_source_auto":true,"companion_target":245}`, options: startupDirectOptions,
			want: startupObservation{provenance: StartupSelectionStaticFallback, outcome: StartupSelectorNotRun, conflict: StartupConflictNotRequested, probeTargets: 1}},
	}
}

func TestStartupSelectionObserverReportsEachStartupPath(t *testing.T) {
	for _, tc := range startupCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			bare := runStartupCase(t, tc, nil)
			observer := newRecordingStartupObserver()
			clock := newStartupTestClock()
			observed := runStartupCase(t, tc, &startupRun{observer: observer, clock: clock})
			if bare != observed {
				t.Fatalf("observer changed admission: without %+v, with %+v", bare, observed)
			}
			events := observer.snapshot()
			wantEvents := tc.warmups + 1
			if len(events) != wantEvents || observer.warmups != tc.warmups {
				t.Fatalf("events = %+v, want %d warmup start and 1 finish", events, tc.warmups)
			}
			finish := events[len(events)-1]
			if tc.warmups == 1 {
				start := events[0]
				if start.finished || start.attempt != 1 || !finish.warmupBeforeFinish {
					t.Fatalf("warmup start = %+v before %+v", start, finish)
				}
				if start.at.Before(clock.base().Add(startupHintDelay)) {
					t.Fatalf("selector start %v includes no construction delay", start.at)
				}
				// The selector clock starts after the observer returns, so it never precedes the start time.
				if finish.elapsed > finish.at.Sub(start.at) || finish.elapsed < 0 || finish.elapsed >= startupHintDelay {
					t.Fatalf("selector elapsed %v from %v to %v", finish.elapsed, start.at, finish.at)
				}
				if finish.at.After(clock.base().Add(startupHintDelay + time.Minute)) {
					t.Fatalf("selector finish %v includes the admission delay", finish.at)
				}
			} else if finish.elapsed != 0 && tc.want.provenance != StartupSelectionDefaultPolicy {
				t.Fatalf("path without a selector reported elapsed %v", finish.elapsed)
			}
			finish.at, finish.elapsed, finish.warmupBeforeFinish = time.Time{}, 0, false
			want := tc.want
			want.finished, want.attempt = true, 1
			if finish != want {
				t.Fatalf("finish = %+v, want %+v", finish, want)
			}
		})
	}
}

func (c *startupTestClock) base() time.Time { return time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC) }

type startupRun struct {
	observer *recordingStartupObserver
	clock    *startupTestClock
}

type startupAdmission struct {
	state             string
	source, companion byte
	reason            string
}

// runStartupCase starts the instance through Start and returns its first admission transition.
func runStartupCase(t *testing.T, tc startupCase, run *startupRun) startupAdmission {
	t.Helper()
	var stream *passiveFixtureStream
	if tc.stream {
		stream = newPassiveFixtureStream()
		t.Cleanup(func() { _ = stream.Close() })
	}
	var built *instance
	if stream != nil {
		built = constructAdmissionFlow(t, tc.endpoint, tc.options, stream, startupProbeReply)
	} else {
		built = constructAdmissionFlow(t, tc.endpoint, tc.options, nil, startupProbeReply)
	}
	return startConstructedCase(t, built, stream, tc, run)
}

func startupProbeReply(protocol.Frame) []byte { return []byte{1, 'D', 'E', 'V', '0', '8', 1, 0, 1, 0} }

func startConstructedCase(t *testing.T, built *instance, stream *passiveFixtureStream, tc startupCase, run *startupRun) startupAdmission {
	t.Helper()
	var clock *startupTestClock
	if run != nil {
		clock = run.clock
		built.factory.startupClock = clock.Now
		if err := built.factory.AttachStartupSelectionObserver(built.key, run.observer); err != nil {
			t.Fatal(err)
		}
	}
	if err := built.factory.AttachStartupSourceHint(built.key, func() (byte, bool) {
		if clock != nil {
			clock.advance(startupHintDelay)
		}
		return tc.hint, tc.hintSet
	}); err != nil {
		t.Fatal(err)
	}
	transitions := make(chan startupAdmission, 4)
	if err := built.factory.AttachAdmissionTransition(built.key, func(state string, source, companion byte, reason string) {
		if clock != nil {
			clock.advance(startupAdmissionDelay)
		}
		transitions <- startupAdmission{state, source, companion, reason}
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- built.Start(ctx, newIndexedSession(built.key)) }()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			select {
			case first := <-transitions:
				return first
			case <-time.After(5 * time.Second):
				t.Fatal("Start produced no admission transition")
			}
		case <-tick.C:
			if stream == nil {
				continue
			}
			if clock != nil {
				clock.advance(startupTickStep)
			}
			for _, source := range tc.occupied {
				stream.exchange(t, protocol.Frame{Source: source, Target: 0x08, Primary: 7, Secondary: 4}, []byte{0x11})
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

// A slow WarmupStarted callback is the host's time: it is not selector time.
func TestStartupSelectionObserverCallbackTimeIsNotSelectorTime(t *testing.T) {
	const callbackDelay = 20 * time.Minute
	tc := startupCases()[0]
	clock := newStartupTestClock()
	observer := newRecordingStartupObserver()
	observer.onWarmup = func() { clock.advance(callbackDelay) }
	runStartupCase(t, tc, &startupRun{observer: observer, clock: clock})
	events := observer.snapshot()
	if len(events) != 2 || events[0].finished || !events[1].finished {
		t.Fatalf("events = %+v, want one warmup start and one finish", events)
	}
	start, finish := events[0], events[1]
	if finish.elapsed >= callbackDelay {
		t.Fatalf("selector elapsed %v includes the %v observer callback", finish.elapsed, callbackDelay)
	}
	if finish.at.Sub(start.at) < callbackDelay {
		t.Fatalf("selector finish %v is not after the callback that began at %v", finish.at, start.at)
	}
}

// The default-policy selector has no warmup start but is timed on its own clock readings.
func TestStartupSelectionObserverDefaultPolicyTimesTheSelectorOnly(t *testing.T) {
	const step = 3 * time.Second
	tc := startupCases()[2]
	clock := newStartupTestClock()
	clock.step = step
	observer := newRecordingStartupObserver()
	runStartupCase(t, tc, &startupRun{observer: observer, clock: clock})
	events := observer.snapshot()
	if len(events) != 1 || !events[0].finished || events[0].provenance != StartupSelectionDefaultPolicy {
		t.Fatalf("events = %+v, want one default-policy finish", events)
	}
	finish := events[0]
	if finish.elapsed != step {
		t.Fatalf("elapsed = %v, want %v between selector entry and return", finish.elapsed, step)
	}
	if want := clock.base().Add(step); !finish.at.Equal(want) {
		t.Fatalf("finishedAt = %v, want the selector return reading %v", finish.at, want)
	}
}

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

func TestStartupSelectionObserverSkippedAndHelperSelectionsAreNotStartupCycles(t *testing.T) {
	stream := newPassiveFixtureStream()
	t.Cleanup(func() { _ = stream.Close() })
	fixture := constructPassiveFixture(t, `{"broadcast_listen":true,"startup_probe_targets":[21]}`,
		`{"protocol":"tcp-plain","scan_source":240,"scan_source_auto":true}`, stream, true)
	built := fixture.built
	observer := newRecordingStartupObserver()
	if err := built.factory.AttachStartupSelectionObserver(built.key, observer); err != nil {
		t.Fatal(err)
	}
	hintRead := make(chan struct{})
	if err := built.factory.AttachStartupSourceHint(built.key, func() (byte, bool) {
		close(hintRead)
		return 0x77, false
	}); err != nil {
		t.Fatal(err)
	}
	startSelectionFixture(t, built, fixture.session)
	if events := observer.snapshot(); len(events) != 0 {
		t.Fatalf("a host-admitted start was observed: %+v", events)
	}
	selectOnStartupStream(t, fixture, stream, hintRead, []byte{0x10}, 0x08)
	if events := observer.snapshot(); len(events) != 0 {
		t.Fatalf("SelectStartupSource was counted as a startup cycle: %+v", events)
	}
	registration := built.sourceHooks.selection
	registration.mu.Lock()
	attempts := registration.attempts
	registration.mu.Unlock()
	if attempts != 0 {
		t.Fatalf("attempts = %d, want 0", attempts)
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

func TestStartupSelectionRecorderDropsPreviousGenerationAndClosedObservations(t *testing.T) {
	observer := newRecordingStartupObserver()
	registration := &startupSelectionRegistration{observer: observer}
	previous := registration.begin(nil)
	current := registration.begin(nil)
	previous.warmupStarted()
	previous.classify(StartupSelectionAutomaticWarmup)
	previous.finish(1)
	if events := observer.snapshot(); len(events) != 0 {
		t.Fatalf("replaced generation delivered %+v", events)
	}
	current.warmupStarted()
	current.finish(2)
	current.finish(3)
	current.close()
	current.warmupStarted()
	if events := observer.snapshot(); len(events) != 2 || events[0].attempt != 2 || events[1].probeTargets != 2 {
		t.Fatalf("current generation events = %+v, want one start and one finish", events)
	}
	var none *startupSelectionRegistration
	if recorder := none.begin(nil); recorder != nil {
		t.Fatal("an absent observer produced a recorder")
	}
}

func TestStartupSelectionExplicitSourceZeroIsComparedAndAdmitted(t *testing.T) {
	stream := newPassiveFixtureStream()
	t.Cleanup(func() { _ = stream.Close() })
	built := constructAdmissionFlow(t, startupAutoEndpoint, startupWarmupOptions, stream, startupProbeReply)
	zero := byte(0)
	built.startupSource.override, built.startupSource.validateOverride = &zero, true
	observer := newRecordingStartupObserver()
	if err := built.factory.AttachStartupSelectionObserver(built.key, observer); err != nil {
		t.Fatal(err)
	}
	if err := built.factory.AttachStartupSourceHint(built.key, func() (byte, bool) { return 0, true }); err != nil {
		t.Fatal(err)
	}
	notices := make(chan admissionNotice, 2)
	if err := built.factory.AttachAdmittedSourceNotifier(built.key, func(source, companion byte, method string) {
		notices <- admissionNotice{source, companion, method}
	}); err != nil {
		t.Fatal(err)
	}
	startWarmupStream(t, built, stream, []byte{0x10})
	select {
	case got := <-notices:
		if got.source != 0 || got.method != string(StartupSourceExplicitValidateOnly) {
			t.Fatalf("admission = %+v, want source zero explicit", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("explicit source zero was not admitted")
	}
	events := observer.snapshot()
	if len(events) != 2 || events[1].conflict != StartupConflictAgreement || events[1].provenance != StartupSelectionExplicitValidation {
		t.Fatalf("zero source events = %+v, want agreement", events)
	}
}

func startWarmupStream(t *testing.T, built *instance, stream *passiveFixtureStream, occupied []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- built.Start(ctx, newIndexedSession(built.key)) }()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			return
		case <-tick.C:
			for _, source := range occupied {
				stream.exchange(t, protocol.Frame{Source: source, Target: 0x08, Primary: 7, Secondary: 4}, []byte{0x11})
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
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

// A start context that ends during the SelectionFinished callback must not reject a source that was
// already selected; the unobserved path admits it.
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
		{"other failure, context ended", context.Canceled, true, StartupSelectorCancelled},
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
