package driver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"reflect"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/adaptermux"
	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/engine/evidence/discovery"
	buserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/providers/vaillant"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/router"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/system"
)

const ownedSubstrateDocument = `{"protocol":"ebusd-tcp","network":"unix","address":"synthetic-active","scan_source":49}`

func TestFactoryOwnedSubstrateDiscoveryMatchesLentPublicViews(t *testing.T) {
	owned, ownedSession := constructSubstrateFixture(t, NewFactory(), "owned", ownedSubstrateDocument, "")
	active, _ := newSubstrateFixtureWire(t, retainedDiscoveryReply)
	owned.cfg.TransportConfig.Dial = func(context.Context, string, string, time.Duration) (net.Conn, error) {
		return active, nil
	}
	hostConn, _ := newSubstrateFixtureWire(t, retainedDiscoveryReply)
	hostRaw := transport.NewEbusdTCPTransport(hostConn, time.Second, time.Second)
	hostBus := protocol.NewBus(hostRaw, protocol.DefaultBusConfig(), 0)
	hostCtx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	hostBus.Run(hostCtx)
	hostFactory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{Bus: hostBus, Transport: hostRaw, Registry: registry.NewDeviceRegistry(vaillant.Default()), Lent: true}, nil
	})
	lent, lentSession := constructSubstrateFixture(t, hostFactory, "lent", ownedSubstrateDocument, "")

	for _, fixture := range []struct {
		built   *instance
		session *indexedSession
	}{{owned, ownedSession}, {lent, lentSession}} {
		built := fixture.built
		built.HoldPolling()
		now := time.Date(2026, 1, 5, 5, 30, 0, 0, time.UTC)
		built.SetPollTiming(func() time.Time { return now }, func(_ context.Context, duration time.Duration) bool {
			now = now.Add(duration)
			return true
		})
		startSteppedPassFixture(t, built, fixture.session)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := built.RunRefreshStep(ctx, "discovery")
		cancel()
		if err != nil {
			t.Fatalf("%s discovery: %v", built.key, err)
		}
		assertRetainedSingleZone(t, built)
	}
	ownedProvider, ownedMCP, ownedErr := owned.SteppedPublicViews()
	lentProvider, lentMCP, lentErr := lent.SteppedPublicViews()
	if ownedErr != nil || lentErr != nil {
		t.Fatalf("public views: owned=%v, lent=%v", ownedErr, lentErr)
	}
	for name, value := range lentProvider {
		if !reflect.DeepEqual(ownedProvider[name], value) {
			t.Errorf("provider view %s differs: owned=%v, lent=%v", name, ownedProvider[name], value)
		}
	}
	for name, value := range lentMCP {
		if !reflect.DeepEqual(ownedMCP[name], value) {
			t.Errorf("MCP view %s differs: owned=%v, lent=%v", name, ownedMCP[name], value)
		}
	}
}

func TestFactoryOwnedSubstratePublishesLikeLentSubstrate(t *testing.T) {
	active, closed := newSubstrateFixtureWire(t, constantSubstrateReply)
	owned, ownedSession := constructSubstrateFixture(t, NewFactory(), "owned", ownedSubstrateDocument, "")
	owned.cfg.TransportConfig.Dial = func(_ context.Context, network, address string, _ time.Duration) (net.Conn, error) {
		if network != "unix" || address != "synthetic-active" {
			return nil, fmt.Errorf("unexpected active endpoint %s/%s", network, address)
		}
		return active, nil
	}
	startSteppedPassFixture(t, owned, ownedSession)

	hostConn, hostClosed := newSubstrateFixtureWire(t, constantSubstrateReply)
	hostRaw := transport.NewEbusdTCPTransport(hostConn, time.Second, time.Second)
	hostBus := protocol.NewBus(hostRaw, protocol.DefaultBusConfig(), 0)
	hostCtx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { _ = hostRaw.Close() })
	t.Cleanup(cancel)
	hostBus.Run(hostCtx)
	hostRegistry := registry.NewDeviceRegistry(nil)
	hostRouter := router.NewBusEventRouter(hostBus)
	hostFactory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{
			Bus: hostBus, Transport: hostRaw, Registry: hostRegistry, Router: hostRouter, Lent: true,
			PassiveState: func() string { return "unavailable" },
		}, nil
	})
	lent, lentSession := constructSubstrateFixture(t, hostFactory, "lent", ownedSubstrateDocument, "")
	startSteppedPassFixture(t, lent, lentSession)

	runSubstrateExchange(t, owned)
	runSubstrateExchange(t, lent)
	compareSubstratePublications(t, owned, lent)
	assertSubstrateStop(t, owned)
	waitSubstrateWireClosed(t, closed)
	assertBusRunLoopStopped(t, owned.substrate.Bus)

	assertSubstrateStop(t, lent)
	if lent.substrate.Bus != hostBus || lent.substrate.Registry != hostRegistry ||
		lent.substrate.Router != hostRouter || lent.substrate.Transport != hostRaw || lent.substrate.Observability != nil {
		t.Fatal("factory replaced or augmented the lent substrate")
	}
	runSubstrateExchange(t, lent)
	select {
	case <-hostClosed:
		t.Fatal("Stop closed the host's transport")
	default:
	}
}

