package driver

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	buserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/productids"
)

type discoveryScanBusFunc func(context.Context, protocol.Frame) (*protocol.Frame, error)

func (f discoveryScanBusFunc) Send(ctx context.Context, frame protocol.Frame) (*protocol.Frame, error) {
	return f(ctx, frame)
}

func scanUnavailable(context.Context, protocol.Frame) (*protocol.Frame, error) {
	return nil, buserrors.ErrNoSuchDevice
}

func unexpectedScanSend(context.Context, protocol.Frame) (*protocol.Frame, error) {
	panic("unexpected active request")
}

func scanFixture(kind engine.TransportProtocol) discoveryScan {
	return discoveryScan{
		cfg: owner.Config{ScanSource: 0x31, ScanRequestTimeout: time.Second, TransportConfig: engine.TransportConfig{
			Protocol: kind, Network: "tcp", Address: "synthetic",
		}},
		options:  discoveryScanOptions{enabled: true, interval: time.Millisecond, timeout: time.Second},
		registry: registry.NewDeviceRegistry(nil),
		bus:      discoveryScanBusFunc(scanUnavailable),
		rebuild:  new(scanTestEvents).rebuild,
		confirm:  func(context.Context, byte, byte) bool { return false },
		delayed:  new(sync.WaitGroup),
	}
}

func runDiscoveryFixture(t *testing.T, scan discoveryScan, passiveSupported bool) (StartupScanSignals, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	signals := scan.start(ctx, passiveSupported)
	t.Cleanup(func() {
		cancel()
		waitStartupSignal(t, signals.Done, "loop exit")
		scan.delayed.Wait()
	})
	return signals, cancel
}

func waitStartupSignal(t *testing.T, signal <-chan struct{}, name string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s was not signaled", name)
	}
}

func scanSignalClosed(signal <-chan struct{}) bool {
	select {
	case <-signal:
		return true
	default:
		return false
	}
}

func assertScanFinished(t *testing.T, signals StartupScanSignals, passed, failed bool) {
	t.Helper()
	waitStartupSignal(t, signals.Done, "scan completion")
	if !scanSignalClosed(signals.FirstPassDone) || !scanSignalClosed(signals.SemanticBootstrapReady) ||
		scanSignalClosed(signals.ActiveProbePassed) != passed || scanSignalClosed(signals.AdmissionFailed) != failed {
		t.Fatalf("scan signals: first=%v bootstrap=%v passed=%v failed=%v; want first, bootstrap, passed=%v failed=%v",
			scanSignalClosed(signals.FirstPassDone), scanSignalClosed(signals.SemanticBootstrapReady),
			scanSignalClosed(signals.ActiveProbePassed), scanSignalClosed(signals.AdmissionFailed), passed, failed)
	}
}

func TestStartupScanOptionsDefaultsAndOverrides(t *testing.T) {
	for _, test := range []struct {
		options string
		want    discoveryScanOptions
	}{
		{options: "{}", want: discoveryScanOptions{enabled: true, timeout: 3 * time.Minute, interval: 30 * time.Second}},
		{options: `{"scan":false,"scan_timeout":"0s","scan_interval":"0s"}`, want: discoveryScanOptions{explicit: true}},
		{options: `{"scan":true,"scan_timeout":"1m","scan_interval":"2s"}`, want: discoveryScanOptions{
			enabled: true, explicit: true, timeout: time.Minute, interval: 2 * time.Second,
		}},
	} {
		got, err := decodeOwnerConfig(nil, []byte(test.options))
		if err != nil || got.discoveryScan != test.want {
			t.Fatalf("decode %s: %+v, %v; want %+v", test.options, got.discoveryScan, err, test.want)
		}
	}
	for _, options := range []string{`{"scan":"true"}`, `{"scan_interval":5}`, `{"scan_timeout":"bad"}`, `{"scan_unknown":true}`} {
		if _, err := decodeOwnerConfig(nil, []byte(options)); err == nil {
			t.Errorf("accepted invalid options %s", options)
		}
	}
}

