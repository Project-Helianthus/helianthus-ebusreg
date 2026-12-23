package driver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	buserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

func TestFactoryPreloadsSemanticCacheBeforeDiscovery(t *testing.T) {
	seed, err := os.ReadFile("vaillant/owner/testdata/semantic_cache_seed.json")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "semantic.json")
	if err := os.WriteFile(path, seed, 0600); err != nil {
		t.Fatal(err)
	}
	steps, wire := startSemanticCacheFixture(t, semanticCacheOptions(t, path), nil)
	view := steps.acquired.RetainedView()
	assertSeededSemanticView(t, view)
	if requests := wire.drainRequests(); len(requests) != 0 {
		t.Fatalf("Start sent requests before discovery: %v", requests)
	}
	runCacheDiscovery(t, steps, wire)
	assertSeededSemanticView(t, view)
}

func assertSeededSemanticView(t *testing.T, view output.ViewSource) {
	t.Helper()
	water := view.DHW()
	if water == nil || water.State.CurrentTempC == nil || *water.State.CurrentTempC != 45.5 {
		t.Fatalf("retained hot water: %+v", water)
	}
	zones := view.Zones()
	if len(zones) != 2 || zones[0].ID != "zone-1" || zones[1].ID != "zone-2" ||
		zones[0].State.CurrentTempC == nil || *zones[0].State.CurrentTempC != 19.25 ||
		zones[1].State.CurrentTempC == nil || *zones[1].State.CurrentTempC != 18.5 {
		t.Fatalf("retained zones: %+v", zones)
	}
	boiler := view.BoilerStatus()
	if boiler == nil || boiler.State.FlowTemperatureC == nil || *boiler.State.FlowTemperatureC != 36 ||
		boiler.State.ReturnTemperatureC == nil || *boiler.State.ReturnTemperatureC != 31.5 {
		t.Fatalf("retained boiler: %+v", boiler)
	}
}

type cacheDiscoveryObserver struct {
	kinds    []string
	payloads []any
	saves    []output.SemanticCacheSnapshot
}

func (o *cacheDiscoveryObserver) ObservePublication(kind string, payload any) {
	o.kinds = append(o.kinds, kind)
	o.payloads = append(o.payloads, payload)
}

func (o *cacheDiscoveryObserver) Save(snapshot output.SemanticCacheSnapshot) error {
	o.kinds = append(o.kinds, "save")
	o.saves = append(o.saves, snapshot)
	return nil
}

func TestFactoryObservesDiscoveryWithoutCacheFile(t *testing.T) {
	before := cacheFixtureDirectory(t)
	observer := &cacheDiscoveryObserver{}
	steps, wire := startSemanticCacheFixture(t, nil, observer)
	if len(observer.kinds) != 0 {
		t.Fatalf("Start emitted observer events: %v", observer.kinds)
	}
	runCacheDiscovery(t, steps, wire)
	assertObservedCacheDiscovery(t, observer)
	if got := cacheFixtureDirectory(t); !reflect.DeepEqual(got, before) {
		t.Fatalf("discovery changed files: before %v, after %v", before, got)
	}
}

