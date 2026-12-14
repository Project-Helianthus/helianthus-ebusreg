package driver

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// enhShutdownDocument selects the owned ENH transport with a read timeout that is an ordinary supported
// value and is longer than the two-second drain bound of a stop.
const enhShutdownDocument = `{"protocol":"enh","network":"unix","address":"synthetic-enh","scan_source":49,"read_timeout":"10s"}`

// enhShutdownPeer is a synthetic ENH endpoint: it answers initialization, counts and signals every
// arbitration request it reads, and answers none of them unless respond is set.
type enhShutdownPeer struct {
	respond   bool
	starts    atomic.Int32
	inits     atomic.Int32
	sends     atomic.Int32
	firstSeen chan struct{}
	seenOnce  sync.Once
	wire      net.Conn
	done      chan struct{}
}

func newEnhShutdownPeer(t *testing.T, respond bool) (*enhShutdownPeer, net.Conn) {
	t.Helper()
	host, wire := net.Pipe()
	peer := &enhShutdownPeer{respond: respond, firstSeen: make(chan struct{}), wire: wire, done: make(chan struct{})}
	go peer.serve()
	t.Cleanup(func() {
		_ = host.Close()
		_ = wire.Close()
		select {
		case <-peer.done:
		case <-time.After(2 * time.Second):
			t.Error("synthetic ENH peer did not exit")
		}
	})
	return peer, host
}

func (p *enhShutdownPeer) serve() {
	defer close(p.done)
	var first byte
	var pending bool
	buf := make([]byte, 64)
	for {
		n, err := p.wire.Read(buf)
		if err != nil {
			return
		}
		for _, b := range buf[:n] {
			if !pending {
				first, pending = b, true
				continue
			}
			pending = false
			frame, err := transport.DecodeENH(first, b)
			if err != nil {
				continue
			}
			switch frame.Command {
			case transport.ENHReqInit:
				p.inits.Add(1)
				p.reply(transport.ENHResResetted, frame.Data)
			case transport.ENHReqStart:
				p.starts.Add(1)
				p.seenOnce.Do(func() { close(p.firstSeen) })
				if p.respond {
					p.reply(transport.ENHResStarted, frame.Data)
				}
			case transport.ENHReqSend:
				p.sends.Add(1)
				if p.respond {
					p.reply(transport.ENHResReceived, frame.Data)
				}
			}
		}
	}
}

func (p *enhShutdownPeer) reply(command transport.ENHCommand, data byte) {
	wire := transport.EncodeENH(command, data)
	switch {
	case command == transport.ENHResResetted:
		_, _ = p.wire.Write(wire[:])
	case command == transport.ENHResReceived && data < 0x80:
		go func() { _, _ = p.wire.Write([]byte{data}) }()
	default:
		go func() { _, _ = p.wire.Write(wire[:]) }()
	}
}

// countingENHConn counts the closes that reach the connection and can hold or fail them.
type countingENHConn struct {
	net.Conn
	closes   atomic.Int32
	entered  chan struct{}
	gate     chan struct{}
	closeErr error
	once     sync.Once

	// Armed by a test: the next SetWriteDeadline signals deadlineEntered and waits for deadlineRelease.
	holdDeadline    atomic.Bool
	deadlineEntered chan struct{}
	deadlineRelease chan struct{}

	// Armed by a test: the next Write signals writeEntered and waits for writeRelease before it reaches the peer.
	holdWrite    atomic.Bool
	writeEntered chan struct{}
	writeRelease chan struct{}
}

func (c *countingENHConn) Write(payload []byte) (int, error) {
	if c.holdWrite.CompareAndSwap(true, false) {
		close(c.writeEntered)
		<-c.writeRelease
	}
	return c.Conn.Write(payload)
}

func (c *countingENHConn) SetWriteDeadline(deadline time.Time) error {
	if c.holdDeadline.CompareAndSwap(true, false) {
		close(c.deadlineEntered)
		<-c.deadlineRelease
	}
	return c.Conn.SetWriteDeadline(deadline)
}