func TestStartupScanDisabledAndUnboundedSignals(t *testing.T) {
	override := byte(0x71)
	for _, test := range []struct {
		name     string
		kind     engine.TransportProtocol
		override *byte
		passed   bool
	}{
		{"static", engine.TransportEbusdTCP, nil, true},
		{"direct", engine.TransportAdapterDirect, nil, false},
		{"explicit", engine.TransportENH, &override, true},
	} {
		scan := scanFixture(test.kind)
		scan.options.enabled, scan.source.override = false, test.override
		scan.bus = discoveryScanBusFunc(unexpectedScanSend)
		signals := scan.start(context.Background(), false)
		if !scanSignalClosed(signals.Done) {
			t.Fatal("disabled scan did not finish synchronously")
		}
		assertScanFinished(t, signals, test.passed, !test.passed)
	}

	unbounded := scanFixture(engine.TransportENH)
	unbounded.bus = discoveryScanBusFunc(unexpectedScanSend)
	signals, _ := runDiscoveryFixture(t, unbounded, true)
	assertScanFinished(t, signals, false, true)
}

func TestStartupScanProxyAutoUsesStartupSourceWithOrWithoutBroadcast(t *testing.T) {
	for _, broadcast := range []bool{false, true} {
		scan := scanFixture(engine.TransportENS)
		scan.cfg.ScanSource, scan.cfg.BroadcastListen, scan.source.auto = 0, broadcast, true
		scan.source.probeTargets = []byte{0x08}
		scan.options.interval = time.Hour
		sources := make(chan byte, 1)
		scan.bus = discoveryScanBusFunc(func(_ context.Context, frame protocol.Frame) (*protocol.Frame, error) {
			sources <- frame.Source
			return nil, buserrors.ErrNoSuchDevice
		})
		signals, cancel := runDiscoveryFixture(t, scan, true)
		waitStartupSignal(t, signals.FirstPassDone, "first pass")
		if got := <-sources; got != proxyObserveFirstStartupSource {
			t.Fatalf("source = %02x, want %02x", got, proxyObserveFirstStartupSource)
		}
		cancel()
		assertScanFinished(t, signals, false, false)
	}
}

func TestStartupScanFirstPassPrecedesEnrichmentAndAdmission(t *testing.T) {
	scan := scanFixture(engine.TransportENS)
	scan.cfg.ScanSource, scan.cfg.StartupCompanionTarget = 0x7f, 0x84
	scan.source.probeTargets = []byte{0x15, 0x84}
	info := registry.DeviceInfo{Address: 0x15, Manufacturer: "Vaillant", DeviceID: "CTRL0", SoftwareVersion: "1", HardwareVersion: "2"}
	var events scanTestEvents
	enriching, proceed := make(chan struct{}), make(chan struct{})
	scan.discover = func(_ context.Context, _ registry.ScanBus, reg *registry.DeviceRegistry, source byte, targets []byte, _ engine.TransportSourceSelectionPath, _, _ bool) ([]registry.DeviceEntry, error) {
		if source != 0x7f || !slices.Equal(targets, []byte{0x15}) {
			t.Errorf("probe source=%02x targets=%x", source, targets)
		}
		events = append(events, "directed")
		return []registry.DeviceEntry{reg.Register(info)}, nil
	}
	scan.bus = discoveryScanBusFunc(func(ctx context.Context, frame protocol.Frame) (*protocol.Frame, error) {
		if frame.Primary == 0xb5 && frame.Secondary == 0x09 {
			events = append(events, "physical")
			close(enriching)
			select {
			case <-proceed:
			case <-ctx.Done():
			}
		} else if frame.Primary == 0xb5 && frame.Secondary == 0x24 {
			events = append(events, fmt.Sprintf("interface %x", frame.Data))
			if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > scan.cfg.ScanRequestTimeout {
				t.Errorf("interface request still lacks its request deadline: %v", deadline)
			}
			return &protocol.Frame{Data: []byte{0, 0, 0x80, 0x3f}}, nil
		}
		return nil, buserrors.ErrNoSuchDevice
	})
	scan.rebuild = events.rebuild
	scan.confirm = func(ctx context.Context, source, target byte) bool {
		events = append(events, "confirm")
		if ctx.Err() != nil || source != 0x7f || target != 0x15 {
			t.Errorf("root confirmation: source=%02x target=%02x err=%v", source, target, ctx.Err())
		}
		return false
	}
	signals, _ := runDiscoveryFixture(t, scan, false)
	waitStartupSignal(t, enriching, "physical enrichment")
	if !scanSignalClosed(signals.FirstPassDone) || scanSignalClosed(signals.SemanticBootstrapReady) || scanSignalClosed(signals.ActiveProbePassed) {
		t.Error("active first pass must precede enrichment and admission")
	}
	close(proceed)
	assertScanFinished(t, signals, true, false)
	want := []string{"directed", "physical", "interface 000600", "interface 000700", "rebuild", "confirm"}
	if !slices.Equal(events, want) {
		t.Fatalf("startup sequence = %v; want %v", events, want)
	}
	assertScanRegistry(t, scan.registry, []scanInventoryEntry{{info: info, addresses: []byte{0x15, 0x10}}})
}