func assertObservedCacheDiscovery(t *testing.T, observer *cacheDiscoveryObserver) {
	t.Helper()
	wantOrder := []string{"dhw", "save", "save", "boiler", "save", "zone", "zone", "zone", "zone", "zone", "zone", "zone", "zone", "zone", "save", "save"}
	if !reflect.DeepEqual(observer.kinds, wantOrder) {
		t.Fatalf("discovery observer order = %v, want %v", observer.kinds, wantOrder)
	}
	water, ok := observer.payloads[0].(*output.DhwStatus)
	if !ok || water == nil || water.State.CurrentTempC == nil || *water.State.CurrentTempC != 0 {
		t.Fatalf("discovery hot water payload: %+v", observer.payloads[0])
	}
	boiler, ok := observer.payloads[1].(*output.BoilerStatus)
	if !ok || boiler == nil || boiler.State.DhwTemperatureC == nil || *boiler.State.DhwTemperatureC != 0 {
		t.Fatalf("discovery boiler payload: %+v", observer.payloads[1])
	}
	var zones []output.Zone
	for i, payload := range observer.payloads[2:] {
		zone, ok := payload.(output.Zone)
		if !ok || zone.ID != fmt.Sprintf("zone-%d", i+1) {
			t.Fatalf("discovery zone payload %d: %+v", i, payload)
		}
		zones = append(zones, zone)
	}
	for i, save := range observer.saves {
		var wantZones []output.Zone
		var wantBoiler *output.BoilerStatus
		if i >= 2 {
			wantBoiler = boiler
		}
		if i >= 3 {
			wantZones = zones
		}
		if !output.DhwEquals(save.DHW, water) || !output.BoilerStatusEquals(save.Boiler, wantBoiler) ||
			len(save.Zones) != len(wantZones) {
			t.Fatalf("discovery snapshot %d: %+v", i, save)
		}
		for j, zone := range save.Zones {
			if !output.ZoneEquals(zone, wantZones[j]) {
				t.Fatalf("discovery snapshot %d zone %d: %+v", i, j, zone)
			}
		}
	}
}

func TestFactorySavesSemanticCacheForNextInstance(t *testing.T) {
	path := filepath.Join(t.TempDir(), "semantic.json")
	options := semanticCacheOptions(t, path)
	steps, wire := startSemanticCacheFixture(t, options, nil)
	assertEmptySemanticCacheView(t, steps)
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cache path before live discovery: %v", err)
	}
	runCacheDiscovery(t, steps, wire)
	saved, ok := output.NewSemanticCacheStore(path, t.Logf).Load()
	if !ok || len(saved.Zones) == 0 || saved.DHW == nil || saved.Boiler == nil {
		t.Fatalf("live discovery saved an incomplete cache: %+v", saved)
	}
	restarted, restartWire := startSemanticCacheFixture(t, options, nil)
	view := restarted.acquired.RetainedView()
	if !reflect.DeepEqual(view.Zones(), saved.Zones) || !reflect.DeepEqual(view.DHW(), saved.DHW) ||
		!reflect.DeepEqual(view.BoilerStatus(), saved.Boiler) {
		t.Fatal("second instance did not preload the saved view")
	}
	if requests := restartWire.drainRequests(); len(requests) != 0 {
		t.Fatalf("second instance polled before its first step: %v", requests)
	}
}

func TestFactoryLeavesSemanticCacheDisabledByDefault(t *testing.T) {
	before := cacheFixtureDirectory(t)
	for _, options := range []json.RawMessage{nil, semanticCacheOptions(t, "")} {
		steps, wire := startSemanticCacheFixture(t, options, nil)
		assertEmptySemanticCacheView(t, steps)
		runCacheDiscovery(t, steps, wire)
		if steps.acquired.RetainedView().DHW() == nil {
			t.Fatal("discovery did not publish live hot water")
		}
	}
	if got := cacheFixtureDirectory(t); !reflect.DeepEqual(got, before) {
		t.Fatalf("discovery changed files: before %v, after %v", before, got)
	}
}

func assertEmptySemanticCacheView(t *testing.T, steps *instance) {
	t.Helper()
	view := steps.acquired.RetainedView()
	if len(view.Zones()) != 0 || view.DHW() != nil || view.BoilerStatus() != nil {
		t.Fatal("Start preloaded an unexpected cache")
	}
}

func startSemanticCacheFixture(t *testing.T, options json.RawMessage, observer steppedPassObserver) (*instance, *steppedPassWire) {
	t.Helper()
	built, session, wire := constructSteppedPassFixtureWithOptions(t, options)
	steps := built.(interface {
		HoldPolling()
		SetPollTiming(func() time.Time, func(context.Context, time.Duration) bool)
		SetSteppedPassObserver(interface {
			ObservePublication(kind string, payload any)
			output.SemanticCachePersister
		})
	})
	now := time.Date(2026, 1, 5, 5, 30, 0, 0, time.UTC)
	steps.HoldPolling()
	steps.SetPollTiming(func() time.Time { return now }, func(_ context.Context, d time.Duration) bool {
		now = now.Add(d)
		return true
	})
	if observer != nil {
		steps.SetSteppedPassObserver(observer)
	}
	startSteppedPassFixture(t, built, session)
	return built.(*instance), wire
}