func (c *countingENHConn) Close() error {
	c.closes.Add(1)
	c.once.Do(func() {
		if c.entered != nil {
			close(c.entered)
		}
	})
	if c.gate != nil {
		<-c.gate
	}
	return errors.Join(c.Conn.Close(), c.closeErr)
}

type enhShutdownFixture struct {
	built *instance
	plan  semdriver.InstancePlan
	peer  *enhShutdownPeer
	conn  *countingENHConn
	send  chan error
}

func startENHShutdownFixture(t *testing.T, respond bool, configure func(*countingENHConn)) *enhShutdownFixture {
	t.Helper()
	return startShutdownFixtureFor(t, enhShutdownDocument, respond, configure)
}

func startShutdownFixtureFor(t *testing.T, document string, respond bool, configure func(*countingENHConn)) *enhShutdownFixture {
	t.Helper()
	factory := NewFactory()
	plans, err := factory.Plan(semdriver.Config{
		Instance: "enh-shutdown", Enabled: true, Transport: []byte(document),
	})
	if err != nil || len(plans) != 1 {
		t.Fatalf("Plan: %v, %v", plans, err)
	}
	built := constructHeld(t, factory, plans[0])
	peer, host := newEnhShutdownPeer(t, respond)
	conn := &countingENHConn{Conn: host}
	if configure != nil {
		configure(conn)
	}
	built.cfg.TransportConfig.Dial = func(context.Context, string, string, time.Duration) (net.Conn, error) {
		return conn, nil
	}
	if err := built.Start(context.Background(), newIndexedSession(built.key)); err != nil {
		t.Fatal(err)
	}
	if peer.inits.Load() != 1 {
		t.Fatalf("initialization requests = %d, want 1", peer.inits.Load())
	}
	fixture := &enhShutdownFixture{built: built, plan: plans[0], peer: peer, conn: conn, send: make(chan error, 1)}
	go func() {
		_, err := built.substrate.Bus.Send(context.Background(), protocol.Frame{
			Source: 0x31, Target: 0x08, Primary: 0xB5, Secondary: 0x09, Data: []byte{0x0D, 0x02, 0x00},
		})
		fixture.send <- err
	}()
	waitStartupSignal(t, peer.firstSeen, "arbitration request on the synthetic wire")
	return fixture
}

func (f *enhShutdownFixture) requireRetired(t *testing.T) {
	t.Helper()
	if !scanSignalClosed(f.built.run.joined) || !scanSignalClosed(f.built.substrate.Bus.Done()) {
		t.Fatal("Stop confirmed before the instance and bus joined")
	}
	select {
	case err := <-f.send:
		if err == nil {
			t.Fatal("the outstanding request completed although its reply was withheld")
		}
	case <-time.After(time.Second):
		t.Fatal("the outstanding request did not end with the stop")
	}
	if got := f.peer.starts.Load(); got != 1 {
		t.Fatalf("arbitration requests on the wire = %d, want exactly the one outstanding at stop", got)
	}
	if got := f.conn.closes.Load(); got != 1 {
		t.Fatalf("effective closes = %d, want 1", got)
	}
}

func requireConfirmedWithin(t *testing.T, report semdriver.CloseReport, started time.Time) {
	t.Helper()
	if !report.Confirmed || report.Err != nil {
		t.Fatalf("Stop = %+v", report)
	}
	if elapsed := time.Since(started); elapsed >= stopDrainTimeout {
		t.Fatalf("Stop took %s, which is not below the drain bound", elapsed)
	}
}