func compareSubstratePublications(t *testing.T, owned, lent *instance) {
	t.Helper()
	var elapsed atomic.Int64
	start := time.Date(2026, 2, 26, 12, 0, 0, 0, time.UTC)
	now := func() time.Time { return start.Add(time.Duration(elapsed.Load())) }
	device := registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant", DeviceID: "BAI"}
	owned.substrate.Registry.Register(device)
	if count := owned.substrate.RefreshRouterPlanes(); count == 0 {
		t.Fatal("router refresh installed no Vaillant planes")
	}
	plane := system.NewProvider().CreatePlanes(device)[0].(router.Plane)
	lent.substrate.Router.SetPlanes([]router.Plane{plane})

	for _, built := range []*instance{owned, lent} {
		state := built.acquired.RetainedView().(interface{ SetEnergyClock(func() time.Time) })
		state.SetEnergyClock(now)
		if errs := built.substrate.Router.HandleBroadcast(substrateEnergyBroadcast()); len(errs) != 0 {
			t.Fatalf("router broadcast: %v", errs)
		}
		waitSubstrate(t, "energy broadcast publication", func() bool {
			energy := built.acquired.RetainedView().EnergyTotals()
			return energy != nil && energy.Gas.Climate.Today == 12.5
		})
	}
	for _, point := range []struct {
		at   time.Duration
		want output.EnergyFreshnessState
	}{
		{0, output.EnergyFreshnessStateStale},
		{time.Hour, output.EnergyFreshnessStateUnavailable},
	} {
		elapsed.Store(int64(point.at))
		got := owned.acquired.RetainedView().EnergyTotals()
		want := lent.acquired.RetainedView().EnergyTotals()
		if !reflect.DeepEqual(got, want) ||
			!reflect.DeepEqual(output.MCPEnergyTotalsFromGraphQL(got), output.MCPEnergyTotalsFromGraphQL(want)) {
			t.Fatalf("owned and lent energy publications differ at %v", point.at)
		}
		if meta := got.Gas.Climate.TodayMeta; meta.FreshnessState != point.want || !meta.Stale || meta.Provenance != output.EnergyProvenanceBroadcast {
			t.Fatalf("energy freshness at %v = %+v, want %s", point.at, meta, point.want)
		}
	}
}

func TestFactoryOwnedSubstratesAreIndependent(t *testing.T) {
	factory := NewFactory()
	left := startOwnedSubstrateFixture(t, factory, "left", ownedSubstrateDocument, "")
	right := startOwnedSubstrateFixture(t, factory, "right", ownedSubstrateDocument, "")
	a, b := left.substrate, right.substrate
	if left.key == right.key || a.Lent || b.Lent || a.Bus == b.Bus || a.Registry == b.Registry ||
		a.Router == b.Router || a.Transport == b.Transport || a.Observability == b.Observability {
		t.Fatal("the instance keys do not have independent owned substrates")
	}
	if a.PassiveTransport != nil || b.PassiveTransport != nil {
		t.Fatal("the regular transport supplied a second passive transport")
	}
	assertActiveExchangeObserved(t, left)
	if got := b.Observability.RecentMessages(1); len(got) != 0 {
		t.Fatalf("right store saw left activity: %+v", got)
	}
	assertSubstrateStop(t, left)
	assertActiveExchangeObserved(t, right)

	recordAll := func(buffer *engine.EvidenceBuffer, descending bool) {
		for i := 0; i < 256; i++ {
			addr := byte(i)
			if descending {
				addr = 255 - addr
			}
			buffer.Record(engine.EvidenceRecord{Address: addr, Strength: engine.EvidenceStrong})
		}
	}
	first, second := a.Observability.EvidenceBuffer(), b.Observability.EvidenceBuffer()
	recordAll(first, false)
	recordAll(second, true)
	var protected []byte
	for i := 0; i < 256; i++ {
		addr := byte(i)
		if discovery.Contains(first, addr) && discovery.Contains(second, addr) {
			protected = append(protected, addr)
		}
	}
	if want := []byte{0x04, 0x08, 0x15, 0x26, 0xEC, 0xF6}; !bytes.Equal(protected, want) {
		t.Fatalf("evidence protected % x, want % x", protected, want)
	}
}

