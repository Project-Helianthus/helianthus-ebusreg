package driver

import (
	"sync"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
)

// enhShutdown joins the fence and the close of one owned ENH connection into a single close of the
// transport, so withdrawal or stop can interrupt a read the bus worker is blocked in.
//
// The protocol transport's own Close marks it closed and then closes the connection without taking the
// read lock, which wakes a pending read; every later request, arbitration start and reconnect of the
// transport is refused before it writes. The first of fence and close starts that one Close on its own
// goroutine, and the fence waits for that Close to return for at most enhFenceSettle, so a transport that
// is closed in the normal case is already refusing arbitration, sends and reconnects when the fence
// returns, while a stalled connection never holds a fence for longer than that bound. close returns once
// that Close has returned, with its error, to every caller: the stop's close proof therefore still depends on the Close that actually
// ran, and a stalled or failed Close stays unproven or reported.
const enhFenceSettle = 100 * time.Millisecond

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

// fence stops failure reporting, starts the interrupting close and returns once that close has returned or
// enhFenceSettle has passed, whichever is first.
func (s *enhShutdown) fence() {
	s.begin()
	settle := time.NewTimer(enhFenceSettle)
	defer settle.Stop()
	select {
	case <-s.done:
	case <-settle.C:
	}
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
