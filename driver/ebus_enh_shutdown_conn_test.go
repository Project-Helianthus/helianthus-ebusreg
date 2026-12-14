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

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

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
	// heldDeadline is the deadline of the held call; it is written before deadlineEntered closes.
	heldDeadline time.Time
	// expired, when set, closes once a deadline in the past reaches the connection.
	expired     chan struct{}
	expiredOnce sync.Once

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
		c.heldDeadline = deadline
		close(c.deadlineEntered)
		<-c.deadlineRelease
	}
	err := c.Conn.SetWriteDeadline(deadline)
	if c.expired != nil && !deadline.IsZero() && deadline.Before(time.Now()) {
		c.expiredOnce.Do(func() { close(c.expired) })
	}
	return err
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
	stopStarted := time.Now()
	requireConfirmedWithin(t, built.Stop(context.Background()), stopStarted)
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
// not reach the peer once the expiry of the write deadline landed, even while the close of the connection is
// held; that expiry is best effort for already issued I/O and is not awaited by the fence.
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
		writeEntered: make(chan struct{}), writeRelease: releaseWrite, expired: make(chan struct{}),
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
	// The expiry of the dialed connection's write deadline runs beside the fence and never inside it.
	waitStartupSignal(t, conn.expired, "expired write deadline on the dialed connection")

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
	stopStarted := time.Now()
	requireConfirmedWithin(t, built.Stop(context.Background()), stopStarted)
	if got := peer.starts.Load(); got != 0 {
		t.Fatalf("arbitration requests on the wire after stop = %d, want 0", got)
	}
	if conn.closes.Load() != 1 {
		t.Fatalf("effective closes = %d, want 1", conn.closes.Load())
	}
}

// holdENHFenceDeadline starts the fixture, arms the hold on the next write deadline, starts the withdrawal
// and returns once the fence returned while the expiry is held inside the connection's SetWriteDeadline and
// the interrupting close reached the connection. Fence, suspension of admission and close proceed beside the
// held call; the caller releases it.
func holdENHFenceDeadline(t *testing.T) (*enhShutdownFixture, func()) {
	t.Helper()
	releaseDeadline := make(chan struct{})
	releaseDeadlineOnce := sync.OnceFunc(func() { close(releaseDeadline) })
	fixture := startENHShutdownFixture(t, false, func(c *countingENHConn) {
		c.entered = make(chan struct{})
		c.deadlineEntered, c.deadlineRelease = make(chan struct{}), releaseDeadline
	})
	t.Cleanup(releaseDeadlineOnce)
	fixture.conn.holdDeadline.Store(true)

	fenced := make(chan struct{})
	go func() {
		fixture.built.FenceWithdrawal()
		close(fenced)
	}()
	waitStartupSignal(t, fixture.conn.deadlineEntered, "fence expiry held in the write deadline of the connection")
	waitStartupSignal(t, fenced, "fence return while the write deadline is held")
	waitStartupSignal(t, fixture.conn.entered, "close of the connection while the write deadline is held")
	if !fixture.conn.heldDeadline.Before(time.Now()) {
		t.Fatalf("the held call was not the expiry of the fence: %s", fixture.conn.heldDeadline)
	}
	fixture.built.mu.Lock()
	state := fixture.built.admissionState
	fixture.built.mu.Unlock()
	if state != "" {
		t.Fatalf("admission state after the fence = %q", state)
	}
	return fixture, releaseDeadlineOnce
}

