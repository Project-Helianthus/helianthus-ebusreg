package driver

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// enhShutdownDocument selects the owned ENH transport with a read timeout that is an ordinary supported
// value and is longer than the two-second drain bound of a stop.
const enhShutdownDocument = `{"protocol":"enh","network":"unix","address":"synthetic-enh","scan_source":49,"read_timeout":"10s"}`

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
	return startShutdownFixtureWith(t, document, respond, false, configure)
}

// startShutdownFixtureWith optionally opts the instance into manual admission before it starts.
func startShutdownFixtureWith(t *testing.T, document string, respond, admission bool, configure func(*countingENHConn)) *enhShutdownFixture {
	t.Helper()
	return startShutdownFixtureObserved(t, document, respond, admission, nil, configure)
}

// startShutdownFixtureObserved registers the attempt observer, when set, before the instance starts.
func startShutdownFixtureObserved(t *testing.T, document string, respond, admission bool, observer AttemptObserver, configure func(*countingENHConn)) *enhShutdownFixture {
	t.Helper()
	factory := NewFactory()
	plans, err := factory.Plan(semdriver.Config{
		Instance: "enh-shutdown", Enabled: true, Transport: []byte(document),
	})
	if err != nil || len(plans) != 1 {
		t.Fatalf("Plan: %v, %v", plans, err)
	}
	built := constructHeld(t, factory, plans[0])
	if observer != nil {
		if err := factory.AttachAttemptObserver(built.key, observer); err != nil {
			t.Fatal(err)
		}
	}
	if admission {
		awaitFactoryAdmission(t, built)
	}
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

// retiredDeadlineStallConn closes normally and stalls only on the expired write deadline a retirement sets,
// until released. Ordinary deadlines pass through.
type retiredDeadlineStallConn struct {
	*countingENHConn
	retired chan struct{}
	release chan struct{}
	once    sync.Once
}

func (c *retiredDeadlineStallConn) SetWriteDeadline(deadline time.Time) error {
	if !deadline.IsZero() && deadline.Before(time.Now()) {
		c.once.Do(func() { close(c.retired) })
		<-c.release
	}
	return c.countingENHConn.SetWriteDeadline(deadline)
}

// A start that fails after the connection initialized is rolled back before anything was admitted: it returns
// the original registration error, closes the connection once and frees the key without launching, or waiting
// for, a write deadline call on the retired connection.
func TestENHFailedStartRollsBackWithoutAWriteDeadlineCall(t *testing.T) {
	factory := NewFactory()
	plans, err := factory.Plan(semdriver.Config{Instance: "enh-rollback", Enabled: true, Transport: []byte(enhShutdownDocument)})
	if err != nil || len(plans) != 1 {
		t.Fatalf("Plan: %v, %v", plans, err)
	}
	built := constructHeld(t, factory, plans[0])
	peer, host := newEnhShutdownPeer(t, true)
	stall := &retiredDeadlineStallConn{
		countingENHConn: &countingENHConn{Conn: host},
		retired:         make(chan struct{}),
		release:         make(chan struct{}),
	}
	releaseStall := sync.OnceFunc(func() { close(stall.release) })
	t.Cleanup(releaseStall)
	built.cfg.TransportConfig.Dial = func(context.Context, string, string, time.Duration) (net.Conn, error) {
		return stall, nil
	}
	rejected := errors.New("native registration rejected")
	session := newIndexedSession(built.key)
	session.registry = &rejectingAdmissionRegistry{NativeRegistry: session.registry, err: rejected}

	failed := make(chan error, 1)
	go func() { failed <- built.Start(context.Background(), session) }()
	select {
	case err := <-failed:
		if !errors.Is(err, rejected) {
			t.Fatalf("Start = %v, want the registration error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("failed Start waited for a write deadline call on the retired connection")
	}
	if peer.inits.Load() != 1 {
		t.Fatalf("initialization requests = %d, want 1", peer.inits.Load())
	}
	if stall.closes.Load() != 1 {
		t.Fatalf("effective closes = %d, want 1", stall.closes.Load())
	}
	select {
	case <-stall.retired:
		t.Fatal("the rollback launched a write deadline call for work that was never admitted")
	default:
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	next, err := factory.Construct(ctx, plans[0])
	if err != nil || next == nil || next == semdriver.Instance(built) {
		t.Fatalf("Construct after the failed start = %v, %v", next, err)
	}
}

// The expiry is reported by the completion of its own deadline call: once the Close and the deadline call both
// returned, the outcome never reports the expiry as running while the shutdown has yet to publish its combined
// completion.
func TestENHShutdownOutcomeReportsExpiryByItsOwnCompletion(t *testing.T) {
	closeErr := errors.New("synthetic close failure")
	ended := make(chan struct{})
	close(ended)
	shutdown := &enhShutdown{closed: ended, expiry: ended, done: make(chan struct{}), err: closeErr}
	returned, err, running := shutdown.outcome()
	if !returned || !errors.Is(err, closeErr) || running {
		t.Fatalf("outcome = %v, %v, %v; want the close error and no running expiry", returned, err, running)
	}
	pending := &enhShutdown{closed: ended, expiry: make(chan struct{}), done: make(chan struct{}), err: closeErr}
	if returned, _, running := pending.outcome(); !returned || !running {
		t.Fatalf("outcome with a deadline call outstanding = %v, %v", returned, running)
	}
}
