package driver

import (
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
)

// enhShutdown joins the fence and the close of one owned ENH connection into a single close of the
// transport, so withdrawal or stop can interrupt a read the bus worker is blocked in.
//
// The protocol transport's own Close marks it closed and then closes the connection without taking the
// read lock, which wakes a pending read; every later request, arbitration start and reconnect of the
// transport is refused before it writes. The first of fence and close starts that one Close on its own
// goroutine. The fence never waits for it: it stops failure reporting, starts the Close and returns, so a
// stalled connection cannot hold the instance lock or delay the suspension of admission. close returns
// once that Close has returned, with its error, to every caller: the stop's close proof therefore still
// depends on the Close that actually ran, and a stalled or failed Close stays unproven or reported.
//
// The fence also retires the connection before it returns: the Close runs on its own goroutine, so the
// transport's closed mark may not be set yet when the fence returns, and an exchange already queued in the
// bus worker, or already waiting at the transport's lock or at the write deadline, could otherwise still
// write its START from the retired generation. The retirement is one atomic flag set synchronously by the
// fence. It is read by the method gate of the transport and by the connection the transport writes through,
// which is the last point where a write is admitted: every request that would put bytes on the wire (send,
// arbitration, responder bytes, info and reconnect) is refused as a closed transport once it is set. Bytes
// already handed to the connection are not recalled.
//
// The close is permanent: after the first fence or close the owning instance refuses a later admission
// (see retired) and is rebuilt to be admitted again.
type enhShutdown struct {
	closeTransport func() error
	beforeClose    func()
	gate           *enhWireGate
	once           sync.Once
	begun          atomic.Bool
	// closed is closed once the transport's Close has returned; err is published before it closes.
	closed chan struct{}
	// done is closed once the Close has returned and the write deadline expiry launched by the fence ended.
	done chan struct{}
	err  error
	// expiry is closed by the write deadline call itself once that call has returned; it is nil when the
	// shutdown launched none. It is published before the Close goroutine starts, so it is read only after closed.
	expiry <-chan struct{}
}

func newEnhShutdown(closeTransport func() error, beforeClose func(), gate *enhWireGate) *enhShutdown {
	return &enhShutdown{closeTransport: closeTransport, beforeClose: beforeClose, gate: gate, closed: make(chan struct{}), done: make(chan struct{})}
}

func (s *enhShutdown) begin() { s.start(true) }

// rollback closes the connection of an instance whose start failed before its active substrate was installed.
// Nothing was admitted to the bus at that point, so the retirement is set synchronously without launching a
// write deadline call for work that never existed; the failure reporting stop, the single Close and the join of
// its result are those of begin. When a shutdown already began, rollback only joins it: that work is never
// abandoned and the Close never runs twice.
func (s *enhShutdown) rollback() error {
	s.start(false)
	<-s.done
	return s.err
}

func (s *enhShutdown) start(expireWrites bool) {
	s.once.Do(func() {
		s.begun.Store(true)
		if s.beforeClose != nil {
			s.beforeClose()
		}
		var expiry <-chan struct{}
		if s.gate != nil {
			if expireWrites {
				expiry = s.gate.retirement.retire()
			} else {
				s.gate.retirement.retireWithoutExpiry()
			}
		}
		s.expiry = expiry
		go func() {
			defer close(s.done)
			s.err = s.closeTransport()
			close(s.closed)
			if expiry != nil {
				<-expiry
			}
		}()
	})
}

// retired reports whether the connection was permanently closed or is being closed: the first fence or
// close sets it and nothing reverses it, so the instance that owns this connection cannot take work again.
func (s *enhShutdown) retired() bool {
	return s != nil && s.begun.Load()
}

// fence stops failure reporting and starts the interrupting close; it returns without waiting for the close.
func (s *enhShutdown) fence() {
	s.begin()
}