func TestENHStopInterruptsOutstandingArbitration(t *testing.T) {
	t.Run("direct stop", func(t *testing.T) {
		fixture := startENHShutdownFixture(t, false, nil)
		started := time.Now()
		requireConfirmedWithin(t, fixture.built.Stop(context.Background()), started)
		fixture.requireRetired(t)
	})

	// A bare host:port whose host is named ens is an ordinary ENH network address, not an ens scheme.
	t.Run("direct stop on a host named ens", func(t *testing.T) {
		document := `{"protocol":"enh","network":"tcp","address":"ens:19002","scan_source":49,"read_timeout":"10s"}`
		fixture := startShutdownFixtureFor(t, document, false, nil)
		started := time.Now()
		requireConfirmedWithin(t, fixture.built.Stop(context.Background()), started)
		fixture.requireRetired(t)
	})

	// A Unix socket path that merely begins with "ens:/" is not an ens endpoint URI: the library reads it as
	// a literal address, so the connection keeps its early interruption.
	t.Run("direct stop on a unix path beginning with the ens scheme", func(t *testing.T) {
		document := `{"protocol":"enh","network":"unix","address":"ens:/adapter.sock","scan_source":49,"read_timeout":"10s"}`
		fixture := startShutdownFixtureFor(t, document, false, nil)
		started := time.Now()
		requireConfirmedWithin(t, fixture.built.Stop(context.Background()), started)
		fixture.requireRetired(t)
	})

	t.Run("withdrawal then stop", func(t *testing.T) {
		fixture := startENHShutdownFixture(t, false, nil)
		started := time.Now()
		fixture.built.FenceWithdrawal()
		waitSubstrate(t, "interrupted arbitration", func() bool { return fixture.conn.closes.Load() == 1 })
		requireConfirmedWithin(t, fixture.built.Stop(context.Background()), started)
		fixture.requireRetired(t)
		if report := fixture.built.Stop(context.Background()); !report.Confirmed || report.Err != nil {
			t.Fatalf("repeat Stop = %+v", report)
		}
		if fixture.conn.closes.Load() != 1 {
			t.Fatalf("repeat Stop closed again: %d", fixture.conn.closes.Load())
		}
	})

	t.Run("overlapping callers", func(t *testing.T) {
		fixture := startENHShutdownFixture(t, false, nil)
		started := time.Now()
		reports := make(chan semdriver.CloseReport, 3)
		for range 3 {
			go func() { reports <- fixture.built.Stop(context.Background()) }()
		}
		for range 3 {
			requireConfirmedWithin(t, receiveStopReport(t, reports), started)
		}
		fixture.requireRetired(t)
	})

	t.Run("cancelled caller", func(t *testing.T) {
		release := make(chan struct{})
		releaseClose := sync.OnceFunc(func() { close(release) })
		fixture := startENHShutdownFixture(t, false, func(c *countingENHConn) {
			c.gate, c.entered = release, make(chan struct{})
		})
		defer releaseClose()
		started := time.Now()
		stopping := stopInBackground(fixture.built)
		waitStartupSignal(t, fixture.conn.entered, "close of the connection")
		cancelled, cancel := context.WithCancel(context.Background())
		cancel()
		if report := fixture.built.Stop(cancelled); report.Confirmed || !errors.Is(report.Err, context.Canceled) {
			t.Fatalf("cancelled caller returned %+v, want unconfirmed context.Canceled", report)
		}
		releaseClose()
		requireConfirmedWithin(t, receiveStopReport(t, stopping), started)
		requireConfirmedWithin(t, fixture.built.Stop(context.Background()), started)
		fixture.requireRetired(t)
	})

	t.Run("responding peer", func(t *testing.T) {
		fixture := startENHShutdownFixture(t, true, nil)
		// The peer delivered its reply to the arbitration: the exchange went on to send its first byte.
		waitSubstrate(t, "reply of the responding peer consumed", func() bool { return fixture.peer.sends.Load() >= 1 })
		started := time.Now()
		requireConfirmedWithin(t, fixture.built.Stop(context.Background()), started)
		select {
		case <-fixture.send:
		case <-time.After(time.Second):
			t.Fatal("the in-flight request did not end with the stop")
		}
		if !scanSignalClosed(fixture.built.run.joined) || !scanSignalClosed(fixture.built.substrate.Bus.Done()) {
			t.Fatal("Stop confirmed before the instance and bus joined")
		}
		if got := fixture.peer.starts.Load(); got != 1 {
			t.Fatalf("arbitration requests on the wire = %d, want 1", got)
		}
		if got := fixture.conn.closes.Load(); got != 1 {
			t.Fatalf("effective closes = %d, want 1", got)
		}
	})

	t.Run("failed close is reported once and stays unconfirmed", func(t *testing.T) {
		closeErr := errors.New("synthetic close failure")
		fixture := startENHShutdownFixture(t, false, func(c *countingENHConn) { c.closeErr = closeErr })
		fixture.built.FenceWithdrawal()
		waitSubstrate(t, "interrupted arbitration", func() bool { return fixture.conn.closes.Load() == 1 })
		report := fixture.built.Stop(context.Background())
		if report.Confirmed || !errors.Is(report.Err, closeErr) {
			t.Fatalf("Stop after a failed fence close = %+v", report)
		}
		if again := fixture.built.Stop(context.Background()); again.Confirmed || !errors.Is(again.Err, closeErr) {
			t.Fatalf("repeat Stop = %+v", again)
		}
		fixture.requireRetired(t)
	})
}

