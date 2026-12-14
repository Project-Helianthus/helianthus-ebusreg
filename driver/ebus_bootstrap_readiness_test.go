package driver

import (
	"context"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

const (
	pendingHistoryListDetail = "b503dispatcher: source not admitted: b503session: transport currently disconnected"
	lostHistoryListDetail    = "b503session: transport currently disconnected"
)

const bootstrapScanOptions = `{"broadcast_listen":true,"scan":true,"startup_source_override":49,"startup_probe_targets":[8]}`

func TestOwnedBootstrapSeparatesDiscoveryAndB503HistoryFromStartupScan(t *testing.T) {
	for _, tc := range []struct {
		name   string
		member bool
	}{
		{"energy only", false},
		{"energy and passive member", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			factory := newBootstrapFixtureFactory(t, false)
			built, stream, notices, release := startBootstrapFixture(t, factory, bootstrapScanOptions)
			const scanRequest = "31>08 0704:"
			if frames := retainedCallsFrames(built); !slices.Equal(frames, []string{scanRequest}) {
				t.Fatalf("startup scan requests = %v, want [%s]", frames, scanRequest)
			}
			if admitted := built.busAdmissionSnapshot(); admitted.state != "active" || admitted.source != 0x31 || admitted.companion != 0x36 {
				t.Fatalf("source during bootstrap = %+v", admitted)
			}
			stream.exchange(t, substrateEnergyBroadcast(), nil)
			observeBootstrapTraffic(t, stream, notices)
			assertBootstrapHistoryDown(t, built)
			assertBootstrapQuiet(t, built)
			if tc.member {
				insertBootstrapMember(t, built, stream, notices)
				assertBootstrapHistoryDown(t, built)
				assertBootstrapQuiet(t, built)
			}
			ctx := context.Background()
			if _, err := factory.ErrorsGet(string(built.key), ctx, 0x08); err != nil {
				t.Fatalf("current error slots while history is pending = %v", err)
			}
			if frames := retainedCallsFrames(built); !slices.Equal(frames, []string{"31>08 b503:0001"}) {
				t.Fatalf("pending non-history requests = %v", frames)
			}

			release()
			assertScanFinished(t, built.scanSignals, true, false)
			if tc.member {
				frames := awaitBootstrapEnrichment(t, built)
				if !slices.Contains(frames, retainedDiscoveryFirstRequest) {
					t.Fatalf("no discovery request in %d native requests", len(frames))
				}
				if got := countBootstrapRequest(frames, "31>15 0704:"); got != 1 {
					t.Fatalf("member identity probe count = %d, want 1, frames %v", got, frames)
				}
				assertBootstrapQuiet(t, built)
			} else {
				assertBootstrapQuiet(t, built)
			}
			assertReadyBootstrapHistory(t, built)
		})
	}
}

