package driver

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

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
// The fence also retires the wire gate of the connection before it returns: the Close runs on its own
// goroutine, so the transport's closed mark may not be set yet when the fence returns, and an exchange
// already queued in the bus worker could otherwise still write its START from the retired generation. The
// gate is an atomic flag set synchronously by the fence; every request that writes to the wire (send,
// arbitration, responder bytes, info and reconnect) is refused as a closed transport once it is set.

type enhShutdown struct {
	closeTransport func() error
	beforeClose    func()
	gate           *enhWireGate
	once           sync.Once
	done           chan struct{}
	err            error
}

func newEnhShutdown(closeTransport func() error, beforeClose func(), gate *enhWireGate) *enhShutdown {
	return &enhShutdown{closeTransport: closeTransport, beforeClose: beforeClose, gate: gate, done: make(chan struct{})}
}

func (s *enhShutdown) begin() {
	s.once.Do(func() {
		if s.beforeClose != nil {
			s.beforeClose()
		}
		if s.gate != nil {
			s.gate.retired.Store(true)
		}
		go func() {
			defer close(s.done)
			s.err = s.closeTransport()
		}()
	})
}

// fence stops failure reporting and starts the interrupting close; it returns without waiting for the close.
func (s *enhShutdown) fence() {
	s.begin()
}

// close starts the close when no fence did and returns the result of the one Close.
func (s *enhShutdown) close() error {
	s.begin()
	<-s.done
	return s.err
}

// interruptibleENH reports whether the configured protocol is ENH and closing raw interrupts a pending read
// of its connection. The pinned transport library builds the ENS transport as the same Go type, so the type
// alone cannot select the ENH-only early interruption: the configured protocol decides first.
// An endpoint written with the ens scheme stays an ens connection although the library resolves it to the
// ENH protocol on a network endpoint, so the scheme of the address as configured, before the library
// normalizes it, excludes it as the protocol does.
func interruptibleENH(protocol engine.TransportProtocol, address string, raw transport.RawTransport) (*transport.ENHTransport, bool) {
	if engine.CanonicalTransportProtocol(protocol) != engine.TransportENH {
		return nil, false
	}
	// The library reads an address as an endpoint URI only when it carries "://" or the path-only form;
	// a bare host:port whose host is named ens is an ordinary network address of an ENH connection.
	scheme, rest, _ := strings.Cut(strings.ToLower(strings.TrimSpace(address)), ":")
	if scheme == "ens" && strings.HasPrefix(rest, "/") {
		return nil, false
	}
	enh, ok := raw.(*transport.ENHTransport)
	return enh, ok
}

// enhWireGate is the owned ENH transport as the bus sees it. Until the fence retires it, every method is the
// transport's own through the embedded pointer; afterwards the requests that put bytes on the wire fail as a
// closed transport before reaching it. Reads are not gated: the transport's Close ends them.
type enhWireGate struct {
	*transport.ENHTransport
	retired atomic.Bool
}

func (g *enhWireGate) refuse(operation string) error {
	if g.retired.Load() {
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