type scanTestEvents []string

func (events *scanTestEvents) rebuild() {
	*events = append(*events, "rebuild")
}

type scanInventoryEntry struct {
	info      registry.DeviceInfo
	addresses []byte
}

func assertScanRegistry(t *testing.T, reg *registry.DeviceRegistry, want []scanInventoryEntry) {
	t.Helper()
	var got []scanInventoryEntry
	reg.IterateSnapshots(func(device registry.DeviceEntrySnapshot) bool {
		target, ok := device.AddressByRole(registry.SlotRoleSlave)
		if !ok {
			target = device.PrimaryAddress
		}
		got = append(got, scanInventoryEntry{info: registry.DeviceInfo{
			Address: target, Manufacturer: device.Manufacturer, DeviceID: device.DeviceID, SerialNumber: device.SerialNumber,
			MacAddress: device.MacAddress, SoftwareVersion: device.SoftwareVersion, HardwareVersion: device.HardwareVersion,
		}, addresses: device.Addresses})
		return true
	})
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("registry = %#v; want %#v", got, want)
	}
}

func TestStartupScanCachedPreloadAndFullRangeRecovery(t *testing.T) {
	boiler := transport.EbusdScanResult{Address: 0x08, Manufacturer: "Vaillant", DeviceID: "HEAT0", SoftwareVersion: "1234", HardwareVersion: "5678"}
	control := registry.DeviceInfo{Address: 0x15, Manufacturer: "Vaillant", DeviceID: "CTRL0", SoftwareVersion: "1024", HardwareVersion: "2048"}
	for _, test := range []struct {
		name         string
		configured   []byte
		preloadRoot  bool
		lateSuccess  bool
		wantTargets  [][]byte
		wantReads    int
		wantRebuilds int
	}{
		{"recovery finds root", nil, false, false, [][]byte{nil}, 2, 2},
		{"coherent preload", nil, true, false, nil, 1, 1},
		{"coherent preload with configured targets", []byte{0x26}, true, false, nil, 1, 1},
		{"failed recovery then restricted success", nil, false, true, [][]byte{nil, {0x08}}, 3, 2},
	} {
		scan := scanFixture(engine.TransportEbusdTCP)
		scan.source.probeTargets = test.configured
		var reads int
		var rebuilds scanTestEvents
		var targetsSeen [][]byte
		scan.readCached = func(ctx context.Context, cfg engine.TransportConfig) ([]transport.EbusdScanResult, error) {
			if cfg.Protocol != engine.TransportEbusdTCP || cfg.Network != "tcp" || cfg.Address != "synthetic" || ctx.Err() != nil {
				t.Errorf("cached scan config or context changed: %+v, %v", cfg, ctx.Err())
			}
			reads++
			if test.preloadRoot {
				return []transport.EbusdScanResult{{
					Address: control.Address, Manufacturer: control.Manufacturer, DeviceID: control.DeviceID,
					SoftwareVersion: control.SoftwareVersion, HardwareVersion: control.HardwareVersion,
				}}, nil
			}
			return []transport.EbusdScanResult{boiler}, nil
		}
		scan.discover = func(ctx context.Context, _ registry.ScanBus, reg *registry.DeviceRegistry, _ byte, targets []byte, _ engine.TransportSourceSelectionPath, _, _ bool) ([]registry.DeviceEntry, error) {
			if ctx.Err() != nil {
				t.Errorf("pass used canceled context: %v", ctx.Err())
			}
			targetsSeen = append(targetsSeen, slices.Clone(targets))
			if test.lateSuccess && len(targetsSeen) == 1 {
				return nil, nil
			}
			return []registry.DeviceEntry{reg.Register(control)}, nil
		}
		scan.rebuild = rebuilds.rebuild
		scan.confirm = func(ctx context.Context, _ byte, target byte) bool {
			if ctx.Err() != nil {
				t.Errorf("root used canceled pass context: %v", ctx.Err())
			}
			return target == control.Address
		}
		signals, _ := runDiscoveryFixture(t, scan, false)
		assertScanFinished(t, signals, true, false)
		if reads != test.wantReads || len(rebuilds) != test.wantRebuilds || !reflect.DeepEqual(targetsSeen, test.wantTargets) {
			t.Fatalf("reads=%d rebuilds=%d active targets=%x; want %d, %d, %x", reads, len(rebuilds), targetsSeen, test.wantReads, test.wantRebuilds, test.wantTargets)
		}
		assertCacheRecoveryRegistry(t, scan.registry, boiler, control, test.preloadRoot)
	}
}