// A connection that stalls in SetWriteDeadline must delay neither the fence, the suspension of admission nor
// the interrupting close, but the expiry is work of the shutdown: while it is held Stop does not confirm and
// no successor starts, and the predecessor joins and a successor starts once it returned.
func TestENHFenceNeverWaitsForTheWriteDeadline(t *testing.T) {
	fixture, releaseDeadline := holdENHFenceDeadline(t)

	stop := stopInBackground(fixture.built)
	report := receiveStopReport(t, stop)
	if report.Confirmed || report.Err == nil ||
		!errors.Is(report.Err, context.DeadlineExceeded) ||
		!strings.Contains(report.Err.Error(), "transport close was not proven") {
		t.Fatalf("Stop with the write deadline held = %+v", report)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	replacement, err := fixture.built.factory.Construct(ctx, fixture.plan)
	cancel()
	if replacement != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Construct while the write deadline was held = %v, %v", replacement, err)
	}
	if scanSignalClosed(fixture.built.run.joined) {
		t.Fatal("the generation joined while its write deadline expiry was held")
	}

	releaseDeadline()
	waitStartupSignal(t, fixture.built.run.joined, "predecessor join")
	ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	next, err := fixture.built.factory.Construct(ctx, fixture.plan)
	if err != nil || next == nil || next == semdriver.Instance(fixture.built) {
		t.Fatalf("Construct after the write deadline returned = %v, %v", next, err)
	}
	fixture.requireRetired(t)
}

// A write deadline expiry that returns within the close proof budget leaves Stop confirmed.
func TestENHStopConfirmsWhenTheWriteDeadlineReturnsInTheBudget(t *testing.T) {
	fixture, releaseDeadline := holdENHFenceDeadline(t)

	stopStarted := time.Now()
	stop := stopInBackground(fixture.built)
	releaseDeadline()
	requireConfirmedWithin(t, receiveStopReport(t, stop), stopStarted)
	fixture.requireRetired(t)
}

// heldLossObserver holds the first loss callback open until released and counts every event.
type heldLossObserver struct {
	entered, release chan struct{}
	started, lost    atomic.Int32
	order            chan string
}

func (o *heldLossObserver) Started(int)                         { o.started.Add(1); o.order <- "started" }
func (o *heldLossObserver) Failed(string, string, string, bool) {}
func (o *heldLossObserver) Lost(string, int) {
	o.order <- "lost"
	if o.lost.Add(1) == 1 {
		close(o.entered)
		<-o.release
	}
}

// A synchronous loss callback that is still running must not hold the fence: the fence retires the wire,
// suspends admission and returns, while the callback is held open, and the loss is reported exactly once,
// after the start.
func TestENHFenceNeverWaitsForTheLossCallback(t *testing.T) {
	observer := &heldLossObserver{entered: make(chan struct{}), release: make(chan struct{}), order: make(chan string, 4)}
	releaseLoss := sync.OnceFunc(func() { close(observer.release) })
	defer releaseLoss()
	fixture := startShutdownFixtureObserved(t, enhShutdownDocument, false, true, observer, nil)
	built := fixture.built
	reported := make(chan struct{})
	go func() {
		built.failure.Load().report(transport.LossTriggerTransportClosed, nil)
		close(reported)
	}()
	waitStartupSignal(t, observer.entered, "loss callback")
	fenced := make(chan struct{})
	go func() {
		built.FenceWithdrawal()
		close(fenced)
	}()
	select {
	case <-fenced:
	case <-time.After(2 * time.Second):
		releaseLoss()
		t.Fatal("the fence waited for the synchronous loss callback")
	}
	if !built.enh.gate.retirement.retired.Load() {
		t.Fatal("the fence returned without retiring the wire")
	}
	if err := built.factory.Admit(built.key, 0x31, 0x15); err == nil {
		t.Fatal("admission was accepted after the fence closed the connection")
	}
	releaseLoss()
	waitStartupSignal(t, reported, "loss report")
	if got := []string{<-observer.order, <-observer.order}; got[0] != "started" || got[1] != "lost" {
		t.Fatalf("observer order = %v, want start before loss", got)
	}
	built.failure.Load().report(transport.LossTriggerTransportClosed, nil)
	if observer.started.Load() != 1 || observer.lost.Load() != 1 {
		t.Fatalf("started=%d lost=%d, want one each", observer.started.Load(), observer.lost.Load())
	}
	stopStarted := time.Now()
	report := built.Stop(context.Background())
	if !report.Confirmed || report.Err != nil || time.Since(stopStarted) >= stopDrainTimeout {
		t.Fatalf("Stop = %+v", report)
	}
}
