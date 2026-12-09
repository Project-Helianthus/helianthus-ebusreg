package driver

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	buserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
)

func TestTerminalFailureSignalsOncePerInstance(t *testing.T) {
	lost := make(chan transport.LossTrigger, 1)
	var reportAdapter func(string)
	built := startTerminalFailureFixture(t, func(failure *terminalFailure) {
		failure.attachAdapter(lost)
		reportAdapter = failure.adapterReported
	})
	signal := built.TerminalFailure()
	assertNoTerminalFailure(t, built)

	lost <- transport.LossTriggerAdapterConnectionLost
	close(lost)
	built.failure.Load().report(transport.LossTriggerTransportClosed, buserrors.ErrTransportClosed)
	reportAdapter("adapter_connection_lost")
	assertTerminalFailure(t, built, semdriver.FailureTransportClosed, "connection lost (adapter_connection_lost)")

	reportAdapter("proxy_listener_failed")
	assertTerminalFailure(t, built, semdriver.FailureTransportClosed, "connection lost (adapter_connection_lost)")
	if built.TerminalFailure() != signal {
		t.Fatal("terminal failure channel changed after the first signal")
	}
}

func TestProxyClassLossSignalsFailure(t *testing.T) {
	wire, peer := terminalFailurePipe(t)
	go func() {
		var init [2]byte
		if _, err := io.ReadFull(peer, init[:]); err != nil {
			return
		}
		reply := transport.EncodeENH(transport.ENHResResetted, 1)
		if _, err := peer.Write(reply[:]); err == nil {
			_, _ = io.Copy(io.Discard, peer)
		}
	}()
	built, session := constructSubstrateFixture(t, NewFactory(), "enh", `{"protocol":"enh","address":"synthetic-active","scan_source":49}`, "")
	built.cfg.TransportConfig.Dial = func(context.Context, string, string, time.Duration) (net.Conn, error) {
		return wire, nil
	}
	startSteppedPassFixture(t, built, session)
	waitTerminalFailureRead(t, wire, 1)
	assertNoTerminalFailure(t, built)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := built.substrate.Bus.Send(ctx, protocol.Frame{Source: 0x31, Target: 0x08, Primary: 0x07})
		result <- err
	}()
	waitTerminalFailureRead(t, wire, 2)
	if err := peer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, buserrors.ErrTransportClosed) {
		t.Fatalf("bus read = %v, want closed transport", err)
	}
	assertTerminalFailure(t, built, semdriver.FailureTransportClosed, "connection lost (transport_closed)")
}

func TestLossBeforeMonitoringIsObserved(t *testing.T) {
	lost := make(chan transport.LossTrigger, 1)
	lost <- transport.LossTriggerAdapterConnectionLost
	close(lost)
	built := startTerminalFailureFixture(t, func(failure *terminalFailure) {
		failure.attachAdapter(lost)
		failure.report(transport.LossTriggerTransportClosed, buserrors.ErrTransportClosed)
	})
	assertTerminalFailure(t, built, semdriver.FailureTransportClosed, "connection lost (adapter_connection_lost)")
}

func TestPassiveReadFailureSignalsTerminalFailure(t *testing.T) {
	for _, lane := range []struct {
		name, options string
	}{
		{"broadcast only", `{"broadcast_listen":true}`},
		{"observe first", passiveStateOptions},
	} {
		t.Run(lane.name, func(t *testing.T) {
			t.Run("timeout then connection loss", func(t *testing.T) {
				wire, peer := terminalFailurePipe(t)
				wire.timeoutFirst = true
				built := startTerminalFailurePassive(t, NewFactory(), lane.options, wire)
				waitTerminalFailureRead(t, wire, 2)
				assertNoTerminalFailure(t, built)

				if err := peer.Close(); err != nil {
					t.Fatal(err)
				}
				assertTerminalFailure(t, built, semdriver.FailureTransportClosed, "connection lost (transport_closed)")
			})
			t.Run("cancel while reading", func(t *testing.T) {
				wire, _ := terminalFailurePipe(t)
				built := startTerminalFailurePassive(t, NewFactory(), lane.options, wire)
				waitTerminalFailureRead(t, wire, 1)
				built.passive.cancel()
				if err := built.passive.reconstructor.Close(); err != nil {
					t.Fatal(err)
				}
				assertNoTerminalFailure(t, built)
				assertSubstrateStop(t, built)
				assertNoTerminalFailure(t, built)
			})
		})
	}
}

func TestRebuiltInstanceReadsItsOwnPassiveTransport(t *testing.T) {
	factory := NewFactory()
	firstWire, firstPeer := terminalFailurePipe(t)
	first := startTerminalFailurePassive(t, factory, passiveStateOptions, firstWire)
	waitTerminalFailureRead(t, firstWire, 1)
	if err := firstPeer.Close(); err != nil {
		t.Fatal(err)
	}
	assertTerminalFailure(t, first, semdriver.FailureTransportClosed, "connection lost (transport_closed)")
	assertSubstrateStop(t, first)

	nextWire, nextPeer := terminalFailurePipe(t)
	next := startTerminalFailurePassive(t, factory, passiveStateOptions, nextWire)
	waitTerminalFailureRead(t, nextWire, 1)
	if first.key != next.key || first.TerminalFailure() == next.TerminalFailure() {
		t.Fatal("rebuild did not create an independent signal for the same instance key")
	}
	assertNoTerminalFailure(t, next)
	if err := nextPeer.Close(); err != nil {
		t.Fatal(err)
	}
	assertTerminalFailure(t, next, semdriver.FailureTransportClosed, "connection lost (transport_closed)")
}

