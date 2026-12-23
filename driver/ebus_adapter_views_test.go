package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"reflect"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/adaptermux/v8classifier"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestAdapterDiagnosticsResolveTheCurrentInstance(t *testing.T) {
	t.Setenv(v8classifier.EnvVarName, "shadow")
	factory := NewFactory()
	first, peer := constructAdapterViewFixture(t, factory, "primary", true)
	views := requireAdapterDiagnostics(t, factory, "primary")
	assertAdapterViewState(t, factory, "primary", false)
	assertInactiveAdapterDiagnostics(t, views, 0)
	startSteppedPassFixture(t, first, newIndexedSession(first.key))
	assertAdapterViewState(t, factory, "primary", true)
	endAdapterViewTransaction(t, first, peer(), 0x31, 0x08)
	assertRolloutTotals(t, views, BusRolloutCounters{})
	firstEvents, firstDropped := recordAdapterShadowFaults(t, first, time.Unix(1, 0), 300)
	if firstDropped == 0 {
		t.Fatal("synthetic events did not overflow the classifier buffer")
	}
	assertAdapterAdminEvents(t, views, firstEvents, firstDropped, true)
	assertAdapterTotals(t, views, 1, 300)

	other, otherPeer := constructAdapterViewFixture(t, factory, "secondary", false)
	otherViews := requireAdapterDiagnostics(t, factory, "secondary")
	assertInactiveAdapterDiagnostics(t, otherViews, 0)
	assertAdapterTotals(t, otherViews, 0, 0)
	startSteppedPassFixture(t, other, newIndexedSession(other.key))
	assertAdapterViewState(t, factory, "secondary", false)
	endAdapterViewTransaction(t, other, otherPeer(), 0x32, 0x15)
	otherEvents, otherDropped := recordAdapterShadowFaults(t, other, time.Unix(2, 0), 2)
	assertAdapterAdminEvents(t, otherViews, otherEvents, otherDropped, false)
	assertAdapterTotals(t, otherViews, 1, 2)
	assertAdapterTotals(t, views, 1, 300)

	first.FenceWithdrawal()
	assertAdapterViewState(t, factory, "primary", false)
	assertSubstrateStop(t, first)
	assertInactiveAdapterDiagnostics(t, views, 1)
	assertAdapterTotals(t, views, 1, 300)

	next, nextPeer := constructAdapterViewFixture(t, factory, "primary", false)
	assertInactiveAdapterDiagnostics(t, views, 1)
	assertAdapterTotals(t, views, 1, 300)
	startSteppedPassFixture(t, next, newIndexedSession(next.key))
	assertAdapterViewState(t, factory, "primary", false)
	endAdapterViewTransaction(t, next, nextPeer(), 0x33, 0x26)
	nextEvents, nextDropped := recordAdapterShadowFaults(t, next, time.Unix(3, 0), 2)
	assertAdapterAdminEvents(t, views, nextEvents, nextDropped, false)
	assertAdapterTotals(t, views, 2, 302)
	assertSubstrateStop(t, next)
	assertInactiveAdapterDiagnostics(t, views, 2)
	assertAdapterTotals(t, views, 2, 302)
	assertAdapterTotals(t, otherViews, 1, 2)
}

func TestFactoryAdapterViewsForNonAdapterAndUnknownInstances(t *testing.T) {
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{}, nil
	})
	if _, err := factory.ProxyReady("unknown"); err == nil {
		t.Fatal("ProxyReady accepted an unknown instance")
	}
	if _, err := factory.AdapterDiagnostics("unknown"); err == nil {
		t.Fatal("AdapterDiagnostics accepted an unknown instance")
	}
	plan := planInstance(t, factory, "no-adapter", 0x31, time.Hour)
	views := requireAdapterDiagnostics(t, factory, "no-adapter")
	assertAdapterViewState(t, factory, "no-adapter", false)
	assertInactiveAdapterDiagnostics(t, views, 0)
	built := constructHeld(t, factory, plan)
	startSteppedPassFixture(t, built, newIndexedSession(plan.Instance))
	assertAdapterViewState(t, factory, "no-adapter", false)
	assertInactiveAdapterDiagnostics(t, views, 0)
	assertAdapterTotals(t, views, 0, 0)
	assertSubstrateStop(t, built)
	assertAdapterViewState(t, factory, "no-adapter", false)
}