func TestOwnedBootstrapDiscardsAbandonedWork(t *testing.T) {
	for _, end := range []string{"cancel", "scan failure", "loss", "withdraw"} {
		t.Run(end, func(t *testing.T) {
			factory := newBootstrapFixtureFactory(t, false)
			options := bootstrapScanOptions
			if end == "scan failure" {
				options = `{"broadcast_listen":true,"scan":true,"startup_source_override":49}`
			}
			built, stream, notices, release := startBootstrapFixture(t, factory, options)
			retainedCallsFrames(built)
			insertBootstrapMember(t, built, stream, notices)
			assertBootstrapHistoryDown(t, built)
			assertBootstrapQuiet(t, built)
			switch end {
			case "cancel":
				stopped := make(chan semdriver.CloseReport, 1)
				go func() { stopped <- built.Stop(context.Background()) }()
				waitStartupSignal(t, built.runCtx.Done(), "instance cancellation")
				waitStartupSignal(t, built.addressTableDone, "cancelled address worker")
				release()
				select {
				case report := <-stopped:
					if report.Err != nil || !report.Confirmed {
						t.Fatalf("stop report = %+v", report)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("stop did not join the late scan")
				}
			case "scan failure":
				release()
				assertScanFinished(t, built.scanSignals, false, true)
				assertBootstrapHistoryDown(t, built)
				assertBootstrapQuiet(t, built)
			case "loss":
				built.failure.Load().report(transport.LossTriggerTransportClosed, nil)
				waitStartupSignal(t, built.TerminalFailure(), "terminal transport loss")
				waitStartupSignal(t, built.addressTableDone, "lost address worker")
				release()
				assertScanFinished(t, built.scanSignals, true, false)
				assertBootstrapHistoryDownDetail(t, built, lostHistoryListDetail)
				assertBootstrapQuiet(t, built)
			case "withdraw":
				if err := factory.Withdraw(built.key); err != nil {
					t.Fatal(err)
				}
				waitStartupSignal(t, built.addressTableDone, "withdrawn address worker")
				release()
				assertScanFinished(t, built.scanSignals, true, false)
			}
			assertSubstrateStop(t, built)
			if frames := retainedCallsFrames(built); len(frames) != 0 {
				t.Fatalf("abandoned generation sent %v", frames)
			}

			next, _, _, releaseNext := startBootstrapFixture(t, factory, bootstrapScanOptions)
			if next.key != built.key || next.scanSignals.SemanticBootstrapReady == built.scanSignals.SemanticBootstrapReady {
				t.Fatal("restart did not establish independent readiness for the same key")
			}
			retainedCallsFrames(next)
			assertBootstrapHistoryDown(t, next)
			assertBootstrapQuiet(t, next)
			releaseNext()
			assertScanFinished(t, next.scanSignals, true, false)
			assertBootstrapQuiet(t, next)
			assertReadyBootstrapHistory(t, next)
		})
	}
}

func TestLentHistoryKeepsItsAdmissionWhileLocalScanRuns(t *testing.T) {
	built, _, _, release := startBootstrapFixture(t, newBootstrapFixtureFactory(t, true), bootstrapScanOptions)
	factory, key := built.factory, string(built.key)
	ctx := context.Background()
	if got, err := factory.ErrorHistory(key, ctx, 0x08); err != nil || got.FirstActiveError == nil || *got.FirstActiveError != 42 {
		t.Fatalf("lent history with local scan pending = %+v, %v", got, err)
	}
	if frames := retainedCallsFrames(built); !slices.Equal(frames, []string{"31>08 0704:", "31>08 b503:0101"}) {
		t.Fatalf("lent requests = %v", frames)
	}
	release()
	assertScanFinished(t, built.scanSignals, true, false)
}

func TestBootstrapCoalescesPendingPassiveRefreshes(t *testing.T) {
	for _, tc := range []struct {
		name             string
		initialDiscovery bool
		wantRefreshes    int
	}{
		{"stepped", false, 1},
		{"scheduled", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			ready, done := make(chan struct{}), make(chan struct{})
			events := make(chan engine.PassiveClassifiedEvent)
			probes := make(chan byte, 4)
			refreshes := 0
			_, inserter := newATRInsertionHarness(t, defaultAddressTableConfig)
			bootstrap := ownedBootstrap{ctx: ctx, ready: ready, units: &startupUnits{}}
			go func() {
				defer close(done)
				inserter.run(ctx, events, bootstrap, tc.initialDiscovery, func() { refreshes++ }, func(addr byte) { probes <- addr })
			}()
			for _, event := range []engine.PassiveClassifiedEvent{
				atrPassiveTransactionEvent(atrBaseTime(), 0x10, 0x15, protocol.SymbolAck),
				atrPassiveTransactionEvent(atrBaseTime(), 0x10, 0x26, protocol.SymbolAck),
				{},
			} {
				select {
				case events <- event:
				case <-ctx.Done():
					t.Fatal("address worker did not consume passive events")
				}
			}
			close(ready)
			for range 3 {
				select {
				case <-probes:
				case <-ctx.Done():
					t.Fatal("missing backfill for a passive address")
				}
			}
			close(events)
			waitStartupSignal(t, done, "address worker exit")
			if refreshes != tc.wantRefreshes || len(probes) != 0 {
				t.Fatalf("refreshes=%d, want %d, extra probes=%d", refreshes, tc.wantRefreshes, len(probes))
			}
		})
	}
}

