package driver

import (
	"sync"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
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

type enhShutdown struct {
	closeTransport func() error
	beforeClose    func()
	once           sync.Once
	done           chan struct{}
	err            error
}

func newEnhShutdown(closeTransport func() error, beforeClose func()) *enhShutdown {
	return &enhShutdown{closeTransport: closeTransport, beforeClose: beforeClose, done: make(chan struct{})}
}

func (s *enhShutdown) begin() {
	s.once.Do(func() {
		if s.beforeClose != nil {
			s.beforeClose()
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
func interruptibleENH(protocol engine.TransportProtocol, raw transport.RawTransport) bool {
	if protocol != engine.TransportENH {
		return false
	}
	_, ok := raw.(*transport.ENHTransport)
	return ok
}