// outcome reports without waiting whether the transport's Close has returned, the exact error it returned, and
// whether the expiry of the write deadline launched by the fence is still running. The two are separate work:
// a Close that returned is never reported as outstanding because the expiry has not, and the expiry is reported
// by the completion of its own deadline call, not by the later combined completion of the shutdown.
func (s *enhShutdown) outcome() (returned bool, closeErr error, expiryRunning bool) {
	if s == nil {
		return false, nil, false
	}
	select {
	case <-s.closed:
	default:
		return false, nil, false
	}
	if s.expiry == nil {
		return true, s.err, false
	}
	select {
	case <-s.expiry:
		return true, s.err, false
	default:
		return true, s.err, true
	}
}

// close starts the close when no fence did and returns the result of the one Close once that Close and the
// expiry of the write deadline launched by the fence have both returned.
func (s *enhShutdown) close() error {
	s.begin()
	<-s.done
	return s.err
}

// interruptibleENHEndpoint reports whether the configured protocol is ENH and the address as configured is
// not an ens endpoint, so that closing the connection of its transport interrupts a pending read. The pinned
// transport library builds the ENS transport as the same Go type, so the type alone cannot select the
// ENH-only early interruption: the configured protocol decides first.
// An endpoint written with the ens URI scheme stays an ens connection although the library resolves it to
// the ENH protocol on a network endpoint, so the scheme of the address as configured, before the library
// normalizes it, excludes it as the protocol does.
func interruptibleENHEndpoint(protocol engine.TransportProtocol, address string) bool {
	if engine.CanonicalTransportProtocol(protocol) != engine.TransportENH {
		return false
	}
	// The library reads an address as an endpoint URI only when it carries "://"; the path-only serial form
	// resolves to the adapter-direct protocol before this selection. Any other address is literal: a bare
	// host:port whose host is named ens, or a Unix socket path that merely begins with "ens:/", is an
	// ordinary address of an ENH connection.
	scheme, rest, _ := strings.Cut(strings.ToLower(strings.TrimSpace(address)), ":")
	return scheme != "ens" || !strings.HasPrefix(rest, "//")
}

// enhRetirement is the single retirement state of an owned ENH connection. The fence sets it synchronously;
// the method gate of the transport and the last write admission point of the connection both read it.
// Work that is still waiting to submit when it is set is refused; bytes already handed to the connection are
// not recalled.
type enhRetirement struct {
	retired atomic.Bool

	mu   sync.Mutex
	conn net.Conn
}

// retire sets the retirement and expires the write deadline of the dialed connection on its own goroutine.
// The retirement alone refuses every request that is still to be issued; the expired deadline is the
// best effort for a write that already passed the last retirement check and has not yet reached the dialed
// connection: it then fails at the dialed connection's own deadline. Already issued I/O cannot be recalled,
// and the fence never waits for the connection, so a connection that stalls in SetWriteDeadline delays
// that expiry only, never the fence, the suspension of admission or the close. Later deadline changes are
// refused by the gated connection.
//
// The expiry is asynchronous work owned by the shutdown: retire returns a channel that is closed once the
// launched deadline call has returned (already closed when none was launched), so that the shutdown publishes
// its completion only after that call ended.
func (r *enhRetirement) retire() <-chan struct{} {
	r.mu.Lock()
	r.retired.Store(true)
	conn := r.conn
	r.mu.Unlock()
	expired := make(chan struct{})
	if conn == nil {
		close(expired)
		return expired
	}
	go func() {
		defer close(expired)
		_ = conn.SetWriteDeadline(time.Unix(1, 0))
	}()
	return expired
}

// retireWithoutExpiry sets the retirement and launches no write deadline call: the rollback of a start that
// failed before any work was admitted has no write to interrupt.
func (r *enhRetirement) retireWithoutExpiry() {
	r.mu.Lock()
	r.retired.Store(true)
	r.mu.Unlock()
}