func runCacheDiscovery(t *testing.T, steps *instance, wire *steppedPassWire) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := steps.RunRefreshStep(ctx, "discovery"); err != nil {
		t.Fatal(err)
	}
	assertSteppedPassRequests(t, "discovery", "b524:020000000100", wire.drainRequests())
}

func semanticCacheOptions(t *testing.T, path string) json.RawMessage {
	t.Helper()
	options, err := json.Marshal(map[string]string{"semantic_cache_path": path})
	if err != nil {
		t.Fatal(err)
	}
	return options
}

func cacheFixtureDirectory(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// Bound each fixture operation independently while its bus work completes.
const steppedRefreshWatchdog = 20 * time.Second

func TestFactoryRunsSteppedVaillantPass(t *testing.T) {
	built, session, wire := constructSteppedPassFixture(t)
	steps := built.(interface {
		HoldPolling()
		SetPollTiming(func() time.Time, func(context.Context, time.Duration) bool)
		HydrateFromCache(owner.VaillantCacheHydration) error
		RunRefreshStep(context.Context, string) error
	})
	builtAt := time.Date(2040, time.March, 4, 12, 0, 0, 0, time.UTC)
	var elapsed, clockReads, pauses atomic.Int64
	var holdPause atomic.Bool
	waiting := make(chan time.Duration, 1)
	resume := make(chan struct{})
	steps.HoldPolling()
	steps.SetPollTiming(func() time.Time {
		clockReads.Add(1)
		return builtAt.Add(time.Duration(elapsed.Load()))
	}, func(ctx context.Context, d time.Duration) bool {
		if holdPause.CompareAndSwap(true, false) {
			waiting <- d
			select {
			case <-resume:
			case <-ctx.Done():
				return false
			}
		}
		pauses.Add(1)
		elapsed.Add(int64(d))
		return true
	})
	startSteppedPassFixture(t, built, session)
	if len(session.registry.(*indexedRegistry).members) == 0 {
		t.Fatal("stepped Start did not register the factory index")
	}
	water, boilerFlow := 47.0, 32.5
	if err := steps.HydrateFromCache(owner.CacheHydrationFromSnapshot(output.SemanticCacheSnapshot{
		DHW:         &output.DhwStatus{State: output.DhwState{CurrentTempC: &water}},
		Boiler:      &output.BoilerStatus{State: output.BoilerState{FlowTemperatureC: &boilerFlow}},
		PersistedAt: builtAt,
	})); err != nil {
		t.Fatal(err)
	}
	beforeUnknown := clockReads.Load()
	ctx, cancel := context.WithTimeout(context.Background(), steppedRefreshWatchdog)
	err := steps.RunRefreshStep(ctx, "unknown")
	ctxErr := ctx.Err()
	cancel()
	if err == nil || ctxErr != nil {
		t.Fatalf("unknown step: %v (context: %v), want a step error", err, ctxErr)
	}
	if got := wire.drainRequests(); len(got) != 0 || clockReads.Load() != beforeUnknown || pauses.Load() != 0 {
		t.Fatalf("Start or unknown step ran polling: %v", got)
	}
	for _, step := range []struct {
		name       string
		firstRead  string
		clockReads int64
	}{
		{name: "regulator_capability", clockReads: 1},
		{name: "discovery", firstRead: "b524:020000000100"},
		{name: "state", firstRead: "b524:020003000f00"},
		{name: "config", firstRead: "b524:020003001600"},
		{name: "circuits", firstRead: "b524:020002090200"},
		{name: "system", firstRead: "b524:020000000700"},
		{name: "energy", firstRead: "b524:020000005600"},
		{name: "schedules", firstRead: "b555:a30000"},
		{name: "boiler_fast", firstRead: "b509:0d1800"},
		{name: "boiler_medium", firstRead: "b509:0d0e04"},
		{name: "boiler_slow", firstRead: "b509:0d2800"},
		{name: "radio_devices", firstRead: "b524:060009000100"},
		{name: "function_module", clockReads: 2},
	} {
		started := time.Now()
		before := clockReads.Load()
		switch step.name {
		case "boiler_fast":
			holdPause.Store(true)
			assertRefreshWaitsForPause(t, steps.RunRefreshStep, waiting, resume)
		default:
			assertSteppedRefresh(t, steps.RunRefreshStep, step.name)
		}
		requests := wire.drainRequests()
		t.Logf("%s took %v for %d requests and %d clock reads", step.name, time.Since(started), len(requests), clockReads.Load()-before)
		assertSteppedPassRequests(t, step.name, step.firstRead, requests)
		if step.firstRead == "" && clockReads.Load()-before != step.clockReads {
			t.Fatalf("%s read the clock %d times, want %d", step.name, clockReads.Load()-before, step.clockReads)
		}
		if step.name == "discovery" {
			view := built.(*instance).acquired.RetainedView()
			if zones := view.Zones(); len(zones) != 9 {
				t.Fatalf("discovery published %d zones, want nine", len(zones))
			}
			status := view.BoilerStatus()
			if status == nil || status.State.FlowTemperatureC == nil || *status.State.FlowTemperatureC != boilerFlow {
				t.Fatalf("discovery did not publish the retained boiler flow temperature: %+v", status)
			}
		}
	}
	if pauses.Load() == 0 || elapsed.Load() == 0 {
		t.Fatal("read attempts did not use the supplied pause")
	}
}

func assertSteppedRefresh(t *testing.T, run func(context.Context, string) error, name string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), steppedRefreshWatchdog)
	defer cancel()
	if err := run(ctx, name); err != nil || ctx.Err() != nil {
		t.Fatalf("%s: %v (context: %v)", name, err, ctx.Err())
	}
}