func assertCacheRecoveryRegistry(t *testing.T, reg *registry.DeviceRegistry, boiler transport.EbusdScanResult, control registry.DeviceInfo, preloadRoot bool) {
	t.Helper()
	want := []scanInventoryEntry{{info: control, addresses: []byte{0x15}}}
	if !preloadRoot {
		want[0].addresses = []byte{0x15, 0x10}
		want = append([]scanInventoryEntry{{info: registry.DeviceInfo{
			Address: boiler.Address, Manufacturer: boiler.Manufacturer, DeviceID: boiler.DeviceID,
			SoftwareVersion: boiler.SoftwareVersion, HardwareVersion: boiler.HardwareVersion,
		}, addresses: []byte{0x08}}}, want...)
	}
	assertScanRegistry(t, reg, want)
}

func TestStartupScanNonVaillantPreloadRequiresAnActivePass(t *testing.T) {
	scan := scanFixture(engine.TransportEbusdTCP)
	row := transport.EbusdScanResult{Address: 0x08, Manufacturer: "Synthetic", DeviceID: "DEV08"}
	reads, sends := 0, 0
	conn, peer := net.Pipe()
	defer func() {
		if err := errors.Join(conn.Close(), peer.Close()); err != nil {
			t.Errorf("close cached scan pipe: %v", err)
		}
	}()
	replied := make(chan error, 1)
	go func() {
		command, err := bufio.NewReader(peer).ReadString('\n')
		if err == nil && command != "scan result\n" {
			err = fmt.Errorf("unexpected command %q", command)
		}
		if err == nil {
			_, err = fmt.Fprint(peer, "08;Synthetic;DEV08;1234;5678\n\n")
		}
		replied <- err
	}()
	scan.cfg.TransportConfig.Dial = func(context.Context, string, string, time.Duration) (net.Conn, error) {
		reads++
		if reads > 1 {
			return nil, errors.New("cached command was issued again")
		}
		return conn, nil
	}
	scan.readCached = engine.ReadEbusdScanResults
	scan.discover = func(ctx context.Context, _ registry.ScanBus, reg *registry.DeviceRegistry, _ byte, targets []byte, _ engine.TransportSourceSelectionPath, _, _ bool) ([]registry.DeviceEntry, error) {
		sends++
		entry, found := reg.Lookup(row.Address)
		if ctx.Err() != nil || !slices.Equal(targets, []byte{row.Address}) || !found {
			t.Errorf("preload active pass: targets=%x found=%v err=%v", targets, found, ctx.Err())
		}
		return []registry.DeviceEntry{entry}, nil
	}
	signals, _ := runDiscoveryFixture(t, scan, false)
	assertScanFinished(t, signals, true, false)
	if reads != 1 || sends != 1 {
		t.Fatalf("cached reads=%d active passes=%d; want one each", reads, sends)
	}
	if err := <-replied; err != nil {
		t.Fatal(err)
	}
	assertScanRegistry(t, scan.registry, []scanInventoryEntry{{
		info: registry.DeviceInfo{Address: row.Address, Manufacturer: row.Manufacturer, DeviceID: row.DeviceID,
			SoftwareVersion: "1234", HardwareVersion: "5678"}, addresses: []byte{0x08, 0x03},
	}})
}

func TestStartupScanPartialCacheFallsBackAfterTimeout(t *testing.T) {
	scan := scanFixture(engine.TransportEbusdTCP)
	row := transport.EbusdScanResult{Address: 0x15, Manufacturer: "Vaillant", DeviceID: "CTRL0"}
	reads, physical := 0, 0
	var rebuilds scanTestEvents
	scan.readCached = func(context.Context, engine.TransportConfig) ([]transport.EbusdScanResult, error) {
		reads++
		return []transport.EbusdScanResult{row}, errors.New("incomplete command reply")
	}
	scan.discover = func(ctx context.Context, bus registry.ScanBus, reg *registry.DeviceRegistry, source byte, targets []byte, _ engine.TransportSourceSelectionPath, _, _ bool) ([]registry.DeviceEntry, error) {
		if countRegistryDevices(reg) != 0 {
			t.Error("partial rows were registered during preload")
		}
		if !slices.Equal(targets, []byte{row.Address}) {
			t.Errorf("partial cache targets=%x", targets)
		}
		_, err := bus.Send(ctx, protocol.Frame{Source: source, Target: row.Address, Primary: 7, Secondary: 4})
		return nil, err
	}
	scan.bus = discoveryScanBusFunc(func(_ context.Context, frame protocol.Frame) (*protocol.Frame, error) {
		if frame.Secondary == 0x09 {
			physical++
			return nil, buserrors.ErrNoSuchDevice
		}
		return nil, buserrors.ErrTimeout
	})
	scan.rebuild = rebuilds.rebuild
	scan.confirm = func(context.Context, byte, byte) bool { return len(rebuilds) > 0 }
	signals, _ := runDiscoveryFixture(t, scan, false)
	assertScanFinished(t, signals, true, false)
	if reads != 1 || physical != 1 || len(rebuilds) != 1 {
		t.Fatalf("cached reads=%d physical enrichments=%d rebuilds=%d; want one each", reads, physical, len(rebuilds))
	}
}