// The pinned transport library builds the ENS transport as the ENH transport type, so only the
// configured protocol keeps an owned ens connection out of the early interruption.
func TestENSWithdrawalLeavesTheConnectionOpenUntilStop(t *testing.T) {
	documents := map[string]string{
		"protocol":   `{"protocol":"ens","network":"unix","address":"synthetic-ens","scan_source":49,"read_timeout":"10s"}`,
		"ens scheme": `{"protocol":"enh","network":"tcp","address":"ens://127.0.0.1:19002","scan_source":49,"read_timeout":"10s"}`,
	}
	for name, document := range documents {
		t.Run(name, func(t *testing.T) {
			fixture := startShutdownFixtureFor(t, document, false, nil)
			fixture.built.FenceWithdrawal()
			time.Sleep(300 * time.Millisecond)
			if closes := fixture.conn.closes.Load(); closes != 0 {
				t.Fatalf("withdrawal closed an owned ens connection: closes=%d", closes)
			}
			select {
			case err := <-fixture.send:
				t.Fatalf("withdrawal ended the outstanding ens request early: %v", err)
			default:
			}
			report := fixture.built.Stop(context.Background())
			if report.Confirmed || report.Err == nil {
				t.Fatalf("Stop of a silent ens peer = %+v, want the unchanged unconfirmed result", report)
			}
			if closes := fixture.conn.closes.Load(); closes != 1 {
				t.Fatalf("Stop closed the ens connection %d times, want 1", closes)
			}
		})
	}
}

// The fence retires the wire gate before it returns, even while the close has not started or is held, so a
// request already queued in the bus worker cannot write from the retired generation.
func TestENHFenceRefusesWireRequestsBeforeTheCloseRuns(t *testing.T) {
	host, wire := net.Pipe()
	defer func() { _ = host.Close() }()
	defer func() { _ = wire.Close() }()
	gate := &enhWireGate{ENHTransport: transport.NewENHTransport(host, time.Second, time.Second), retirement: &enhRetirement{}}
	release := make(chan struct{})
	shutdown := newEnhShutdown(func() error {
		<-release
		return nil
	}, nil, gate)
	shutdown.fence()
	defer func() {
		close(release)
		_ = shutdown.close()
	}()
	refusals := map[string]func() error{
		"write":       func() error { _, err := gate.Write([]byte{0x31}); return err },
		"responder":   func() error { _, err := gate.SendResponderBytes([]byte{0x31}); return err },
		"arbitration": func() error { return gate.StartArbitration(0x31) },
		"request":     func() error { return gate.RequestStart(0x31) },
		"reconnect":   gate.Reconnect,
	}
	for name, call := range refusals {
		if err := call(); !errors.Is(err, ebuserrors.ErrTransportClosed) {
			t.Fatalf("%s after the fence = %v, want a closed transport", name, err)
		}
	}
	_ = wire.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	if n, err := wire.Read(make([]byte, 16)); n != 0 {
		t.Fatalf("bytes reached the wire after the fence: %d (%v)", n, err)
	}
}