func assertSteppedPassRequests(t *testing.T, step, firstRead string, requests []string) {
	t.Helper()
	if firstRead == "" {
		if len(requests) != 0 {
			t.Fatalf("%s sent unexpected requests: %v", step, requests)
		}
		return
	}
	if len(requests) == 0 || requests[0] != firstRead {
		t.Fatalf("%s did not start with %s: %v", step, firstRead, requests)
	}
	for _, request := range requests[1:] {
		if request == firstRead {
			t.Fatalf("%s repeated its first request %s", step, firstRead)
		}
	}
}

func assertRefreshWaitsForPause(t *testing.T, run func(context.Context, string) error, waiting <-chan time.Duration, resume chan<- struct{}) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), steppedRefreshWatchdog)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx, "boiler_fast") }()
	select {
	case d := <-waiting:
		if d != 25*time.Millisecond {
			t.Fatalf("post-read pause = %v, want 25ms", d)
		}
	case err := <-done:
		t.Fatalf("fast boiler refresh returned before pausing: %v", err)
	case <-ctx.Done():
		t.Fatal("fast boiler refresh never reached the pause")
	}
	select {
	case err := <-done:
		t.Fatalf("fast boiler refresh returned during the pause: %v", err)
	default:
	}
	close(resume)
	select {
	case err := <-done:
		if err != nil || ctx.Err() != nil {
			t.Fatalf("fast boiler refresh after resuming: %v (context: %v)", err, ctx.Err())
		}
	case <-ctx.Done():
		t.Fatal("fast boiler refresh did not return after resuming")
	}
}

func TestFactoryStartWithoutSteppedControlsPolls(t *testing.T) {
	built, session, wire := constructSteppedPassFixture(t)
	startSteppedPassFixture(t, built, session)
	select {
	case <-wire.requested:
	case <-time.After(5 * time.Second):
		t.Fatal("default Start never sent a polling request")
	}
}