func assertActiveExchangeObserved(t *testing.T, built *instance) {
	t.Helper()
	var observed atomic.Int32
	detach := built.substrate.AttachActiveObserver(protocol.BusObserverFunc(func(e protocol.BusEvent) error {
		if e.Kind == protocol.BusEventRequestComplete && e.HasResponse {
			observed.Add(1)
		}
		return nil
	}))
	defer detach()
	runSubstrateExchange(t, built)
	detach()
	runSubstrateExchange(t, built)
	if count := observed.Load(); count != 1 {
		t.Fatalf("late observer got %d exchanges across attachment and detachment, want 1", count)
	}
	messages := built.substrate.Observability.RecentMessages(2)
	if len(messages) != 2 {
		t.Fatalf("store recorded %d active exchanges, want 2", len(messages))
	}
	for _, entry := range messages {
		if entry.Scope != "active" || entry.Source != 0x31 || entry.Target != 0x08 ||
			entry.Family != "B509" || entry.Outcome != "success" || entry.ResponseLen != 4 {
			t.Fatalf("unexpected store exchange: %+v", entry)
		}
	}
}

func TestFactoryOwnedSubstrateSharesPassiveLaneWithStore(t *testing.T) {
	t.Run("broadcast listening", func(t *testing.T) {
		assertSubstrateBroadcastPublication(t, `{"broadcast_listen":true}`)
	})
	t.Run("broadcast listening and observe first", func(t *testing.T) {
		assertSubstrateBroadcastPublication(t, passiveStateOptions)
	})
}

func assertSubstrateBroadcastPublication(t *testing.T, options string) {
	t.Helper()
	built, session := constructSubstrateFixture(t, NewFactory(), "passive", passiveFixtureTransport, options)
	active, activePeer := net.Pipe()
	passive, passivePeer := net.Pipe()
	for _, conn := range []net.Conn{active, activePeer, passive, passivePeer} {
		t.Cleanup(func() { _ = conn.Close() })
	}
	var dials atomic.Int32
	built.cfg.TransportConfig.Dial = func(context.Context, string, string, time.Duration) (net.Conn, error) {
		switch dials.Add(1) {
		case 1:
			return active, nil
		case 2:
			return passive, nil
		default:
			return nil, errors.New("unexpected additional connection")
		}
	}
	startSteppedPassFixture(t, built, session)
	if built.passive == nil || dials.Load() != 2 || built.substrate.PassiveTransport != nil {
		t.Fatalf("wanted one active and one passive connection, got %d dials and lane %v", dials.Load(), built.passive != nil)
	}
	waitSubstrate(t, "passive state warming up", func() bool { return built.substrate.PassiveState() == "warming_up" })
	view := built.acquired.RetainedView()
	view.(interface{ SetEnergyClock(func() time.Time) }).SetEnergyClock(func() time.Time {
		return time.Date(2026, 2, 26, 12, 0, 0, 0, time.UTC)
	})
	built.substrate.Registry.Register(registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant", DeviceID: "BAI"})
	if count := built.substrate.RefreshRouterPlanes(); count == 0 {
		t.Fatal("router refresh installed no Vaillant planes")
	}
	frame := substrateEnergyBroadcast()
	body := append([]byte{frame.Source, frame.Target, frame.Primary, frame.Secondary, byte(len(frame.Data))}, frame.Data...)
	wire := append([]byte{protocol.SymbolSyn}, protocol.EscapeBytes(append(body, protocol.CRC(body)))...)
	wire = append(wire, protocol.SymbolSyn)
	if err := passivePeer.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := passivePeer.Write(wire); err != nil {
		t.Fatalf("send synthetic broadcast: %v", err)
	}
	waitSubstrate(t, "transport-fed energy broadcast publication", func() bool {
		energy := view.EnergyTotals()
		return energy != nil && energy.Gas.Climate.Today == 12.5 &&
			energy.Gas.Climate.TodayMeta.Provenance == output.EnergyProvenanceBroadcast
	})
	for _, peer := range []net.Conn{activePeer, passivePeer} {
		if err := peer.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	assertSubstrateStop(t, built)
	for _, peer := range []net.Conn{activePeer, passivePeer} {
		if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			t.Fatalf("connection after Stop = %v, want EOF", err)
		}
	}
	assertPassiveWorkersStopped(t)
}

func substrateEnergyBroadcast() protocol.Frame {
	frame := protocol.Frame{
		Source: 0x10, Target: protocol.AddressBroadcast, Primary: 0xB5, Secondary: 0x16,
		Data: []byte{0x01, 0x00, 0xFF, 0x04, 0x03, 0x5A, 0x34, 0, 0, 0, 0},
	}
	binary.LittleEndian.PutUint32(frame.Data[7:], math.Float32bits(12500))
	return frame
}

func TestFactoryLeavesLentTransportAndMissingComponentsWithHost(t *testing.T) {
	raw := newSimulatedTransport()
	t.Cleanup(func() { _ = raw.Close() })
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{Transport: raw, Lent: true}, nil
	})
	built, session := constructSubstrateFixture(t, factory, "lent", "", "")
	built.HoldPolling()
	startSteppedPassFixture(t, built, session)
	if s := built.substrate; s.Transport != raw || s.Bus != nil || s.Registry != nil || s.Router != nil || s.Observability != nil {
		t.Fatal("factory added components to a transport lent without them")
	}
	assertSubstrateStop(t, built)
	if raw.closed() {
		t.Fatal("lent transport was closed")
	}
}

