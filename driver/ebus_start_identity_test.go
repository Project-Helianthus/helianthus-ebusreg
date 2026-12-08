package driver

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	buserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/providers/vaillant"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/router"
)

func TestStartupScanReadsCompleteEbusdIdentityRows(t *testing.T) {
	scan := scanFixture(engine.TransportEbusdTCP)
	scan.cfg.TransportConfig.Dial = startupIdentityCacheDial(t,
		"ERR: failed\n15;too;short\nZZ;Vaillant;CTRL0;1234;5678\n"+
			" 15 ; Vaillant ; CTRL0 ; 1234 ; 5678 ; 00 ; ; 01 ; 02 ; 0000000000 ; 0000 ; 000000 ; N0 \n"+
			"26;Synthetic;OTHER;8765;4321\n\n")
	scan.readCached = engine.ReadEbusdScanResults

	pass := scan.preparePass(context.Background(), false)
	if pass.cacheErr != nil {
		t.Fatal(pass.cacheErr)
	}
	if want := []byte{0x15, 0x26}; !slices.Equal(pass.targets, want) {
		t.Fatalf("scan targets = %x, want %x", pass.targets, want)
	}
	registerCachedScanRows(scan.registry, pass.cache)
	assertScanRegistry(t, scan.registry, []scanInventoryEntry{
		{info: registry.DeviceInfo{
			Address: 0x15, Manufacturer: "Vaillant", DeviceID: "CTRL0", SoftwareVersion: "1234", HardwareVersion: "5678",
			SerialNumber: "00-01-02-0000000000-0000-000000-N0",
		}, addresses: []byte{0x15}},
		{info: registry.DeviceInfo{
			Address: 0x26, Manufacturer: "Synthetic", DeviceID: "OTHER", SoftwareVersion: "8765", HardwareVersion: "4321",
		}, addresses: []byte{0x26}},
	})
}

func TestStartupScanIncompleteEbusdResultDoesNotFillSerial(t *testing.T) {
	scan := scanFixture(engine.TransportEbusdTCP)
	scan.cfg.TransportConfig.Dial = startupIdentityCacheDial(t, "15;Vaillant;CTRL0;1234;5678;UNVERIFIED\n")
	scan.readCached = engine.ReadEbusdScanResults
	scan.confirm = func(_ context.Context, _, target byte) bool { return target == 0x15 }
	scan.discover = func(_ context.Context, _ registry.ScanBus, reg *registry.DeviceRegistry, _ byte, targets []byte, _ engine.TransportSourceSelectionPath, _, _ bool) ([]registry.DeviceEntry, error) {
		if len(targets) != 1 || targets[0] != 0x15 {
			t.Errorf("scan targets = %x, want 15", targets)
		}
		return []registry.DeviceEntry{reg.Register(registry.DeviceInfo{
			Address: 0x15, Manufacturer: "Vaillant", DeviceID: "CTRL0", SoftwareVersion: "1234", HardwareVersion: "5678",
		})}, nil
	}
	signals, _ := runDiscoveryFixture(t, scan, false)
	assertScanFinished(t, signals, true, false)
	entry, ok := scan.registry.LookupEntrySnapshot(0x15)
	if !ok || entry.SerialNumber != "" {
		t.Fatalf("incomplete response changed the active identity: %+v", entry)
	}
}

func startupIdentityCacheDial(t *testing.T, response string) func(context.Context, string, string, time.Duration) (net.Conn, error) {
	t.Helper()
	return func(_ context.Context, network, _ string, _ time.Duration) (net.Conn, error) {
		if network != "tcp" {
			return nil, fmt.Errorf("scan-result network = %q, want tcp", network)
		}
		conn, peer := net.Pipe()
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer func() { _ = peer.Close() }()
			command, err := bufio.NewReader(peer).ReadString('\n')
			if err != nil || command != "scan result\n" {
				t.Errorf("scan-result command = %q, %v", command, err)
				return
			}
			if _, err := io.WriteString(peer, response); err != nil {
				t.Errorf("scan-result reply: %v", err)
			}
		}()
		t.Cleanup(func() {
			_ = conn.Close()
			_ = peer.Close()
			waitStartupSignal(t, done, "scan-result pipe close")
		})
		return conn, nil
	}
}

