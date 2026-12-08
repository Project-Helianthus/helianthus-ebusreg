package driver

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	buserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/router"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestPostBootstrapIdentityRetryKeepsFirstCacheTarget(t *testing.T) {
	scan := scanFixture(engine.TransportEbusdTCP)
	state := new(discoveryScanState)
	scan.rememberIdentityRetry(state, []engine.TransportConfig{scan.cfg.TransportConfig})
	if state.identityRetryCandidates != nil {
		t.Fatal("an empty registry queued an identity retry")
	}
	scan.registry.Register(registry.DeviceInfo{Address: 0x08, Manufacturer: "vAiLlAnT", DeviceID: "HEAT0"})
	candidates := []engine.TransportConfig{scan.cfg.TransportConfig}
	scan.rememberIdentityRetry(state, candidates)
	candidates[0].Address = "another-synthetic-target"
	scan.rememberIdentityRetry(state, candidates)
	if state.delayedIdentityScheduled || len(state.identityRetryCandidates) != 1 ||
		state.identityRetryCandidates[0].Address != scan.cfg.TransportConfig.Address {
		t.Fatalf("startup retry scheduled early or lost first cache target: %+v", state)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		scan.delayed.Wait()
	}()
	signals := newScanSignalSet()
	signals.resolveAdmission(false)
	path, _ := engine.ResolveSourceSelectionPath(scan.cfg.TransportConfig.Protocol)
	scan.startPostBootstrapWork(ctx, signals.AdmissionFailed, state, path)
	if !state.delayedIdentityScheduled {
		t.Fatal("bootstrap did not schedule missing identity retry")
	}
}

func TestPostBootstrapWorkDoesNotRetryFailedAdmission(t *testing.T) {
	scan := scanFixture(engine.TransportENS)
	scan.registry.Register(registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant"})
	state := new(discoveryScanState)
	scan.rememberIdentityRetry(state, nil)
	if state.identityRetryCandidates == nil {
		t.Fatal("missing serial without a cache target did not queue a retry")
	}
	signals := newScanSignalSet()
	signals.resolveAdmission(false)
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		scan.delayed.Wait()
	}()
	scan.startPostBootstrapWork(ctx, signals.AdmissionFailed, state, engine.TransportSourceSelectionCapable)
	if state.delayedIdentityScheduled {
		t.Fatal("failed admission scheduled identity traffic")
	}
}

func TestPostBootstrapIdentityRetryPersistsMissingSerial(t *testing.T) {
	if delayedIdentityRetryDelay < time.Minute {
		t.Fatal("delayed identity retry overlaps startup priming")
	}
	scan := scanFixture(engine.TransportENS)
	info := registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant", DeviceID: "HEAT0", SoftwareVersion: "1234", HardwareVersion: "5678"}
	scan.registry.Register(info)
	var requests []byte
	scan.bus = discoveryScanBusFunc(func(_ context.Context, frame protocol.Frame) (*protocol.Frame, error) {
		if frame.Source != scan.cfg.ScanSource || frame.Target != info.Address || frame.Primary != 0xb5 || frame.Secondary != 9 || len(frame.Data) != 1 {
			t.Fatalf("unexpected serial request: %+v", frame)
		}
		selector := frame.Data[0]
		requests = append(requests, selector)
		chunks := [...]string{"00000012", "34567890", "00000000", "00N0"}
		index := int(selector) - 0x24
		if index < 0 || index >= len(chunks) {
			t.Fatalf("unexpected serial selector %02x", selector)
		}
		data := make([]byte, 9)
		copy(data[1:], chunks[index])
		return &protocol.Frame{Data: data}, nil
	})
	const serial = "00-00-00-1234567890-0000-000000-N0"
	rebuilds := 0
	scan.rebuild = func() {
		rebuilds++
		entry, ok := scan.registry.LookupEntrySnapshot(info.Address)
		if !ok || entry.SerialNumber != serial {
			t.Fatalf("rebuild saw identity %+v, want serial %q", entry, serial)
		}
	}
	scan.retryIdentity(context.Background(), nil, time.Millisecond)
	if want := []byte{0x24, 0x25, 0x26, 0x27}; !slices.Equal(requests, want) || rebuilds != 1 {
		t.Fatalf("serial requests = %x, rebuilds = %d, want %x and one rebuild", requests, rebuilds, want)
	}
}