func TestFactorySelectsAdapterDirectOpener(t *testing.T) {
	for _, protocolName := range []string{"adapter-direct", "adapter-direct-ens"} {
		t.Run(protocolName, func(t *testing.T) {
			document := fmt.Sprintf(`{"protocol":%q,"address":"synthetic-adapter"}`, protocolName)
			options := `{"phantom_initiator_reject_bytes":"invalid"}`
			built, session := constructSubstrateFixture(t, NewFactory(), "adapter", document, options)
			err := built.Start(context.Background(), session)
			var configErr *adaptermux.AdapterDirectConfigError
			if !errors.As(err, &configErr) || !strings.Contains(err.Error(), "phantom-initiator-reject-bytes") {
				t.Fatalf("Start = %v, want the adapter opener's pre-dial option rejection", err)
			}
			if built.running() {
				t.Fatal("rejected adapter configuration left a running instance")
			}
		})
	}
}

func TestFactoryDecodesOwnedTransportOptions(t *testing.T) {
	defaults, err := decodeOwnerConfig(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if defaults.QueueCapacity != 0 || defaults.ScanRequestTimeout != 400*time.Millisecond ||
		defaults.ProxyListen != "" || defaults.PhantomInitiatorRejectBytes != "0x71" ||
		defaults.AdapterMuxTiming.IdleReleaseGrace != 200*time.Millisecond ||
		defaults.AdapterMuxTiming.MaxOwnershipDuration != 10*time.Second ||
		defaults.AdapterMuxTiming.ReadTimeout != 50*time.Millisecond {
		t.Fatalf("owned transport defaults: %+v", defaults)
	}
	configured, err := decodeOwnerConfig(nil, json.RawMessage(`{
		"queue_capacity":7, "scan_request_timeout":"0s", "proxy_listen":"synthetic-proxy",
		"phantom_initiator_reject_bytes":"", "adapter_mux_idle_release_grace":"20ms",
		"adapter_mux_max_ownership_duration":"1s", "adapter_mux_read_timeout":"5ms"
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if configured.QueueCapacity != 7 || configured.ScanRequestTimeout != 150*time.Millisecond ||
		configured.ProxyListen != "synthetic-proxy" || configured.PhantomInitiatorRejectBytes != "" ||
		configured.AdapterMuxTiming.IdleReleaseGrace != 20*time.Millisecond ||
		configured.AdapterMuxTiming.MaxOwnershipDuration != time.Second ||
		configured.AdapterMuxTiming.ReadTimeout != 5*time.Millisecond {
		t.Fatalf("owned transport overrides: %+v", configured)
	}
	for _, key := range []string{"adapter_mux_idle_release_grace", "adapter_mux_max_ownership_duration", "adapter_mux_read_timeout"} {
		if _, err := decodeOwnerConfig(nil, json.RawMessage(fmt.Sprintf(`{%q:"0s"}`, key))); err == nil {
			t.Errorf("%s accepted a nonpositive duration", key)
		}
	}
}

func startOwnedSubstrateFixture(t *testing.T, factory *Factory, key, transportJSON, options string) *instance {
	t.Helper()
	built, session := constructSubstrateFixture(t, factory, key, transportJSON, options)
	active, _ := newSubstrateFixtureWire(t, constantSubstrateReply)
	built.cfg.TransportConfig.Dial = func(context.Context, string, string, time.Duration) (net.Conn, error) {
		return active, nil
	}
	startSteppedPassFixture(t, built, session)
	return built
}

func constructSubstrateFixture(t *testing.T, factory *Factory, key, transportJSON, options string) (*instance, *indexedSession) {
	t.Helper()
	plans, err := factory.Plan(semdriver.Config{
		Instance: key, Enabled: true, Transport: json.RawMessage(transportJSON), Options: json.RawMessage(options),
	})
	if err != nil || len(plans) != 1 {
		t.Fatalf("Plan: %v, %v", plans, err)
	}
	return constructHeld(t, factory, plans[0]), newIndexedSession(plans[0].Instance)
}

func constantSubstrateReply(protocol.Frame) []byte { return []byte{0, 1} }

func newSubstrateFixtureWire(t *testing.T, reply func(protocol.Frame) []byte) (net.Conn, <-chan struct{}) {
	t.Helper()
	conn, peer := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		scanner := bufio.NewScanner(peer)
		for scanner.Scan() {
			fields := strings.Fields(scanner.Text())
			if len(fields) != 4 || fields[0] != "hex" || fields[1] != "-s" {
				t.Errorf("unexpected synthetic command: %q", scanner.Text())
				return
			}
			source, sourceErr := strconv.ParseUint(fields[2], 16, 8)
			request, requestErr := hex.DecodeString(fields[3])
			if sourceErr != nil || requestErr != nil || len(request) < 4 || int(request[3]) != len(request)-4 {
				t.Errorf("invalid synthetic request: %q", scanner.Text())
				return
			}
			response := reply(protocol.Frame{
				Source: byte(source), Target: request[0], Primary: request[1], Secondary: request[2], Data: request[4:],
			})
			if _, err := fmt.Fprintf(peer, "%02x%x\n\n", len(response), response); err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		_ = conn.Close()
		_ = peer.Close()
		waitSubstrateWireClosed(t, done)
	})
	return conn, done
}

func runSubstrateExchange(t *testing.T, built *instance) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	response, err := built.substrate.Bus.Send(ctx, protocol.Frame{
		Source: 0x31, Target: 0x08, Primary: 0xB5, Secondary: 0x09, Data: []byte{0x0D, 0x02, 0x00},
	})
	if err != nil || response == nil || !bytes.Equal(response.Data, []byte{0, 1}) {
		t.Fatalf("synthetic bus response = %+v, %v", response, err)
	}
}

func assertSubstrateStop(t *testing.T, built *instance) {
	t.Helper()
	if report := built.Stop(context.Background()); !report.Confirmed || report.Err != nil {
		t.Fatalf("Stop = %+v", report)
	}
}

func assertBusRunLoopStopped(t *testing.T, bus *protocol.Bus) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err := bus.RawTransportOp(ctx, func(transport.RawTransport) error {
		t.Error("closed bus executed a transport operation")
		return nil
	})
	if !errors.Is(err, buserrors.ErrTransportClosed) {
		t.Fatalf("bus after Stop = %v, want transport closed", err)
	}
	waitSubstrate(t, "bus run loop exit", func() bool {
		var stacks bytes.Buffer
		if err := pprof.Lookup("goroutine").WriteTo(&stacks, 2); err != nil {
			t.Fatal(err)
		}
		return !bytes.Contains(stacks.Bytes(), []byte(fmt.Sprintf("protocol.(*Bus).runLoop(%p,", bus)))
	})
}

func waitSubstrateWireClosed(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("synthetic transport peer did not exit")
	}
}

func waitSubstrate(t *testing.T, what string, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !ready() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}