func TestENHFenceNeverWaitsForTheConnection(t *testing.T) {
	release := make(chan struct{})
	releaseClose := sync.OnceFunc(func() { close(release) })
	fixture := startENHShutdownFixture(t, false, func(c *countingENHConn) {
		c.gate, c.entered = release, make(chan struct{})
	})
	defer releaseClose()

	fenced := make(chan struct{})
	go func() {
		fixture.built.FenceWithdrawal()
		close(fenced)
	}()
	waitStartupSignal(t, fixture.conn.entered, "close of the connection")
	waitStartupSignal(t, fenced, "fence return while the close is stalled")

	started := time.Now()
	stop := stopInBackground(fixture.built)
	report := receiveStopReport(t, stop)
	if elapsed := time.Since(started); elapsed < 3900*time.Millisecond {
		t.Fatalf("Stop took %s, want both bounds", elapsed)
	}
	if report.Confirmed || !errors.Is(report.Err, context.DeadlineExceeded) ||
		!strings.Contains(report.Err.Error(), "work did not drain") ||
		!strings.Contains(report.Err.Error(), "transport close was not proven") {
		t.Fatalf("Stop with a stalled close = %+v", report)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	replacement, err := fixture.built.factory.Construct(ctx, fixture.plan)
	cancel()
	if replacement != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Construct before the predecessor joined = %v, %v", replacement, err)
	}
	if scanSignalClosed(fixture.built.run.joined) {
		t.Fatal("the generation joined while its close was stalled")
	}

	releaseClose()
	waitStartupSignal(t, fixture.built.run.joined, "predecessor join")
	ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	next, err := fixture.built.factory.Construct(ctx, fixture.plan)
	if err != nil || next == nil || next == semdriver.Instance(fixture.built) {
		t.Fatalf("Construct after the predecessor joined = %v, %v", next, err)
	}
	if fixture.conn.closes.Load() != 1 || fixture.peer.starts.Load() != 1 {
		t.Fatalf("closes=%d starts=%d, want 1 and 1", fixture.conn.closes.Load(), fixture.peer.starts.Load())
	}
}

func TestENHShutdownJoinsFenceAndCloseIntoOneClose(t *testing.T) {
	var calls atomic.Int32
	closeErr := errors.New("synthetic")
	var order []string
	var mu sync.Mutex
	shutdown := newEnhShutdown(func() error {
		calls.Add(1)
		mu.Lock()
		order = append(order, "close")
		mu.Unlock()
		return closeErr
	}, func() {
		mu.Lock()
		order = append(order, "before")
		mu.Unlock()
	}, nil)
	shutdown.fence()
	shutdown.fence()
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() { defer wg.Done(); errs <- shutdown.close() }()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if !errors.Is(err, closeErr) {
			t.Fatalf("close lost the error: %v", err)
		}
	}
	if calls.Load() != 1 || strings.Join(order, ",") != "before,close" {
		t.Fatalf("calls=%d order=%v", calls.Load(), order)
	}
}

// The fence starts the close and stops failure reporting but never waits for the close.
func TestENHFenceDoesNotWaitForTheClose(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{})
	var stopped atomic.Bool
	shutdown := newEnhShutdown(func() error {
		close(entered)
		<-release
		return nil
	}, func() { stopped.Store(true) }, nil)
	fenced := make(chan struct{})
	go func() {
		shutdown.fence()
		close(fenced)
	}()
	select {
	case <-fenced:
	case <-time.After(50 * time.Millisecond):
		close(release)
		t.Fatal("the fence waited for a stalled close")
	}
	if !stopped.Load() {
		t.Fatal("the fence returned before failure reporting was stopped")
	}
	waitStartupSignal(t, entered, "close started by the fence")
	close(release)
	if err := shutdown.close(); err != nil {
		t.Fatal(err)
	}
}