func newBootstrapFixtureFactory(t *testing.T, lent bool) *Factory {
	t.Helper()
	return NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		stream := newPassiveFixtureStream()
		t.Cleanup(func() { _ = stream.Close() })
		wire := &retainedCallsWire{reply: bootstrapFixtureReply}
		devices := registry.NewDeviceRegistry(nil)
		for _, address := range []byte{0x33, 0x38} {
			devices.Register(registry.DeviceInfo{Address: address, Manufacturer: "Synthetic"})
		}
		bus := protocol.NewBus(wire, protocol.BusConfig{}, 0)
		if lent {
			ctx, cancel := context.WithCancel(context.Background())
			bus.Run(ctx)
			t.Cleanup(func() { cancel(); <-bus.Done() })
		}
		return owner.Substrate{Bus: bus, Transport: wire, Registry: devices, PassiveTransport: stream, Lent: lent}, nil
	})
}

func bootstrapFixtureReply(frame protocol.Frame) []byte {
	switch {
	case frame.Primary == 7 && frame.Secondary == 4:
		return []byte{1, 'T', 'E', 'S', 'T', '0', 1, 0, 1, 0}
	case frame.Primary == 0xb5 && frame.Secondary == 3:
		if frame.Data[0] == 0 {
			if frame.Data[1] == 3 {
				return []byte{0xab, 1}
			}
			return make([]byte, 10)
		}
		if len(frame.Data) == 3 && frame.Data[2] == 1 {
			return []byte{1}
		}
		return []byte{0, 42, 0, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	default:
		return retainedDiscoveryReply(frame)
	}
}

func startBootstrapFixture(t *testing.T, factory *Factory, options string) (*instance, *passiveFixtureStream, <-chan byte, func()) {
	t.Helper()
	built, session := constructSubstrateFixture(t, factory, "bootstrap", `{"protocol":"tcp-plain","scan_source":49,"companion_target":54}`, options)
	built.HoldPolling()
	built.SetPollTiming(nil, func(context.Context, time.Duration) bool { return true })
	notices := make(chan byte, 32)
	if err := factory.AttachRuntimeStateObserver(built.key, func(addr byte, _ time.Time, _ string) { notices <- addr }); err != nil {
		t.Fatal(err)
	}
	held, released := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(released) })
	block := sync.OnceFunc(func() { close(held); <-released })
	if err := factory.AttachStartupScanRebuild(built.key, func() error { block(); return nil }); err != nil {
		t.Fatal(err)
	}
	if err := factory.AttachStartupUnitFailure(built.key, func(string, error) { block() }); err != nil {
		t.Fatal(err)
	}
	startSteppedPassFixture(t, built, session)
	t.Cleanup(release)
	releaseB503TestFence(t, built)
	waitStartupSignal(t, held, "startup scan held open")
	if scanSignalClosed(built.scanSignals.SemanticBootstrapReady) {
		t.Fatal("startup barrier already released")
	}
	return built, built.substrate.PassiveTransport.(*passiveFixtureStream), notices, release
}

func observeBootstrapTraffic(t *testing.T, stream *passiveFixtureStream, notices <-chan byte) {
	t.Helper()
	stream.exchange(t, protocol.Frame{Source: 0x33, Target: 0x38, Primary: 7, Secondary: 4}, []byte{0})
	receiveAdmissionEvent(t, notices, byte(0x33))
	receiveAdmissionEvent(t, notices, byte(0x38))
}

func insertBootstrapMember(t *testing.T, built *instance, stream *passiveFixtureStream, notices <-chan byte) {
	t.Helper()
	stream.exchange(t, protocol.Frame{Source: 0x10, Target: 0x15, Primary: 7, Secondary: 4}, []byte{0})
	receiveAdmissionEvent(t, notices, byte(0x10))
	receiveAdmissionEvent(t, notices, byte(0x15))
	observeBootstrapTraffic(t, stream, notices)
	table, err := built.factory.AddressTable(built.key)
	if err != nil {
		t.Fatal(err)
	}
	if slot, ok := table.Lookup(0x15); !ok || slot.DiscoverySource != "passive_observed" {
		t.Fatalf("passive member during bootstrap = %+v, present=%t", slot, ok)
	}
}