func requireAdapterDiagnostics(t *testing.T, factory *Factory, key string) AdapterDiagnostics {
	t.Helper()
	views, err := factory.AdapterDiagnostics(key)
	if err != nil {
		t.Fatal(err)
	}
	return views
}

func assertAdapterViewState(t *testing.T, factory *Factory, key string, ready bool) {
	t.Helper()
	if got, err := factory.ProxyReady(key); err != nil || got != ready {
		t.Fatalf("ProxyReady(%q) = %t, %v, want %t", key, got, err, ready)
	}
}

func assertInactiveAdapterDiagnostics(t *testing.T, views AdapterDiagnostics, generation uint64) {
	t.Helper()
	if events, dropped := views.V8AdminEvents(true); len(events) != 0 || dropped != 0 {
		t.Fatalf("inactive generation admin events = %v, %d dropped", events, dropped)
	}
	if class := views.LastTxnClass(); class != "" {
		t.Fatalf("inactive generation last class = %q", class)
	}
	if id, write, read, class := views.ActiveTxnSnapshotForScan(); id != 0 || len(write) != 0 || len(read) != 0 || class != "" {
		t.Fatalf("inactive generation transaction = %d, %x, %x, %q", id, write, read, class)
	}
	if lead, suffix, got := views.LiveEscapePairFailures(); lead != 0 || suffix != 0 || got != generation {
		t.Fatalf("inactive generation escape failures = %d, %d, generation %d, want 0, 0, generation %d", lead, suffix, got, generation)
	}
}

func assertAdapterTotals(t *testing.T, views AdapterDiagnostics, ended, shadow uint64) {
	t.Helper()
	if got := views.CumulativeActiveTxnSnapshot().InactiveReasonCounts["reset"]; got != ended {
		t.Fatalf("cumulative reset total = %d, want %d", got, ended)
	}
	if got := views.V8ShadowWouldHaveDroppedTotal(); got != shadow {
		t.Fatalf("cumulative shadow total = %d, want %d", got, shadow)
	}
}

func constructAdapterViewFixture(t *testing.T, factory *Factory, key string, proxy bool) (*instance, func() net.Conn) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	options := json.RawMessage(`{"scan":false}`)
	if proxy {
		options = json.RawMessage(`{"scan":false,"proxy_listen":"127.0.0.1:0"}`)
	}
	plans, err := factory.Plan(semdriver.Config{
		Instance: key, Enabled: true, Options: options,
		Transport: json.RawMessage(fmt.Sprintf(`{"protocol":"adapter-direct","address":%q,"scan_source":49}`, listener.Addr().String())),
	})
	if err != nil || len(plans) != 1 {
		_ = listener.Close()
		t.Fatalf("Plan = %v, %v", plans, err)
	}
	var conn net.Conn
	var handshakeErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, handshakeErr = listener.Accept()
		if handshakeErr == nil {
			handshakeErr = serveAdapterViewHandshake(conn)
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-done
		if conn != nil {
			_ = conn.Close()
		}
	})
	return constructHeld(t, factory, plans[0]), func() net.Conn {
		t.Helper()
		waitStartupSignal(t, done, "adapter handshake")
		if handshakeErr != nil {
			t.Fatal(handshakeErr)
		}
		return conn
	}
}

func serveAdapterViewHandshake(conn net.Conn) error {
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return err
	}
	for _, reply := range [][2]byte{
		transport.EncodeENH(transport.ENHResResetted, 1),
		transport.EncodeENH(transport.ENHResInfo, 0),
	} {
		var request [2]byte
		if _, err := io.ReadFull(conn, request[:]); err != nil {
			return err
		}
		if _, err := conn.Write(reply[:]); err != nil {
			return err
		}
	}
	return nil
}

// grantAdapterViewArbitration wins one arbitration for source on the synthetic adapter.
func grantAdapterViewArbitration(t *testing.T, built *instance, peer net.Conn, source byte) {
	t.Helper()
	if err := peer.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	started := make(chan error, 1)
	go func() {
		started <- built.substrate.Transport.(interface{ StartArbitration(byte) error }).StartArbitration(source)
	}()
	stopSyn := make(chan struct{})
	synDone := make(chan struct{})
	go func() {
		defer close(synDone)
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		syn := transport.EncodeENH(transport.ENHResReceived, 0xAA)
		for {
			select {
			case <-stopSyn:
				return
			case <-ticker.C:
				if _, err := peer.Write(syn[:]); err != nil {
					return
				}
			}
		}
	}()
	var request [2]byte
	_, err := io.ReadFull(peer, request[:])
	close(stopSyn)
	<-synDone
	if err != nil {
		t.Fatal(err)
	}
	if want := transport.EncodeENH(transport.ENHReqStart, source); request != want {
		t.Fatalf("start arbitration request = %x, want %x", request, want)
	}
	writeAdapterViewEvent(t, peer, transport.EncodeENH(transport.ENHResStarted, source))
	select {
	case err := <-started:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("adapter arbitration did not finish")
	}
}

