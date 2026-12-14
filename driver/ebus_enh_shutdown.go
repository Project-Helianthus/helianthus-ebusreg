package driver

import (
	"sync"

	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
)

// enhShutdown joins the fence and the close of one owned ENH connection into a single close of the
// transport, so withdrawal or stop can interrupt a read the bus worker is blocked in.
//
// The protocol transport's own Close marks it closed and then closes the connection without taking the
// read lock, which wakes a pending read; every later request, arbitration start and reconnect of the
// transport is refused before it writes. The first of fence and close starts that one Close on its own
// goroutine, so a fence never waits for the connection. close returns once that Close has returned, with
// its error, to every caller: the stop's close proof therefore still depends on the Close that actually
// ran, and a stalled or failed Close stays unproven or reported.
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
		go func() {
			defer close(s.done)
			if s.beforeClose != nil {
				s.beforeClose()
			}
			s.err = s.closeTransport()
		}()
	})
}

// fence starts the interrupting close and returns at once.
func (s *enhShutdown) fence() { s.begin() }

// close starts the close when no fence did and returns the result of the one Close.
func (s *enhShutdown) close() error {
	s.begin()
	<-s.done
	return s.err
}

// interruptibleENH reports whether closing raw interrupts a pending read of its connection.
func interruptibleENH(raw transport.RawTransport) bool {
	_, ok := raw.(*transport.ENHTransport)
	return ok
}