// track remembers the connection delivered by the latest dial; a connection dialed after the retirement
// is expired at once.
func (r *enhRetirement) track(conn net.Conn) {
	r.mu.Lock()
	r.conn = conn
	retired := r.retired.Load()
	r.mu.Unlock()
	if retired {
		_ = conn.SetWriteDeadline(time.Unix(1, 0))
	}
}

// enhGatedConn is the connection delivered to the ENH transport. Until the retirement is set it is the
// dialed connection; afterwards the calls that start a write fail as a closed connection before reaching it,
// including a request that passed the method gate and waited at the lock or at the write deadline. Reads,
// the close and every other call are the connection's own.
type enhGatedConn struct {
	net.Conn
	retirement *enhRetirement
}

func (c *enhGatedConn) refuse(operation string) error {
	if c.retirement.retired.Load() {
		return fmt.Errorf("enh connection retired before %s: %w", operation, net.ErrClosed)
	}
	return nil
}

// Write is the point of issue. The retirement load below linearizes a request against the fence: a request
// whose load precedes the fence's store is issued and may complete, a later one is refused. No lock spans the
// load and the call into the dialed connection, because the fence must never wait for connection I/O; a write
// parked between the two is indistinguishable from one already in the call, and bytes issued are not recalled.
func (c *enhGatedConn) Write(payload []byte) (int, error) {
	if err := c.refuse("write"); err != nil {
		return 0, err
	}
	return c.Conn.Write(payload)
}

func (c *enhGatedConn) SetWriteDeadline(deadline time.Time) error {
	if err := c.refuse("write deadline"); err != nil {
		return err
	}
	return c.Conn.SetWriteDeadline(deadline)
}

// wrap is the connection decoration the transport library applies to an engine-dialed ENH connection after
// its dial and TCP setup and before initialization: the engine keeps the default or supplied dial, the network
// setup and the cleanup of a failed initialization, and the connection it delivers to the transport is gated.
func (r *enhRetirement) wrap(conn net.Conn) net.Conn {
	r.track(conn)
	return &enhGatedConn{Conn: conn, retirement: r}
}

// enhWireGate is the owned ENH transport as the bus sees it. Until the fence retires it, every method is the
// transport's own through the embedded pointer; afterwards the requests that put bytes on the wire fail as a
// closed transport before reaching it. Reads are not gated: the transport's Close ends them.
type enhWireGate struct {
	*transport.ENHTransport
	retirement *enhRetirement
}

func (g *enhWireGate) refuse(operation string) error {
	if g.retirement.retired.Load() {
		return fmt.Errorf("enh transport retired before %s: %w", operation, ebuserrors.ErrTransportClosed)
	}
	return nil
}

func (g *enhWireGate) Write(payload []byte) (int, error) {
	if err := g.refuse("write"); err != nil {
		return 0, err
	}
	return g.ENHTransport.Write(payload)
}

func (g *enhWireGate) SendResponderBytes(payload []byte) (int, error) {
	if err := g.refuse("responder write"); err != nil {
		return 0, err
	}
	return g.ENHTransport.SendResponderBytes(payload)
}

func (g *enhWireGate) StartArbitration(initiator byte) error {
	if err := g.refuse("arbitration"); err != nil {
		return err
	}
	return g.ENHTransport.StartArbitration(initiator)
}

func (g *enhWireGate) RequestStart(initiator byte) error {
	if err := g.refuse("arbitration request"); err != nil {
		return err
	}
	return g.ENHTransport.RequestStart(initiator)
}

func (g *enhWireGate) RequestInfo(id transport.AdapterInfoID) ([]byte, error) {
	if err := g.refuse("info request"); err != nil {
		return nil, err
	}
	return g.ENHTransport.RequestInfo(id)
}

func (g *enhWireGate) Reconnect() error {
	if err := g.refuse("reconnect"); err != nil {
		return err
	}
	return g.ENHTransport.Reconnect()
}