func TestStartupScanInterfaceIdentityHasIndependentBudgetAfterSerial(t *testing.T) {
	scan := scanFixture(engine.TransportEbusdTCP)
	scan.cfg.ScanSource, scan.cfg.StartupCompanionTarget = 0x71, 0x26
	scan.cfg.ScanRequestTimeout = 0
	info := registry.DeviceInfo{Address: 0x15, Manufacturer: "Vaillant", DeviceID: "BASV0", SoftwareVersion: "0217", HardwareVersion: "8803"}
	scan.registry.Register(info)
	companion := info
	companion.Address, companion.SerialNumber = 0x26, "OTHER"
	scan.registry.Register(companion)
	var physicalCtx context.Context
	var interfaceRequests []string
	scan.bus = discoveryScanBusFunc(func(ctx context.Context, frame protocol.Frame) (*protocol.Frame, error) {
		if frame.Source != 0x71 || frame.Target != 0x15 || frame.Primary != 0xb5 {
			t.Errorf("identity probe has wrong source, target or command: %+v", frame)
		}
		deadline, bounded := ctx.Deadline()
		if remaining := time.Until(deadline); !bounded || remaining < 29*time.Second || remaining > 30*time.Second {
			t.Errorf("identity deadline = %v, want 30 second budget", deadline)
		}
		switch frame.Secondary {
		case 9:
			physicalCtx = ctx
			return nil, context.DeadlineExceeded
		case 0x24:
			if physicalCtx == nil || physicalCtx.Err() == nil || ctx.Err() != nil {
				t.Error("interface probe did not get a fresh context after physical enrichment")
			}
			entry, _ := scan.registry.LookupEntrySnapshot(info.Address)
			if entry.SerialNumber != "SYNTHETIC" {
				t.Errorf("interface probe saw serial %q, want cached serial", entry.SerialNumber)
			}
			interfaceRequests = append(interfaceRequests, fmt.Sprintf("%x", frame.Data))
			return &protocol.Frame{Data: []byte{0, 0, 0x80, 0x3f}}, nil
		default:
			t.Errorf("unexpected identity request: %+v", frame)
			return nil, buserrors.ErrNoSuchDevice
		}
	})
	scan.enrich(context.Background(), []transport.EbusdScanResult{{
		Address: info.Address, Manufacturer: info.Manufacturer, DeviceID: info.DeviceID, SerialNumber: "SYNTHETIC",
	}}, false)
	if want := []string{"000600", "000700"}; !slices.Equal(interfaceRequests, want) {
		t.Fatalf("interface requests = %v, want %v", interfaceRequests, want)
	}
}

func TestStartupScanInterfaceIdentityInheritsParentDeadline(t *testing.T) {
	scan := scanFixture(engine.TransportENS)
	scan.cfg.ScanRequestTimeout = 0
	scan.registry.Register(registry.DeviceInfo{
		Address: 0x15, Manufacturer: "Vaillant", DeviceID: "BASV0",
		SoftwareVersion: "0217", HardwareVersion: "8803", SerialNumber: "SYNTHETIC",
	})
	deadline := time.Now().Add(time.Second)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	requests := 0
	scan.bus = discoveryScanBusFunc(func(ctx context.Context, frame protocol.Frame) (*protocol.Frame, error) {
		requests++
		if got, ok := ctx.Deadline(); !ok || !got.Equal(deadline) || ctx.Err() != nil || frame.Secondary != 0x24 {
			t.Errorf("interface request lost parent budget: %v, %v, %+v", got, ctx.Err(), frame)
		}
		return &protocol.Frame{Data: []byte{0, 0, 0x80, 0x3f}}, nil
	})
	scan.enrich(ctx, nil, false)
	if requests != 2 {
		t.Fatalf("interface requests = %d, want 2", requests)
	}
}