func TestStopCancelsFencedRefreshStep(t *testing.T) {
	built, session, wire := constructSteppedPassFixture(t)
	steps := built.(*instance)
	steps.HoldPolling()
	startSteppedPassFixture(t, built, session)
	built.FenceWithdrawal()

	caller, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx := &refreshWaitContext{Context: caller, waiting: make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- steps.RunRefreshStep(ctx, "discovery") }()
	select {
	case <-ctx.waiting:
	case err := <-done:
		t.Fatalf("fenced refresh returned before waiting: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("fenced refresh did not start waiting")
	}
	if report := built.Stop(context.Background()); !report.Confirmed || report.Err != nil {
		t.Fatalf("stop: %+v", report)
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("fenced refresh returned %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("fenced refresh was still waiting after Stop")
	}
	if got := wire.drainRequests(); len(got) != 0 {
		t.Fatalf("fenced refresh sent requests: %v", got)
	}
}

type refreshWaitContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *refreshWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func TestStopCancelsPausedRefreshStep(t *testing.T) {
	built, session, _ := constructSteppedPassFixture(t)
	steps := built.(*instance)
	steps.HoldPolling()
	var pauseArmed atomic.Bool
	var firstPause sync.Once
	waiting := make(chan context.Context, 1)
	steps.SetPollTiming(nil, func(ctx context.Context, _ time.Duration) bool {
		if !pauseArmed.Load() {
			return true
		}
		firstPause.Do(func() { waiting <- ctx })
		<-ctx.Done()
		return false
	})
	startSteppedPassFixture(t, built, session)
	caller, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := steps.RunRefreshStep(caller, "discovery"); err != nil {
		t.Fatal(err)
	}
	pauseArmed.Store(true)
	done := make(chan error, 1)
	go func() { done <- steps.RunRefreshStep(caller, "boiler_fast") }()
	var pauseCtx context.Context
	select {
	case pauseCtx = <-waiting:
	case err := <-done:
		t.Fatalf("fast boiler refresh returned before pausing: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("fast boiler refresh did not reach the pause")
	}
	if report := built.Stop(context.Background()); !report.Confirmed || report.Err != nil {
		t.Fatalf("stop: %+v", report)
	}
	select {
	case <-done:
		if !errors.Is(pauseCtx.Err(), context.Canceled) {
			t.Fatalf("pause context after Stop: %v, want context.Canceled", pauseCtx.Err())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("fast boiler refresh was still paused after Stop")
	}
}

func constructSteppedPassFixture(t *testing.T) (semdriver.Instance, *indexedSession, *steppedPassWire) {
	t.Helper()
	return constructSteppedPassFixtureWithOptions(t, json.RawMessage(`{"state_interval":"1h"}`))
}

func constructSteppedPassFixtureWithOptions(t *testing.T, options json.RawMessage) (semdriver.Instance, *indexedSession, *steppedPassWire) {
	t.Helper()
	wire := &steppedPassWire{requested: make(chan struct{})}
	busCtx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	bus := protocol.NewBus(wire, protocol.BusConfig{Observer: protocol.BusObserverFunc(wire.observe)}, 0)
	bus.Run(busCtx)
	devices := registry.NewDeviceRegistry(nil)
	devices.Register(registry.DeviceInfo{Address: 0x08, DeviceID: "BAI"})
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{Bus: bus, Transport: wire, Registry: devices}, nil
	})
	plans, err := factory.Plan(semdriver.Config{
		Instance: "stepped", Enabled: true, Transport: json.RawMessage(`{"scan_source":49}`), Options: optionsWithoutStartupScan(t, options),
	})
	if err != nil || len(plans) != 1 {
		t.Fatalf("plan stepped fixture: %v, %v", plans, err)
	}
	plan := plans[0]
	built, err := factory.Construct(context.Background(), plan)
	if err != nil {
		t.Fatal(err)
	}
	return built, newIndexedSession(plan.Instance), wire
}

// These scripted fixtures cover admission, passive observation or acquisition.
// Their wire does not provide the replies for a startup inventory scan.
func optionsWithoutStartupScan(t *testing.T, raw json.RawMessage) json.RawMessage {
	t.Helper()
	options := map[string]json.RawMessage{}
	if len(raw) != 0 {
		if err := json.Unmarshal(raw, &options); err != nil {
			t.Fatal(err)
		}
	}
	options["scan"] = json.RawMessage("false")
	encoded, err := json.Marshal(options)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func startSteppedPassFixture(t *testing.T, built semdriver.Instance, session *indexedSession) {
	t.Helper()
	if err := built.Start(context.Background(), session); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if report := built.Stop(context.Background()); !report.Confirmed || report.Err != nil {
			t.Errorf("stop: %+v", report)
		}
	})
}

type steppedPassWire struct {
	pending, command []byte
	escaped, replied bool
	mu               sync.Mutex
	requests         []string
	requested        chan struct{}
	firstRequest     sync.Once
	// answer, when set, replaces the reply data of the requests it accepts.
	answer func(command []byte) ([]byte, bool)
}

func (w *steppedPassWire) observe(event protocol.BusEvent) error {
	if event.Kind == protocol.BusEventRequestComplete && event.HasRequest {
		frame := event.Request
		w.mu.Lock()
		w.requests = append(w.requests, fmt.Sprintf("%02x%02x:%x", frame.Primary, frame.Secondary, frame.Data))
		w.mu.Unlock()
		w.firstRequest.Do(func() { close(w.requested) })
	}
	return nil
}

func (w *steppedPassWire) drainRequests() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	requests := w.requests
	w.requests = nil
	return requests
}