func TestThrottledScanBusWaitsBeforeEachProbeAndHonorsCancellation(t *testing.T) {
	const requestTimeout = time.Second
	var sent []time.Time
	bus := throttledScanBus{
		delay: backgroundScanThrottle,
		bus: &timeoutBus{timeout: requestTimeout, bus: discoveryScanBusFunc(func(ctx context.Context, _ protocol.Frame) (*protocol.Frame, error) {
			now := time.Now()
			deadline, ok := ctx.Deadline()
			if !ok || deadline.Sub(now) <= requestTimeout-backgroundScanThrottle || deadline.Sub(now) > requestTimeout {
				t.Errorf("request deadline remaining = %v, want timeout to start after pacing", deadline.Sub(now))
			}
			sent = append(sent, now)
			return nil, buserrors.ErrNoSuchDevice
		})},
	}
	started := time.Now()
	for range 2 {
		if _, err := bus.Send(context.Background(), protocol.Frame{}); !errors.Is(err, buserrors.ErrNoSuchDevice) {
			t.Fatalf("send error = %v", err)
		}
	}
	if sent[0].Sub(started) < backgroundScanThrottle || sent[1].Sub(sent[0]) < backgroundScanThrottle {
		t.Fatalf("probe spacing = %v, %v, want at least %v each", sent[0].Sub(started), sent[1].Sub(sent[0]), backgroundScanThrottle)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	if _, err := bus.Send(ctx, protocol.Frame{}); !errors.Is(err, context.DeadlineExceeded) || len(sent) != 2 {
		t.Fatalf("paced send after cancellation = %v with %d probes sent", err, len(sent))
	}
}

func TestBackgroundScanRegistersInventoryAndAliasesBeforeRebuild(t *testing.T) {
	if backgroundScanInitialDelay != 5*time.Minute || backgroundScanInterval != 2*time.Hour || backgroundScanThrottle != 200*time.Millisecond {
		t.Fatal("background scan changed its initial delay, cadence or probe pacing")
	}
	scan := scanFixture(engine.TransportEbusdTCP)
	path, _ := engine.ResolveSourceSelectionPath(scan.cfg.TransportConfig.Protocol)
	scan.discover = startupScanWithFullRangeGuard
	scan.source.probeTargets = []byte{0x08, 0x26}
	scan.cfg.ScanRequestTimeout = 100 * time.Millisecond
	previous := time.Now()
	var targets []byte
	scan.bus = discoveryScanBusFunc(func(ctx context.Context, frame protocol.Frame) (*protocol.Frame, error) {
		now := time.Now()
		if gap := now.Sub(previous); gap < 200*time.Millisecond {
			t.Errorf("unpaced background probe after %v", gap)
		}
		previous = now
		if deadline, ok := ctx.Deadline(); !ok || ctx.Err() != nil || deadline.Sub(now) > scan.cfg.ScanRequestTimeout {
			t.Errorf("background probe lost its request timeout: %v", deadline)
		}
		targets = append(targets, frame.Target)
		if frame.Source != scan.cfg.ScanSource || frame.Primary != 7 || frame.Secondary != 4 {
			t.Errorf("unexpected background request: %+v", frame)
		}
		if frame.Target == 0x08 {
			return &protocol.Frame{Source: frame.Target, Target: frame.Source, Primary: frame.Primary, Secondary: frame.Secondary,
				Data: []byte{1, 'H', 'E', 'A', 'T', '0', 0x12, 0x34, 0x56, 0x78}}, nil
		}
		if frame.Target != 0x26 {
			t.Errorf("unexpected background target: %02x", frame.Target)
		}
		return nil, buserrors.ErrNoSuchDevice
	})
	rebuilds := 0
	scan.rebuild = func() {
		rebuilds++
		entry, ok := scan.registry.LookupEntrySnapshot(0x03)
		if !ok || entry.DeviceID != "HEAT0" || !slices.Contains(entry.Addresses, byte(0x08)) {
			t.Fatalf("rebuild did not see discovered device and companion: %+v", entry)
		}
	}
	scan.runBackgroundFullScan(context.Background(), path)
	if rebuilds != 1 || countRegistryDevices(scan.registry) != 1 || !slices.Equal(targets, scan.source.probeTargets) {
		t.Fatalf("background scan produced %d rebuilds, %d devices and targets %x, want one each with targets %x",
			rebuilds, countRegistryDevices(scan.registry), targets, scan.source.probeTargets)
	}
}

func TestBackgroundScanRefreshesInterfaceIdentityAtSameDeviceCount(t *testing.T) {
	scan := scanFixture(engine.TransportENS)
	scan.cfg.ScanSource, scan.cfg.StartupCompanionTarget = 0x71, 0x26
	scan.cfg.ScanRequestTimeout = time.Millisecond
	scan.source.probeTargets = []byte{0x15, 0x26, 0x71}
	scan.registry.Register(registry.DeviceInfo{
		Address: 0x15, Manufacturer: "Vaillant", DeviceID: "BASV0", SoftwareVersion: "0217", HardwareVersion: "8803",
	})
	path, _ := engine.ResolveSourceSelectionPath(scan.cfg.TransportConfig.Protocol)
	scan.discover = func(_ context.Context, _ registry.ScanBus, reg *registry.DeviceRegistry, source byte, targets []byte, gotPath engine.TransportSourceSelectionPath, _, _ bool) ([]registry.DeviceEntry, error) {
		if reg != scan.registry || source != 0x71 || !slices.Equal(targets, []byte{0x15}) || gotPath != path {
			t.Fatal("background scan lost its instance registry, source or directed target")
		}
		return nil, nil
	}
	var selectors []byte
	scan.bus = discoveryScanBusFunc(func(ctx context.Context, frame protocol.Frame) (*protocol.Frame, error) {
		deadline, bounded := ctx.Deadline()
		if !bounded || time.Until(deadline) > scan.cfg.ScanRequestTimeout {
			t.Errorf("background interface enrichment deadline = %v", deadline)
		}
		if frame.Source != 0x71 || frame.Target != 0x15 || frame.Primary != 0xb5 || frame.Secondary != 0x24 || len(frame.Data) != 3 {
			t.Fatalf("unexpected interface request or serial retry: %+v", frame)
		}
		selectors = append(selectors, frame.Data[1])
		return &protocol.Frame{Data: []byte{0, 0, 0x80, 0x3f}}, nil
	})
	scan.rebuild = func() { t.Error("unchanged inventory caused a rebuild") }
	scan.runBackgroundFullScan(context.Background(), path)
	if want := []byte{0x06, 0x07}; !slices.Equal(selectors, want) || countRegistryDevices(scan.registry) != 1 {
		t.Fatalf("background interface selectors = %x, want %x at the same device count", selectors, want)
	}
}

func TestBackgroundScanRefreshesPlanesAfterIdentityChange(t *testing.T) {
	qualified := registry.DeviceInfo{Address: 0xf1, Manufacturer: "Vaillant", DeviceID: "NETX3", SerialNumber: "SYNTHETIC"}
	missingSerial := qualified
	missingSerial.SerialNumber = ""
	oldModel := missingSerial
	oldModel.DeviceID = "NETX0"
	knownCompanion := qualified
	knownCompanion.Address = 0xf6
	for _, test := range []struct {
		name    string
		initial []registry.DeviceInfo
		learned registry.DeviceInfo
	}{
		{"serial completion", []registry.DeviceInfo{missingSerial}, qualified},
		{"model correction", []registry.DeviceInfo{oldModel}, missingSerial},
		{"identity merge", []registry.DeviceInfo{{Address: 0xf1}, knownCompanion}, qualified},
	} {
		t.Run(test.name, func(t *testing.T) {
			scan := scanFixture(engine.TransportEbusdTCP)
			routed := make(chan registry.DeviceInfo, 1)
			scan.registry = registry.NewDeviceRegistry([]registry.PlaneProvider{startupIdentityRouteProvider{routed: routed}})
			for _, info := range test.initial {
				scan.registry.Register(info)
			}
			if len(test.initial) == 1 {
				if err := scan.registry.AliasAddresses(0xf1, 0xf6); err != nil {
					t.Fatal(err)
				}
			}
			eventRouter := router.NewBusEventRouter(nil)
			refreshRouterPlanes(scan.registry, eventRouter)
			learned := test.learned
			scan.discover = func(_ context.Context, _ registry.ScanBus, reg *registry.DeviceRegistry, _ byte, _ []byte, _ engine.TransportSourceSelectionPath, _, _ bool) ([]registry.DeviceEntry, error) {
				return []registry.DeviceEntry{reg.Register(learned)}, nil
			}
			rebuilds := 0
			scan.rebuild = func() {
				rebuilds++
				refreshRouterPlanes(scan.registry, eventRouter)
				got, found := scan.registry.LookupEntrySnapshot(learned.Address)
				if !found || got.DeviceID != learned.DeviceID || got.SerialNumber != learned.SerialNumber || countRegistryDevices(scan.registry) != 1 {
					t.Fatalf("host rebuilt before the corrected identity was registered: %+v", got)
				}
			}
			path, _ := engine.ResolveSourceSelectionPath(scan.cfg.TransportConfig.Protocol)
			scan.runBackgroundFullScan(context.Background(), path)
			if errs := eventRouter.HandleBroadcast(protocol.Frame{Primary: 0xfe, Secondary: 0x01}); len(errs) != 0 {
				t.Fatalf("broadcast routing failed: %v", errs)
			}
			select {
			case got := <-routed:
				if got.DeviceID != learned.DeviceID || got.SerialNumber != learned.SerialNumber {
					t.Errorf("router plane identity = %+v, want device ID %q and serial %q", got, learned.DeviceID, learned.SerialNumber)
				}
			default:
				t.Error("refreshed plane did not receive the broadcast")
			}
			if rebuilds != 1 {
				t.Fatalf("identity change caused %d rebuilds, want 1", rebuilds)
			}
			scan.runBackgroundFullScan(context.Background(), path)
			if rebuilds != 1 {
				t.Fatalf("repeated discovery raised rebuild count to %d, want 1", rebuilds)
			}
		})
	}
}

func TestBackgroundScanUsesFullRangeOnlyWhenTransportPermits(t *testing.T) {
	for _, kind := range []engine.TransportProtocol{engine.TransportEbusdTCP, engine.TransportENS} {
		scan := scanFixture(kind)
		path, _ := engine.ResolveSourceSelectionPath(kind)
		called := false
		scan.discover = func(_ context.Context, _ registry.ScanBus, _ *registry.DeviceRegistry, _ byte, targets []byte, _ engine.TransportSourceSelectionPath, _, _ bool) ([]registry.DeviceEntry, error) {
			called = true
			if len(targets) != 0 {
				t.Fatalf("full-range scan was restricted to %x", targets)
			}
			return nil, nil
		}
		scan.runBackgroundFullScan(context.Background(), path)
		if called != (kind == engine.TransportEbusdTCP) {
			t.Errorf("transport %s full-range scan called = %v", kind, called)
		}
	}
}

func TestBackgroundScanRepeatsUntilInstanceStopJoinsIt(t *testing.T) {
	factory := newFactoryScanFixture(t)
	built, session := constructFactoryScanFixture(t, factory, "background-scan", `{"scan":false}`)
	if err := built.Start(context.Background(), session); err != nil {
		t.Fatal(err)
	}
	blocked, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(func() {
		unblock()
		assertSubstrateStop(t, built)
	})

	scan := scanFixture(engine.TransportEbusdTCP)
	scan.delayed = &built.scanDelayed
	scan.registry = built.substrate.Registry
	path, _ := engine.ResolveSourceSelectionPath(scan.cfg.TransportConfig.Protocol)
	passes := 0
	scan.discover = func(ctx context.Context, _ registry.ScanBus, _ *registry.DeviceRegistry, _ byte, _ []byte, _ engine.TransportSourceSelectionPath, _, _ bool) ([]registry.DeviceEntry, error) {
		passes++
		if passes == 2 {
			close(blocked)
			<-ctx.Done()
			<-release
		}
		return nil, ctx.Err()
	}
	scan.startBackgroundScan(built.runCtx, path, time.Millisecond, time.Millisecond)
	waitStartupSignal(t, blocked, "second background pass")
	stopped := make(chan semdriver.CloseReport, 1)
	go func() { stopped <- built.Stop(context.Background()) }()
	waitStartupSignal(t, built.runCtx.Done(), "instance cancellation")
	select {
	case <-stopped:
		t.Fatal("Stop returned while the background scan was in flight")
	default:
	}
	unblock()
	select {
	case report := <-stopped:
		if !report.Confirmed || report.Err != nil || passes != 2 {
			t.Fatalf("Stop = %+v after %d passes, want confirmed after two passes", report, passes)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not join the background scan")
	}
}