// Withdrawal suspends admission while the connection close is held.
func TestENHWithdrawalSuspendsAdmissionWhileTheCloseIsHeld(t *testing.T) {
	release := make(chan struct{})
	releaseClose := sync.OnceFunc(func() { close(release) })
	fixture := startENHShutdownFixture(t, false, func(c *countingENHConn) {
		c.gate, c.entered = release, make(chan struct{})
	})
	defer releaseClose()
	// Release the held close, stop the instance and require the bus worker to end, so no run context outlives the test.
	t.Cleanup(func() {
		releaseClose()
		report := fixture.built.Stop(context.Background())
		if !report.Confirmed || report.Err != nil {
			t.Errorf("cleanup Stop = %+v", report)
		}
		select {
		case <-fixture.built.substrate.Bus.Done():
		case <-time.After(2 * time.Second):
			t.Error("bus did not finish after Stop")
		}
	})
	fenced := make(chan struct{})
	started := time.Now()
	go func() {
		fixture.built.FenceWithdrawal()
		close(fenced)
	}()
	waitStartupSignal(t, fixture.conn.entered, "close of the connection")
	waitStartupSignal(t, fenced, "fence return while the close is held")
	if elapsed := time.Since(started); elapsed >= 50*time.Millisecond {
		t.Fatalf("withdrawal took %s while the close was held", elapsed)
	}
	fixture.built.mu.Lock()
	state := fixture.built.admissionState
	fixture.built.mu.Unlock()
	if state != "" {
		t.Fatalf("admission state after the fence = %q", state)
	}
}