func (w *steppedPassWire) StartArbitration(byte) error {
	w.pending, w.command = w.pending[:0], w.command[:0]
	w.escaped, w.replied = false, false
	return nil
}

func (*steppedPassWire) ArbitrationSendsSource() bool { return false }
func (*steppedPassWire) Close() error                 { return nil }

func (w *steppedPassWire) ReadByte() (byte, error) {
	if len(w.pending) == 0 {
		return 0, buserrors.ErrTimeout
	}
	b := w.pending[0]
	w.pending = w.pending[1:]
	return b, nil
}

func (w *steppedPassWire) Write(symbols []byte) (int, error) {
	for _, b := range symbols {
		w.pending = append(w.pending, b)
		if w.replied {
			continue
		}
		if w.escaped {
			w.escaped = false
			b += protocol.SymbolEscape
		} else if b == protocol.SymbolEscape {
			w.escaped = true
			continue
		}
		w.command = append(w.command, b)
		if len(w.command) >= 6 && len(w.command) == 6+int(w.command[4]) {
			w.replied = true
			w.reply()
		}
	}
	return len(symbols), nil
}

func (w *steppedPassWire) reply() {
	command := w.command
	// Nobody acknowledges a broadcast.
	if command[1] == protocol.AddressBroadcast {
		return
	}
	var response []byte
	switch command[3] {
	case 0x24:
		if len(command) == 12 {
			response = []byte{0, command[8], command[7], command[9], command[10], 0, 0, 0, 0}
		}
	case 0x09:
		response = []byte{0, 0}
	}
	if w.answer != nil {
		if data, ok := w.answer(command); ok {
			response = data
		}
	}
	telegram := append([]byte{byte(len(response))}, response...)
	w.pending = append(w.pending, protocol.SymbolAck)
	for _, b := range append(telegram, protocol.CRC(telegram)) {
		switch b {
		case protocol.SymbolEscape, protocol.SymbolSyn:
			w.pending = append(w.pending, protocol.SymbolEscape, b-protocol.SymbolEscape)
		default:
			w.pending = append(w.pending, b)
		}
	}
}

func TestFactorySteppedPublicViewsRequireRunningAcquisition(t *testing.T) {
	built, session, _ := constructSteppedPassFixture(t)
	stepped := built.(*instance)
	if _, _, err := stepped.SteppedPublicViews(); err == nil {
		t.Fatal("read stepped views before Start")
	}
	if err := stepped.DrainSteppedTasks(context.Background()); err == nil {
		t.Fatal("drained stepped tasks before Start")
	}
	stepped.HoldPolling()
	startSteppedPassFixture(t, built, session)
	provider, mcp, err := stepped.SteppedPublicViews()
	if err != nil || len(provider) == 0 || len(mcp) == 0 {
		t.Fatalf("running stepped views: provider=%d MCP=%d err=%v", len(provider), len(mcp), err)
	}
}