func TestStartupScanRebuildsForEachChangedIdentityField(t *testing.T) {
	initial := registry.DeviceInfo{
		Address: 0x15, Manufacturer: "Vaillant", DeviceID: "CTRL0", SerialNumber: "SYNTHETIC",
		SoftwareVersion: "1234", HardwareVersion: "5678",
	}
	for _, test := range []struct {
		name   string
		mutate func(*registry.DeviceInfo)
	}{
		{"manufacturer", func(info *registry.DeviceInfo) { info.Manufacturer = "vaillant" }},
		{"device id", func(info *registry.DeviceInfo) { info.DeviceID = "CTRL1" }},
		{"serial", func(info *registry.DeviceInfo) { info.SerialNumber = "REPLACEMENT" }},
		{"software version", func(info *registry.DeviceInfo) { info.SoftwareVersion = "2345" }},
		{"hardware version", func(info *registry.DeviceInfo) { info.HardwareVersion = "6789" }},
		{"MAC", func(info *registry.DeviceInfo) { info.MacAddress = "02:00:00:00:00:01" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			scan := scanFixture(engine.TransportEbusdTCP)
			scan.registry = registry.NewDeviceRegistry(vaillant.Default())
			var state discoveryScanState
			rebuilds := 0
			scan.rebuild = func() { rebuilds++ }
			changed := initial
			test.mutate(&changed)
			wantRebuilds := []int{1, 1, 2, 2}
			for index, info := range []registry.DeviceInfo{initial, initial, changed, changed} {
				scan.registry.Register(info)
				scan.rebuildAfterRegistryChange(&state)
				if count := countRegistryDevices(scan.registry); count != 1 || rebuilds != wantRebuilds[index] {
					t.Fatalf("observation %d: device count = %d, rebuilds = %d, want 1 device and %d rebuilds",
						index, count, rebuilds, wantRebuilds[index])
				}
			}
		})
	}
}