func TestStartupScanRetriesAfterUnconfirmedDirectPass(t *testing.T) {
	for _, expired := range []bool{false, true} {
		scan := scanFixture(engine.TransportAdapterDirect)
		scan.source.probeTargets = []byte{0x15}
		scan.options.timeout = 20 * time.Millisecond
		first, sequence := make(chan struct{}), make(chan struct{})
		var passes int
		scan.discover = func(ctx context.Context, _ registry.ScanBus, reg *registry.DeviceRegistry, _ byte, _ []byte, _ engine.TransportSourceSelectionPath, _, _ bool) ([]registry.DeviceEntry, error) {
			passes++
			if passes == 2 {
				select {
				case <-sequence:
				case <-ctx.Done():
				}
			}
			entry := reg.Register(registry.DeviceInfo{Address: 0x15, Manufacturer: "Vaillant", DeviceID: "CTRL0", SerialNumber: "SYNTHETIC"})
			if expired {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return []registry.DeviceEntry{entry}, nil
		}
		scan.rebuild = func() { close(first) }
		signals, _ := runDiscoveryFixture(t, scan, false)
		waitStartupSignal(t, first, "first rebuild")
		if !scanSignalClosed(signals.FirstPassDone) || scanSignalClosed(signals.SemanticBootstrapReady) {
			t.Error("first pass should signal without opening the semantic barrier")
		}
		close(sequence)
		assertScanFinished(t, signals, false, true)
		if passes < 2 || passes > 3 {
			t.Fatalf("direct scans=%d; want between two and three", passes)
		}
	}
}

func TestStartupScanSafetyNetReleasesAfterUnconfirmedPasses(t *testing.T) {
	scan := scanFixture(engine.TransportEbusdTCP)
	scan.source.probeTargets = []byte{0x08}
	scan.cfg.TransportConfig.Address = ""
	var passes int
	scan.discover = func(_ context.Context, _ registry.ScanBus, reg *registry.DeviceRegistry, _ byte, targets []byte, _ engine.TransportSourceSelectionPath, _, _ bool) ([]registry.DeviceEntry, error) {
		passes++
		if !slices.Equal(targets, []byte{0x08}) {
			t.Errorf("unexpected full-range retry: %x", targets)
		}
		return []registry.DeviceEntry{reg.Register(registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant", SerialNumber: "SYNTHETIC"})}, nil
	}
	var probes int
	scan.confirm = func(context.Context, byte, byte) bool {
		probes++
		return probes%2 == 0
	}
	signals, _ := runDiscoveryFixture(t, scan, false)
	assertScanFinished(t, signals, false, true)
	if passes != startupScanMaxUnconfirmedPasses {
		t.Fatalf("unconfirmed pass count=%d, want %d", passes, startupScanMaxUnconfirmedPasses)
	}
}

func TestStartupScanExplicitSourceWithoutRegulatorIdentity(t *testing.T) {
	boiler := registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant", DeviceID: "HEAT0", SerialNumber: syntheticCatalogSerial(t, productids.ControllerNone)}
	controller := registry.DeviceInfo{Address: 0x15, Manufacturer: "Vaillant", DeviceID: "CTRL0", SerialNumber: syntheticCatalogSerial(t, productids.ControllerPresent)}
	unknown := registry.DeviceInfo{Address: 0x15, Manufacturer: "Vaillant", DeviceID: "CTRL0"}
	for _, test := range []struct {
		name       string
		override   bool
		info       []registry.DeviceInfo
		root       bool
		answer     bool
		wantPasses int
		wantActive bool
	}{
		{"explicit heat source", true, []registry.DeviceInfo{boiler}, false, true, 1, true},
		{"coherent root", true, []registry.DeviceInfo{boiler}, true, true, 1, true},
		{"regulator", true, []registry.DeviceInfo{boiler, controller}, false, true, 2, false},
		{"unclassified", true, []registry.DeviceInfo{boiler, unknown}, false, true, 2, false},
		{"no active response", true, []registry.DeviceInfo{boiler}, false, false, 2, false},
		{"no explicit source", false, []registry.DeviceInfo{boiler}, false, true, 2, false},
	} {
		scan := scanFixture(engine.TransportENH)
		scan.source.probeTargets = []byte{0x08, 0x15}
		scan.confirm = func(context.Context, byte, byte) bool { return test.root }
		override := byte(0x71)
		if test.override {
			scan.source.override = &override
		}
		for _, info := range test.info {
			scan.registry.Register(info)
		}
		var passes int
		scan.discover = func(_ context.Context, _ registry.ScanBus, reg *registry.DeviceRegistry, source byte, _ []byte, _ engine.TransportSourceSelectionPath, _, _ bool) ([]registry.DeviceEntry, error) {
			passes++
			if (source == override) != test.override {
				t.Errorf("wire source=%02x with override=%v", source, test.override)
			}
			var entries []registry.DeviceEntry
			if test.answer {
				for _, info := range test.info {
					entries = append(entries, reg.Register(info))
				}
			}
			return entries, nil
		}
		signals, _ := runDiscoveryFixture(t, scan, false)
		assertScanFinished(t, signals, test.wantActive, !test.wantActive)
		if passes != test.wantPasses {
			t.Fatalf("passes=%d; want %d", passes, test.wantPasses)
		}
	}
}

func syntheticCatalogSerial(t *testing.T, capability productids.ControllerCapability) string {
	t.Helper()
	catalog, err := productids.LoadCatalog()
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range catalog.All {
		if len(item.PartNumber) == 10 && isAllDigits(item.PartNumber) && catalog.ControllerCapability(item.PartNumber) == capability {
			return "00-00-00-" + item.PartNumber + "-0000-000000-N0"
		}
	}
	t.Fatalf("catalog lacks capability %v", capability)
	return ""
}

func TestStartupScanCachedSerialRequiresMatchingAddressFamilyAndDevice(t *testing.T) {
	info := registry.DeviceInfo{Address: 0x15, Manufacturer: "Vaillant", DeviceID: "CTRL0", SoftwareVersion: "1234", HardwareVersion: "5678"}
	const serial = "SYNTHETIC"
	for _, test := range []struct {
		name       string
		row        transport.EbusdScanResult
		withSerial string
		want       bool
	}{
		{name: "matching companion address", row: transport.EbusdScanResult{Address: 0x10, Manufacturer: "vaillant", DeviceID: "ctrl0", SerialNumber: serial}, want: true},
		{name: "different address", row: transport.EbusdScanResult{Address: 0x26, Manufacturer: "vaillant", DeviceID: "ctrl0", SerialNumber: serial}},
		{name: "different manufacturer", row: transport.EbusdScanResult{Address: 0x10, Manufacturer: "Other", DeviceID: "ctrl0", SerialNumber: serial}},
		{name: "different device", row: transport.EbusdScanResult{Address: 0x10, Manufacturer: "vaillant", DeviceID: "OTHER", SerialNumber: serial}},
		{name: "missing serial", row: transport.EbusdScanResult{Address: 0x10, Manufacturer: "vaillant", DeviceID: "ctrl0"}},
		{name: "existing serial retained", row: transport.EbusdScanResult{Address: 0x10, Manufacturer: "vaillant", DeviceID: "ctrl0", SerialNumber: serial}, withSerial: "PREVIOUS"},
		{name: "wire versions retained", row: transport.EbusdScanResult{Address: 0x10, Manufacturer: "vaillant", DeviceID: "ctrl0", SerialNumber: serial,
			SoftwareVersion: "9000", HardwareVersion: "8000"}, want: true},
	} {
		reg := registry.NewDeviceRegistry(nil)
		want := info
		want.SerialNumber = test.withSerial
		reg.Register(want)
		if err := reg.AliasAddresses(0x10, info.Address); err != nil {
			t.Fatal(err)
		}
		t.Log(test.name)
		enrichCachedScanSerials(reg, []transport.EbusdScanResult{test.row})
		if test.want {
			want.SerialNumber = serial
		}
		assertScanRegistry(t, reg, []scanInventoryEntry{{info: want, addresses: []byte{0x15, 0x10}}})
	}
}

func TestStartupScanDelayedEnrichmentRebuildsAtSameDeviceCount(t *testing.T) {
	if delayedIdentityRetryDelay < time.Minute {
		t.Fatal("delayed identity retry overlaps startup priming")
	}
	scan := scanFixture(engine.TransportEbusdTCP)
	info := registry.DeviceInfo{Address: 0x15, Manufacturer: "Vaillant", DeviceID: "CTRL0", SoftwareVersion: "1234", HardwareVersion: "5678"}
	scan.registry.Register(info)
	var events scanTestEvents
	scan.bus = discoveryScanBusFunc(func(_ context.Context, frame protocol.Frame) (*protocol.Frame, error) {
		switch frame.Secondary {
		case 9:
			events = append(events, "physical")
			return nil, buserrors.ErrNoSuchDevice
		case 0x24:
			entry, _ := scan.registry.LookupEntrySnapshot(info.Address)
			if entry.SerialNumber != "SYNTHETIC" {
				t.Error("interface probe ran before cached serial enrichment")
			}
			events = append(events, fmt.Sprintf("interface %x", frame.Data))
			return &protocol.Frame{Data: []byte{0, 0, 0x80, 0x3f}}, nil
		default:
			return nil, buserrors.ErrNoSuchDevice
		}
	})
	scan.readCached = func(context.Context, engine.TransportConfig) ([]transport.EbusdScanResult, error) {
		events = append(events, "cached")
		return []transport.EbusdScanResult{{
			Address: info.Address, Manufacturer: info.Manufacturer, DeviceID: info.DeviceID, SerialNumber: "SYNTHETIC",
		}}, nil
	}
	scan.rebuild = events.rebuild
	scan.retryIdentity(context.Background(), []engine.TransportConfig{scan.cfg.TransportConfig}, time.Millisecond)
	want := []string{"physical", "cached", "interface 000600", "interface 000700", "rebuild"}
	if !slices.Equal(events, want) || countRegistryDevices(scan.registry) != 1 {
		t.Fatalf("delayed enrichment sequence=%v; want %v on unchanged inventory count", events, want)
	}
}

func TestFactoryStartupScanPopulatesRegistryAndStopJoinsRebuild(t *testing.T) {
	factory := newFactoryScanFixture(t)
	built, session := constructFactoryScanFixture(t, factory, "active", `{"startup_probe_targets":[8]}`)
	other, otherSession := constructFactoryScanFixture(t, factory, "disabled", `{"scan":false,"startup_probe_targets":[8]}`)
	entered := make(chan struct{})
	release, unblock := context.WithCancel(context.Background())
	t.Cleanup(func() {
		unblock()
		assertSubstrateStop(t, built)
		assertSubstrateStop(t, other)
	})
	if err := factory.AttachStartupScanRebuild(built.key, func() error {
		close(entered)
		<-release.Done()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := factory.StartupScanSignals(built.key); err == nil {
		t.Fatal("scan signals must be unavailable before Start")
	}
	if err := other.Start(context.Background(), otherSession); err != nil {
		t.Fatal(err)
	}
	if err := built.Start(context.Background(), session); err != nil {
		t.Fatal(err)
	}
	active, err := factory.StartupScanSignals(built.key)
	if err != nil {
		t.Fatal(err)
	}
	disabled, err := factory.StartupScanSignals(other.key)
	if err != nil {
		t.Fatal(err)
	}
	assertScanFinished(t, disabled, false, true)
	waitStartupSignal(t, entered, "registry rebuild")
	if !scanSignalClosed(active.FirstPassDone) || scanSignalClosed(active.SemanticBootstrapReady) {
		t.Fatal("rebuild ran outside the first-pass and bootstrap signals")
	}
	if err := factory.AttachStartupScanRebuild(built.key, nil); err == nil {
		t.Fatal("late scan rebuild callback was accepted")
	}
	assertScanRegistry(t, built.substrate.Registry, []scanInventoryEntry{{
		info:      registry.DeviceInfo{Address: 0x08, Manufacturer: "0x01", DeviceID: "DEV08", SoftwareVersion: "1234", HardwareVersion: "5678"},
		addresses: []byte{0x08, 0x03},
	}})
	slot, present := built.substrate.Registry.LookupSlotSnapshot(0x08)
	if !present || !slot.DeviceAttached || slot.DiscoverySource != registry.DiscoverySourceActiveConfirmed ||
		slot.VerificationState != registry.VerificationStateIdentityConfirmed {
		t.Fatalf("directed identification did not retain active evidence: %+v", slot)
	}
	stopped := make(chan semdriver.CloseReport, 1)
	go func() { stopped <- built.Stop(context.Background()) }()
	waitStartupSignal(t, built.runCtx.Done(), "instance cancellation")
	select {
	case <-stopped:
		t.Fatal("Stop returned with the scan rebuild still running")
	default:
	}
	unblock()
	select {
	case report := <-stopped:
		if !report.Confirmed || report.Err != nil {
			t.Fatalf("stop = %+v", report)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not join the scan after rebuild")
	}
	assertScanFinished(t, active, false, false)
}

func newFactoryScanFixture(t *testing.T) *Factory {
	t.Helper()
	return NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		conn, _ := newSubstrateFixtureWire(t, func(frame protocol.Frame) []byte {
			if frame.Source != 0x31 || frame.Target != 0x08 || frame.Primary != 0x07 || frame.Secondary != 0x04 || len(frame.Data) != 0 {
				t.Errorf("unexpected 07 04 request: %+v", frame)
			}
			return []byte{1, 'D', 'E', 'V', '0', '8', 0x12, 0x34, 0x56, 0x78}
		})
		wire := transport.NewEbusdTCPTransport(conn, time.Second, time.Second)
		return owner.Substrate{
			Bus: protocol.NewBus(wire, protocol.DefaultBusConfig(), 0), Transport: wire, Registry: registry.NewDeviceRegistry(nil),
		}, nil
	})
}

func constructFactoryScanFixture(t *testing.T, factory *Factory, key, options string) (*instance, *indexedSession) {
	t.Helper()
	plans, err := factory.Plan(semdriver.Config{
		Instance: key, Enabled: true, Transport: json.RawMessage(`{"protocol":"enh","scan_source":49,"companion_target":132}`), Options: json.RawMessage(options),
	})
	if err != nil || len(plans) != 1 {
		t.Fatalf("plan scan fixture: %v, %v", plans, err)
	}
	built, err := factory.Construct(context.Background(), plans[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := factory.AwaitAdmission(plans[0].Instance); err != nil {
		t.Fatal(err)
	}
	return built.(*instance), newIndexedSession(plans[0].Instance)
}

func TestStartupScanRepeatsPhysicalIdentityAfterActiveScan(t *testing.T) {
	scan := scanFixture(engine.TransportENS)
	scan.source.probeTargets = []byte{0x08}
	scan.cfg.StartupCompanionTarget = 0x84
	var events scanTestEvents
	scan.bus = discoveryScanBusFunc(func(_ context.Context, frame protocol.Frame) (*protocol.Frame, error) {
		reply := protocol.Frame{Source: frame.Target, Target: frame.Source, Primary: frame.Primary, Secondary: frame.Secondary}
		if frame.Primary == 7 && frame.Secondary == 4 {
			events = append(events, "active")
			reply.Data = []byte{0xb5, 'H', 'E', 'A', 'T', '0', 0x12, 0x34, 0x56, 0x78}
		} else if frame.Primary == 0xb5 && frame.Secondary == 9 {
			events = append(events, fmt.Sprintf("identity %02x", frame.Data))
			if len(events) == 2 {
				return nil, buserrors.ErrNoSuchDevice
			}
			chunks := []string{"00000012", "34567890", "00000000", "00N0"}
			index := int(frame.Data[0]) - 0x24
			if index < 0 || index >= len(chunks) {
				t.Errorf("unexpected identity request: %+v", frame)
				return nil, buserrors.ErrNoSuchDevice
			}
			reply.Data = make([]byte, 9)
			copy(reply.Data[1:], chunks[index])
		} else {
			t.Errorf("unexpected scan request: %+v", frame)
			return nil, buserrors.ErrNoSuchDevice
		}
		return &reply, nil
	})
	scan.rebuild = events.rebuild
	signals, _ := runDiscoveryFixture(t, scan, false)
	assertScanFinished(t, signals, true, false)
	want := []string{"active", "identity 24", "identity 24", "identity 25", "identity 26", "identity 27", "rebuild"}
	if !slices.Equal(events, want) {
		t.Fatalf("active and enrichment order=%v, want %v", events, want)
	}
	assertScanRegistry(t, scan.registry, []scanInventoryEntry{{
		info: registry.DeviceInfo{
			Address: 0x08, Manufacturer: "Vaillant", DeviceID: "HEAT0", SoftwareVersion: "1234", HardwareVersion: "5678",
			SerialNumber: "00-00-00-1234567890-0000-000000-N0",
		},
		addresses: []byte{0x08, 0x03},
	}})
}