func TestTerminalFailureDetailNamesItsTrigger(t *testing.T) {
	for _, tc := range []struct {
		trigger transport.LossTrigger
		class   semdriver.FailureClass
		cause   string
	}{
		{transport.LossTriggerAdapterConnectionLost, semdriver.FailureTransportClosed, "connection lost (adapter_connection_lost)"},
		{transport.LossTriggerTransportClosed, semdriver.FailureTransportClosed, "connection lost (transport_closed)"},
		{transport.LossTriggerProxyListenerFailed, semdriver.FailureOther, "connection lost (proxy_listener_failed)"},
		{transport.LossTriggerProviderFailed, semdriver.FailureOther, "connection lost (provider_failed)"},
	} {
		t.Run(string(tc.trigger), func(t *testing.T) {
			built := startTerminalFailureFixture(t, func(failure *terminalFailure) {
				failure.report(tc.trigger, errors.New("synthetic transport error"))
			})
			assertTerminalFailure(t, built, tc.class, tc.cause)
		})
	}
}

func startTerminalFailureFixture(t *testing.T, duringOpen func(*terminalFailure)) *instance {
	t.Helper()
	factory := NewFactory()
	factory.open = func(ctx context.Context, _ owner.Config) (owner.Substrate, error) {
		duringOpen(terminalFailureFromContext(ctx))
		return owner.Substrate{}, nil
	}
	built, session := constructSubstrateFixture(t, factory, "failure", ownedSubstrateDocument, "")
	startSteppedPassFixture(t, built, session)
	return built
}

func startTerminalFailurePassive(t *testing.T, factory *Factory, options string, passive net.Conn) *instance {
	t.Helper()
	built, session := constructSubstrateFixture(t, factory, "passive", passiveFixtureTransport, options)
	if err := factory.AwaitAdmission(built.key); err != nil {
		t.Fatal(err)
	}
	active, _ := terminalFailurePipe(t)
	var dials atomic.Int32
	built.cfg.TransportConfig.Dial = func(context.Context, string, string, time.Duration) (net.Conn, error) {
		switch dials.Add(1) {
		case 1:
			return active, nil
		case 2:
			return passive, nil
		default:
			return nil, errors.New("synthetic connection unavailable")
		}
	}
	startSteppedPassFixture(t, built, session)
	return built
}

type terminalFailureConn struct {
	net.Conn
	read         atomic.Int32
	reads        chan int32
	timeoutFirst bool
}

func terminalFailurePipe(t *testing.T) (*terminalFailureConn, net.Conn) {
	t.Helper()
	conn, peer := net.Pipe()
	t.Cleanup(func() { _ = conn.Close() })
	t.Cleanup(func() { _ = peer.Close() })
	return &terminalFailureConn{Conn: conn, reads: make(chan int32, 2)}, peer
}

func (conn *terminalFailureConn) Read(buffer []byte) (int, error) {
	read := conn.read.Add(1)
	if read <= 2 {
		conn.reads <- read
	}
	if read == 1 && conn.timeoutFirst {
		return 0, os.ErrDeadlineExceeded
	}
	return conn.Conn.Read(buffer)
}

func waitTerminalFailureRead(t *testing.T, conn *terminalFailureConn, want int32) {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		select {
		case got := <-conn.reads:
			if got >= want {
				return
			}
		case <-timer.C:
			t.Fatalf("connection never started read %d", want)
		}
	}
}

func assertNoTerminalFailure(t *testing.T, built *instance) {
	t.Helper()
	signal := built.TerminalFailure()
	if signal == nil {
		t.Fatal("started instance has no terminal failure channel")
	}
	select {
	case <-signal:
		t.Fatalf("unexpected terminal failure: %+v", built.TerminalFailureDetail())
	default:
	}
	if detail := built.TerminalFailureDetail(); detail != (semdriver.FailureDetail{}) {
		t.Fatalf("terminal failure detail without a signal: %+v", detail)
	}
}

func assertTerminalFailure(t *testing.T, built *instance, class semdriver.FailureClass, cause string) {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case _, open := <-built.TerminalFailure():
		if open {
			t.Fatal("terminal failure sent a value instead of closing the channel")
		}
	case <-timer.C:
		t.Fatal("instance did not signal terminal failure")
	}
	want := semdriver.FailureDetail{Class: class, Cause: cause}
	if got := built.TerminalFailureDetail(); got != want {
		t.Fatalf("terminal failure detail = %+v, want %+v", got, want)
	}
}