// A START that passed the method gate and waits at the write deadline of the connection must not reach the
// peer once the fence has returned, even while the close of the connection is held.
func TestENHFenceRefusesAStartWaitingAtTheWriteDeadline(t *testing.T) {
	releaseClose := make(chan struct{})
	releaseCloseOnce := sync.OnceFunc(func() { close(releaseClose) })
	releaseDeadline := make(chan struct{})
	releaseDeadlineOnce := sync.OnceFunc(func() { close(releaseDeadline) })
	factory := NewFactory()
	plans, err := factory.Plan(semdriver.Config{
		Instance: "enh-shutdown", Enabled: true, Transport: []byte(enhShutdownDocument),
	})
	if err != nil || len(plans) != 1 {
		t.Fatalf("Plan: %v, %v", plans, err)
	}
	built := constructHeld(t, factory, plans[0])
	peer, host := newEnhShutdownPeer(t, false)
	conn := &countingENHConn{
		Conn: host, gate: releaseClose, entered: make(chan struct{}),
		deadlineEntered: make(chan struct{}), deadlineRelease: releaseDeadline,
	}
	defer releaseCloseOnce()
	defer releaseDeadlineOnce()
	built.cfg.TransportConfig.Dial = func(context.Context, string, string, time.Duration) (net.Conn, error) {
		return conn, nil
	}
	if err := built.Start(context.Background(), newIndexedSession(built.key)); err != nil {
		t.Fatal(err)
	}
	if peer.inits.Load() != 1 {
		t.Fatalf("initialization requests = %d, want 1", peer.inits.Load())
	}
	conn.holdDeadline.Store(true)
	sent := make(chan error, 1)
	go func() {
		_, err := built.substrate.Bus.Send(context.Background(), protocol.Frame{
			Source: 0x31, Target: 0x08, Primary: 0xB5, Secondary: 0x09, Data: []byte{0x0D, 0x02, 0x00},
		})
		sent <- err
	}()
	waitStartupSignal(t, conn.deadlineEntered, "START held at the write deadline")

	fenced := make(chan struct{})
	go func() {
		built.FenceWithdrawal()
		close(fenced)
	}()
	waitStartupSignal(t, conn.entered, "close of the connection")
	waitStartupSignal(t, fenced, "fence return while the close is held")

	releaseDeadlineOnce()
	select {
	case err := <-sent:
		if err == nil {
			t.Fatal("the held START completed after the fence")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the held START did not end after the fence")
	}
	if conn.closes.Load() != 1 {
		t.Fatalf("effective closes = %d, want 1", conn.closes.Load())
	}
	releaseCloseOnce()
	requireConfirmedWithin(t, built.Stop(context.Background()), time.Now())
	select {
	case <-peer.done:
	case <-time.After(5 * time.Second):
		t.Fatal("synthetic ENH peer did not exit")
	}
	if got := peer.starts.Load(); got != 0 {
		t.Fatalf("arbitration requests that reached the peer after the fence = %d, want 0", got)
	}
}

// A START that passed every retirement check and is paused just before it reaches the dialed connection must
// not reach the peer once the fence has returned, even while the close of the connection is held.
func TestENHFenceRefusesAStartPausedBeforeTheWire(t *testing.T) {
	releaseClose := make(chan struct{})
	releaseCloseOnce := sync.OnceFunc(func() { close(releaseClose) })
	releaseWrite := make(chan struct{})
	releaseWriteOnce := sync.OnceFunc(func() { close(releaseWrite) })
	factory := NewFactory()
	plans, err := factory.Plan(semdriver.Config{
		Instance: "enh-shutdown", Enabled: true, Transport: []byte(enhShutdownDocument),
	})
	if err != nil || len(plans) != 1 {
		t.Fatalf("Plan: %v, %v", plans, err)
	}
	built := constructHeld(t, factory, plans[0])
	peer, host := newEnhShutdownPeer(t, false)
	conn := &countingENHConn{
		Conn: host, gate: releaseClose, entered: make(chan struct{}),
		writeEntered: make(chan struct{}), writeRelease: releaseWrite,
	}
	defer releaseCloseOnce()
	defer releaseWriteOnce()
	built.cfg.TransportConfig.Dial = func(context.Context, string, string, time.Duration) (net.Conn, error) {
		return conn, nil
	}
	if err := built.Start(context.Background(), newIndexedSession(built.key)); err != nil {
		t.Fatal(err)
	}
	if peer.inits.Load() != 1 {
		t.Fatalf("initialization requests = %d, want 1", peer.inits.Load())
	}
	conn.holdWrite.Store(true)
	sent := make(chan error, 1)
	go func() {
		_, err := built.substrate.Bus.Send(context.Background(), protocol.Frame{
			Source: 0x31, Target: 0x08, Primary: 0xB5, Secondary: 0x09, Data: []byte{0x0D, 0x02, 0x00},
		})
		sent <- err
	}()
	waitStartupSignal(t, conn.writeEntered, "START paused before the wire")

	fenced := make(chan struct{})
	go func() {
		built.FenceWithdrawal()
		close(fenced)
	}()
	waitStartupSignal(t, conn.entered, "close of the connection")
	waitStartupSignal(t, fenced, "fence return while the close is held")

	releaseWriteOnce()
	select {
	case err := <-sent:
		if err == nil {
			t.Fatal("the paused START completed after the fence")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the paused START did not end after the fence")
	}
	if got := peer.starts.Load(); got != 0 {
		t.Fatalf("arbitration requests that reached the peer after the fence = %d, want 0", got)
	}
	releaseCloseOnce()
	requireConfirmedWithin(t, built.Stop(context.Background()), time.Now())
	if got := peer.starts.Load(); got != 0 {
		t.Fatalf("arbitration requests on the wire after stop = %d, want 0", got)
	}
	if conn.closes.Load() != 1 {
		t.Fatalf("effective closes = %d, want 1", conn.closes.Load())
	}
}

// The default dial of the gated connection keeps the configured network and address and delivers the
// dialed TCP connection; the retirement then refuses writes at the connection.
func TestENHGatedDialKeepsTheDialedConnectionSettings(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			accepted <- conn
		}
	}()
	retirement := &enhRetirement{}
	conn, err := retirement.gatedDial(nil)(context.Background(), "tcp", listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	peer := <-accepted
	defer func() { _ = peer.Close() }()
	gated, ok := conn.(*enhGatedConn)
	if ok {
		_, ok = gated.Conn.(*net.TCPConn)
	}
	if !ok {
		t.Fatalf("dial delivered %T, want the gated connection", conn)
	}
	if conn.RemoteAddr().String() != listener.Addr().String() {
		t.Fatalf("remote address = %s, want %s", conn.RemoteAddr(), listener.Addr())
	}
	retirement.retired.Store(true)
	if _, err := conn.Write([]byte{1}); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("write after retirement = %v, want a closed connection", err)
	}
	if err := conn.SetWriteDeadline(time.Now()); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("write deadline after retirement = %v, want a closed connection", err)
	}
}