func assertBootstrapHistoryDown(t *testing.T, built *instance) {
	t.Helper()
	assertBootstrapHistoryDownDetail(t, built, pendingHistoryListDetail)
}

func assertBootstrapHistoryDownDetail(t *testing.T, built *instance, listDetail string) {
	t.Helper()
	factory, key, ctx := built.factory, string(built.key), context.Background()
	index := byte(0)
	_, err := factory.ErrorHistoryAt(key, ctx, 0x08, &index)
	_, serviceErr := factory.ServiceHistory(key, ctx, 0x08)
	for _, failure := range []*B503ReadError{err, serviceErr} {
		if failure == nil || failure.Code != "TRANSPORT_DOWN" || failure.Message != "b503mcp: TRANSPORT_DOWN" {
			t.Fatalf("pending B503 history error = %+v, want TRANSPORT_DOWN", failure)
		}
	}
	list, err := factory.ErrorsHistoryList(key, ctx, 0x08)
	if err != nil || len(list.Records) != 0 || list.Failure == nil || list.Failure.Index != 0 ||
		list.Failure.Code != "TRANSPORT_DOWN" || list.Failure.Message != listDetail {
		t.Fatalf("pending B503 history list = %+v, %v", list, err)
	}
	for _, limit := range []int{0, 17} {
		_, invalid := factory.ErrorsHistoryListWithLimit(key, ctx, 0x08, &limit)
		if invalid == nil || invalid.Code != "INVALID_ARGUMENT" || invalid.Message != "b503mcp: INVALID_ARGUMENT: limit must be between 1 and 16" {
			t.Fatalf("pending B503 history limit %d = %+v", limit, invalid)
		}
	}
}

func assertReadyBootstrapHistory(t *testing.T, built *instance) {
	t.Helper()
	factory, key, ctx := built.factory, string(built.key), context.Background()
	_, err := factory.ErrorHistory(key, ctx, 0x08)
	list, listErr := factory.ErrorsHistoryList(key, ctx, 0x08)
	if err != nil || listErr != nil || len(list.Records) != 1 || list.Records[0].Index != 0 ||
		list.Records[0].FirstActiveError == nil || *list.Records[0].FirstActiveError != 42 ||
		list.Failure == nil || list.Failure.Index != 1 || list.Failure.Code != "DECODE_FAILED" {
		t.Fatalf("ready history = %v, list = %+v, %v", err, list, listErr)
	}
	assertFactoryB503Session(t, factory, key, 0x08, "Idle", false)
	if availability, err := factory.AvailabilityAt(key, ctx, 0x08); err != nil || availability != "AVAILABLE" {
		t.Fatalf("ready capability = %q, %v", availability, err)
	}
	want := []string{"31>08 b503:0101", "31>08 b503:010100", "31>08 b503:010101", "31>08 b503:0001"}
	if got := retainedCallsFrames(built); !slices.Equal(got, want) {
		t.Fatalf("ready B503 requests = %v, want %v", got, want)
	}
}

func assertBootstrapQuiet(t *testing.T, built *instance) {
	t.Helper()
	drainRetainedCalls(t, built)
	if frames := retainedCallsFrames(built); len(frames) != 0 {
		t.Fatalf("unexpected native requests: %v", frames)
	}
}

func awaitBootstrapEnrichment(t *testing.T, built *instance) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var frames []string
	for ctx.Err() == nil {
		if err := built.DrainSteppedTasks(ctx); err != nil {
			t.Fatal(err)
		}
		frames = append(frames, retainedCallsFrames(built)...)
		if countBootstrapRequest(frames, "31>15 0704:") > 0 {
			return frames
		}
		runtime.Gosched()
	}
	t.Fatalf("no member enrichment after bootstrap, frames %v", frames)
	return nil
}

func countBootstrapRequest(frames []string, prefix string) int {
	count := 0
	for _, frame := range frames {
		if strings.HasPrefix(frame, prefix) {
			count++
		}
	}
	return count
}