func TestFactoryStartupScanRefreshesPlanesAfterSameCountRecovery(t *testing.T) {
	cached := registry.DeviceInfo{Address: 0x15, Manufacturer: "Synthetic", DeviceID: "CACHE", SoftwareVersion: "1111", HardwareVersion: "2222"}
	active := registry.DeviceInfo{
		Address: 0x15, Manufacturer: "Vaillant", DeviceID: "BASV0", SoftwareVersion: "0217", HardwareVersion: "8803",
		SerialNumber: "00-00-00-1234567890-0000-000000-N0",
	}
	routed := make(chan registry.DeviceInfo, 2)
	devices := registry.NewDeviceRegistry([]registry.PlaneProvider{startupIdentityRouteProvider{routed: routed}})
	conn, _ := newSubstrateFixtureWire(t, startupIdentityRecoveryReply(t))
	wire := transport.NewEbusdTCPTransport(conn, time.Second, time.Second)
	bus := protocol.NewBus(wire, protocol.DefaultBusConfig(), 0)
	eventRouter := router.NewBusEventRouter(bus)
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{
			Bus: bus, Transport: wire, Registry: devices, Router: eventRouter,
			RefreshRouterPlanes: func() int { return refreshRouterPlanes(devices, eventRouter) },
		}, nil
	})
	built, session := constructSubstrateFixture(t, factory, "identity-recovery",
		`{"protocol":"ebusd-tcp","network":"tcp","address":"synthetic:8888","scan_source":49}`, `{"scan":true}`)
	built.cfg.TransportConfig.Dial = startupIdentityCacheDial(t, "15;Synthetic;CACHE;1111;2222\n\n")
	built.HoldPolling()
	recovery := make(chan struct{})
	release, unblock := context.WithCancel(context.Background())
	defer unblock()
	var rebuilt []registry.DeviceInfo
	if err := factory.AttachStartupScanRebuild(built.key, func() error {
		got, present := devices.LookupEntrySnapshot(active.Address)
		info := registry.DeviceInfo{
			Address: got.PrimaryAddress, Manufacturer: got.Manufacturer, DeviceID: got.DeviceID,
			SoftwareVersion: got.SoftwareVersion, HardwareVersion: got.HardwareVersion,
			SerialNumber: got.SerialNumber, MacAddress: got.MacAddress,
		}
		if !present || countRegistryDevices(devices) != 1 || len(got.Planes) != 1 || got.Planes[0].Name() != info.DeviceID {
			t.Errorf("host rebuilt with stale registry planes: %+v", got)
		}
		rebuilt = append(rebuilt, info)
		if errs := eventRouter.HandleBroadcast(protocol.Frame{Primary: 0xfe, Secondary: 0x01}); len(errs) != 0 {
			t.Errorf("route synthetic broadcast: %v", errs)
		}
		select {
		case received := <-routed:
			if received != info {
				t.Errorf("router plane identity = %+v, host identity = %+v", received, info)
			}
		default:
			t.Error("router plane did not receive broadcast before host rebuild")
		}
		select {
		case received := <-routed:
			t.Errorf("router retained an extra plane: %+v", received)
		default:
		}
		if len(rebuilt) == 2 {
			close(recovery)
			<-release.Done()
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	startSteppedPassFixture(t, built, session)
	signals, err := factory.StartupScanSignals(built.key)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-recovery:
	case <-signals.Done:
		t.Fatal("startup completed without a same-count recovery rebuild")
	case <-time.After(5 * time.Second):
		t.Fatal("same-count recovery rebuild did not run")
	}
	if scanSignalClosed(signals.SemanticBootstrapReady) || scanSignalClosed(signals.ActiveProbePassed) || scanSignalClosed(signals.AdmissionFailed) {
		t.Error("startup released bootstrap or admission before the host rebuild returned")
	}
	unblock()
	assertScanFinished(t, signals, true, false)
	if want := []registry.DeviceInfo{cached, active}; !reflect.DeepEqual(rebuilt, want) {
		t.Fatalf("host rebuilds = %+v, want %+v", rebuilt, want)
	}
}

func startupIdentityRecoveryReply(t *testing.T) func(protocol.Frame) []byte {
	t.Helper()
	return func(frame protocol.Frame) []byte {
		if frame.Source != 0x31 || frame.Target != 0x15 {
			t.Errorf("unexpected recovery address: %+v", frame)
			return nil
		}
		switch {
		case frame.Primary == 0x07 && frame.Secondary == 0x04:
			return []byte{0xb5, 'B', 'A', 'S', 'V', '0', 0x02, 0x17, 0x88, 0x03}
		case frame.Primary == 0xb5 && frame.Secondary == 0x09 && len(frame.Data) == 1 && frame.Data[0] >= 0x24 && frame.Data[0] <= 0x27:
			chunks := [...]string{"00000012", "34567890", "00000000", "00N0"}
			data := make([]byte, 9)
			copy(data[1:], chunks[frame.Data[0]-0x24])
			return data
		case frame.Primary == 0xb5 && frame.Secondary == 0x24 && len(frame.Data) == 3:
			return []byte{0, 0, 0x80, 0x3f}
		case frame.Primary == 0xb5 && frame.Secondary == 0x24 && len(frame.Data) == 6:
			return []byte{0, frame.Data[2], frame.Data[4], frame.Data[5]}
		default:
			t.Errorf("unexpected identity recovery frame: %+v", frame)
			return nil
		}
	}
}

type startupIdentityRouteProvider struct {
	routed chan<- registry.DeviceInfo
}

func (startupIdentityRouteProvider) Name() string                   { return "synthetic" }
func (startupIdentityRouteProvider) Match(registry.DeviceInfo) bool { return true }

func (p startupIdentityRouteProvider) CreatePlanes(info registry.DeviceInfo) []registry.Plane {
	return []registry.Plane{startupIdentityRoutePlane{info: info, routed: p.routed}}
}

type startupIdentityRoutePlane struct {
	info   registry.DeviceInfo
	routed chan<- registry.DeviceInfo
}

func (p startupIdentityRoutePlane) Name() string             { return p.info.DeviceID }
func (startupIdentityRoutePlane) Methods() []registry.Method { return nil }

func (startupIdentityRoutePlane) Subscriptions() []router.Subscription {
	return []router.Subscription{{Primary: 0xfe, Secondary: 0x01}}
}

func (p startupIdentityRoutePlane) OnBroadcast(protocol.Frame) error {
	select {
	case p.routed <- p.info:
		return nil
	default:
		return fmt.Errorf("unexpected extra router plane")
	}
}

func (startupIdentityRoutePlane) BuildRequest(registry.Method, map[string]any) (protocol.Frame, error) {
	return protocol.Frame{}, buserrors.ErrInvalidPayload
}

func (startupIdentityRoutePlane) DecodeResponse(registry.Method, protocol.Frame, map[string]any) (any, error) {
	return nil, buserrors.ErrInvalidPayload
}
