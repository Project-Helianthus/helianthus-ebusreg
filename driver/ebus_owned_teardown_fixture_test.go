//go:build owned_teardown_fixture && !release

package driver

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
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

func TestOwnedTeardownFixtureJoinsGenerationTask(t *testing.T) {
	listener := listenOwnedTeardown(t)
	var peers sync.WaitGroup
	acceptDone := make(chan struct{})
	go func() {
		defer close(acceptDone)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			peers.Add(1)
			go func() {
				defer peers.Done()
				serveOwnedTeardownScan(conn)
			}()
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-acceptDone
		peers.Wait()
	})

	entered, cancelled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	successor := make(chan struct{})
	releaseTask := sync.OnceFunc(func() { close(release) })
	var tasks atomic.Int32
	original := NewFactory()
	factory := original.NewOwnedTeardownFixture(t, nil, func(ctx context.Context) {
		if tasks.Add(1) == 1 {
			close(entered)
			<-ctx.Done()
			close(cancelled)
			<-release
		} else {
			close(successor)
		}
	})
	if factory == original {
		t.Fatal("fixture reused the receiver factory")
	}
	plan := planOwnedTeardown(t, factory, "ebusd-tcp", listener, `{"scan":true,"startup_probe_targets":[8],"scan_interval":"10ms"}`)
	built := constructHeld(t, factory, plan)
	t.Cleanup(func() {
		releaseTask()
		_ = built.Stop(context.Background())
		if built.run != nil {
			waitStartupSignal(t, built.run.joined, "first generation cleanup")
		}
	})
	startOwnedTeardown(t, built)
	waitStartupSignal(t, entered, "background scan task entry")
	if scanSignalClosed(cancelled) {
		t.Fatal("background task entered with a cancelled context")
	}
	stopping := stopInBackground(built)
	waitStartupSignal(t, cancelled, "generation context cancellation")
	report := receiveStopReport(t, stopping)
	if report.Confirmed || !errors.Is(report.Err, context.DeadlineExceeded) || !strings.Contains(report.Err.Error(), "work did not drain") || strings.Contains(report.Err.Error(), "transport close") {
		t.Fatalf("Stop with joined task held = %+v, want the drain timeout only", report)
	}
	assertOwnedTeardownReplacementBlocked(t, built, plan)
	releaseTask()
	waitStartupSignal(t, built.run.joined, "generation retirement after task release")
	next := constructHeld(t, factory, plan)
	startOwnedTeardown(t, next)
	t.Cleanup(func() { assertSubstrateStop(t, next) })
	waitStartupSignal(t, successor, "successor background task")
}

func serveOwnedTeardownScan(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	commands := bufio.NewScanner(conn)
	for commands.Scan() {
		var reply string
		switch {
		case commands.Text() == "scan result":
			reply = "\n"
		case strings.HasPrefix(commands.Text(), "hex "):
			reply = fmt.Sprintf("%x\n\n", startupProbeReply(protocol.Frame{}))
		default:
			return
		}
		if _, err := io.WriteString(conn, reply); err != nil {
			return
		}
	}
}

func TestOwnedTeardownFixtureExpiresPartiallyWrittenNativeWrite(t *testing.T) {
	listener := listenOwnedTeardown(t)
	conn := &ownedTeardownWriteConn{
		progress: make(chan struct{}), resume: make(chan struct{}), deadline: make(chan error, 1),
		closeEntered: make(chan struct{}), releaseClose: make(chan struct{}),
	}
	resumeWrite := sync.OnceFunc(func() { close(conn.resume) })
	releaseClose := sync.OnceFunc(func() { close(conn.releaseClose) })
	defer resumeWrite()
	defer releaseClose()
	var decorations atomic.Int32
	factory := NewFactory().NewOwnedTeardownFixture(t, func(raw net.Conn) net.Conn {
		if decorations.Add(1) == 1 {
			conn.Conn = raw
			return conn
		}
		return raw
	}, nil)
	plan := planOwnedTeardown(t, factory, "enh", listener, `{"scan":false}`)
	built := constructHeld(t, factory, plan)
	peer := startOwnedTeardownENH(t, listener, built)
	t.Cleanup(func() {
		_ = built.Stop(context.Background())
		waitStartupSignal(t, built.run.joined, "ENH generation cleanup")
	})
	conn.armed.Store(true)
	written := make(chan error, 1)
	go func() {
		_, err := built.substrate.Transport.Write([]byte{0x31, 0x08})
		written <- err
	}()
	waitStartupSignal(t, conn.progress, "native write prefix sent")
	var prefix [2]byte
	if _, err := io.ReadFull(peer, prefix[:]); err != nil || prefix != transport.EncodeENH(transport.ENHReqSend, 0x31) {
		t.Fatalf("peer saw native write prefix %x, %v", prefix, err)
	}
	stopping := stopInBackground(built)
	waitStartupSignal(t, conn.closeEntered, "connection Close entry")
	if err := receiveOwnedTeardownError(t, conn.deadline); err != nil {
		t.Fatalf("connection deadline expiry failed: %v", err)
	}
	resumeWrite()
	if err := receiveOwnedTeardownError(t, written); !errors.Is(err, ebuserrors.ErrTimeout) {
		t.Fatalf("outstanding native write = %v, want native timeout", err)
	}
	if n, err := built.substrate.Transport.Write([]byte{0x08}); n != 0 || !errors.Is(err, ebuserrors.ErrTransportClosed) {
		t.Fatalf("subsequent native write = %d, %v, want transport closed", n, err)
	}
	report := receiveStopReport(t, stopping)
	if report.Confirmed || !errors.Is(report.Err, context.DeadlineExceeded) || !strings.Contains(report.Err.Error(), "transport close was not proven") || strings.Contains(report.Err.Error(), "work did not drain") {
		t.Fatalf("Stop with Close held = %+v, want the unproven transport close timeout only", report)
	}
	assertOwnedTeardownReplacementBlocked(t, built, plan)
	releaseClose()
	waitStartupSignal(t, built.run.joined, "retirement after connection Close")
	returned, err, expiryRunning := built.enh.outcome()
	if !returned || err != nil || expiryRunning || conn.closes.Load() != 1 {
		t.Fatalf("terminal shutdown: returned=%v err=%v expiry running=%v closes=%d", returned, err, expiryRunning, conn.closes.Load())
	}
	if n, err := peer.Read(make([]byte, 2)); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("peer after Close: read %d bytes, %v, want EOF without the remainder of the write", n, err)
	}
	if repeated := built.Stop(context.Background()); repeated != report {
		t.Fatalf("repeat Stop erased the original missed close proof: %+v", repeated)
	}
	next := constructHeld(t, factory, plan)
	startOwnedTeardownENH(t, listener, next)
	assertSubstrateStop(t, next)
	if decorations.Load() != 2 {
		t.Fatalf("decorations = %d, want one per owned connection", decorations.Load())
	}
}