func endAdapterViewTransaction(t *testing.T, built *instance, peer net.Conn, source, target byte) {
	t.Helper()
	grantAdapterViewArbitration(t, built, peer, source)
	var request [2]byte
	if n, err := built.substrate.Transport.Write([]byte{target}); err != nil || n != 1 {
		t.Fatalf("adapter write = %d, %v", n, err)
	}
	if _, err := io.ReadFull(peer, request[:]); err != nil {
		t.Fatal(err)
	}
	if want := transport.EncodeENH(transport.ENHReqSend, target); request != want {
		t.Fatalf("send request = %x, want %x", request, want)
	}
	writeAdapterViewEvent(t, peer, transport.EncodeENH(transport.ENHResReceived, target))
	if got, err := built.substrate.Transport.ReadByte(); err != nil || got != target {
		t.Fatalf("adapter echo = %02x, %v, want %02x", got, err, target)
	}
	views := requireAdapterDiagnostics(t, built.factory, string(built.key))
	if id, writes, reads, _ := views.ActiveTxnSnapshotForScan(); id != 1 || !bytes.Equal(writes, []byte{target}) || !bytes.Equal(reads, []byte{target}) {
		t.Fatalf("live scan snapshot = %d, %x, %x, want 1, %02x, %02x", id, writes, reads, target, target)
	}
	writeAdapterViewEvent(t, peer, transport.EncodeENH(transport.ENHResResetted, 1))
	waitSubstrate(t, "adapter transaction reset", func() bool {
		return built.adapterMux.ActiveTxnSnapshot().InactiveReasonCounts["reset"] == 1
	})
	if got := views.LastTxnClass(); got != "echo_only_timeout" {
		t.Fatalf("last class after reset = %q, want echo_only_timeout", got)
	}
}

func writeAdapterViewEvent(t *testing.T, peer net.Conn, event [2]byte) {
	t.Helper()
	if _, err := peer.Write(event[:]); err != nil {
		t.Fatal(err)
	}
}

func recordAdapterShadowFaults(t *testing.T, built *instance, now time.Time, count int) ([]V8AdminEvent, uint64) {
	t.Helper()
	classifier := built.adapterMux.V8Classifier()
	for index := 0; index < count; index++ {
		at := now.Add(time.Duration(index) * time.Millisecond)
		classifier.Observe(transport.StreamEvent{Kind: transport.StreamEventStarted, Data: 0x71}, at)
		classifier.Observe(transport.StreamEvent{Kind: transport.StreamEventByte, Byte: 0xAA}, at)
		classifier.Observe(transport.StreamEvent{Kind: transport.StreamEventReset}, at)
	}
	events, dropped := classifier.PeekAdminEvents()
	if len(events) == 0 {
		t.Fatal("synthetic classifier stimulus produced no admin events")
	}
	want := make([]V8AdminEvent, len(events))
	for index, event := range events {
		want[index] = V8AdminEvent{At: event.At, Kind: event.Kind.String(), FSMState: event.FSMState.String(), Byte: event.Byte, WasEscaped: event.WasEscaped}
	}
	return want, dropped
}

func assertAdapterAdminEvents(t *testing.T, views AdapterDiagnostics, want []V8AdminEvent, wantDropped uint64, peek bool) {
	t.Helper()
	got, dropped := views.V8AdminEvents(peek)
	if !reflect.DeepEqual(got, want) || dropped != wantDropped {
		t.Fatalf("admin events = %d with %d dropped, want %d matching events with %d dropped", len(got), dropped, len(want), wantDropped)
	}
	after, afterDropped := views.V8AdminEvents(true)
	if peek {
		if !reflect.DeepEqual(after, got) || afterDropped != dropped {
			t.Fatal("peek changed the admin events or dropped count")
		}
	} else if len(after) != 0 || afterDropped != 0 {
		t.Fatal("drain did not clear the admin events and dropped count")
	}
}