type ownedTeardownWriteConn struct {
	net.Conn
	armed        atomic.Bool
	progress     chan struct{}
	resume       chan struct{}
	deadline     chan error
	closeEntered chan struct{}
	releaseClose chan struct{}
	closes       atomic.Int32
}

func (c *ownedTeardownWriteConn) Write(payload []byte) (int, error) {
	if !c.armed.CompareAndSwap(true, false) || len(payload) < 3 {
		return c.Conn.Write(payload)
	}
	n, err := c.Conn.Write(payload[:2])
	if err != nil {
		return n, err
	}
	close(c.progress)
	<-c.resume
	rest, err := c.Conn.Write(payload[n:])
	return n + rest, err
}

func (c *ownedTeardownWriteConn) SetWriteDeadline(deadline time.Time) error {
	err := c.Conn.SetWriteDeadline(deadline)
	if !deadline.IsZero() && deadline.Before(time.Now()) {
		c.deadline <- err
	}
	return err
}

func (c *ownedTeardownWriteConn) Close() error {
	if c.closes.Add(1) == 1 {
		close(c.closeEntered)
	}
	if scanSignalClosed(c.progress) {
		<-c.releaseClose
	}
	return c.Conn.Close()
}

func listenOwnedTeardown(t *testing.T) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

func planOwnedTeardown(t *testing.T, factory *Factory, protocol string, listener net.Listener, options string) semdriver.InstancePlan {
	t.Helper()
	plans, err := factory.Plan(semdriver.Config{
		Instance: "owned-teardown", Enabled: true, Options: []byte(options),
		Transport: []byte(fmt.Sprintf(`{"protocol":%q,"network":"tcp","address":%q,"scan_source":49,"dial_timeout":"1s","read_timeout":"1s","write_timeout":"15s"}`, protocol, listener.Addr().String())),
	})
	if err != nil || len(plans) != 1 {
		t.Fatalf("Plan = %v, %v", plans, err)
	}
	return plans[0]
}

func startOwnedTeardown(t *testing.T, built *instance) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := built.Start(ctx, newIndexedSession(built.key)); err != nil {
		t.Fatal(err)
	}
}

func startOwnedTeardownENH(t *testing.T, listener net.Listener, built *instance) net.Conn {
	t.Helper()
	type handshake struct {
		conn net.Conn
		err  error
	}
	done := make(chan handshake)
	abandoned := make(chan struct{})
	defer close(abandoned)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			err = conn.SetDeadline(time.Now().Add(10 * time.Second))
		}
		if err == nil {
			var init [2]byte
			_, err = io.ReadFull(conn, init[:])
			if err == nil {
				reply := transport.EncodeENH(transport.ENHResResetted, 1)
				_, err = conn.Write(reply[:])
			}
		}
		select {
		case done <- handshake{conn, err}:
		case <-abandoned:
			if conn != nil {
				_ = conn.Close()
			}
		}
	}()
	startOwnedTeardown(t, built)
	var result handshake
	select {
	case result = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("owned ENH initialization did not reach the peer")
	}
	if result.conn != nil {
		t.Cleanup(func() { _ = result.conn.Close() })
	}
	if result.err != nil {
		t.Fatal(result.err)
	}
	return result.conn
}

func assertOwnedTeardownReplacementBlocked(t *testing.T, built *instance, plan semdriver.InstancePlan) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if next, err := built.factory.Construct(ctx, plan); next != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("Construct during retirement = %v, %v, want cancellation while waiting for the predecessor", next, err)
	}
	if scanSignalClosed(built.run.joined) {
		t.Fatal("predecessor joined before release")
	}
}

func receiveOwnedTeardownError(t *testing.T, result <-chan error) error {
	t.Helper()
	select {
	case err := <-result:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("native connection operation did not return")
		return nil
	}
}
