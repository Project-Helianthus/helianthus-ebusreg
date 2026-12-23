package owner

import (
	"context"
	"errors"
	"fmt"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
)

const (
	explorerB524Primary   = vaillantExtRegisterPrimary
	explorerB524Secondary = vaillantExtRegisterSecondary
	explorerB509Primary   = vaillantB509Primary
	explorerB509Secondary = vaillantB509Secondary

	explorerIdentificationPrimary   = byte(0x07)
	explorerIdentificationSecondary = byte(0x04)

	// ExplorerB524OpcodeLocal is the B524 read profile of the controller's own groups.
	ExplorerB524OpcodeLocal = vaillantB524OpcodeLocal
	// ExplorerB524OpcodeRemote is the B524 read profile of the remote device slot groups.
	ExplorerB524OpcodeRemote = vaillantB524OpcodeRead
	// ExplorerB509OpcodeRead is the B509 register read profile.
	ExplorerB509OpcodeRead = vaillantB509OpcodeRead
	// ExplorerB509OpcodePassive is the B509 passive register read profile.
	ExplorerB509OpcodePassive = byte(0x29)

	// ExplorerIdentificationChunkFirst is the first B509 identification chunk selector.
	ExplorerIdentificationChunkFirst = byte(0x24)
	// ExplorerIdentificationChunkLast is the last B509 identification chunk selector.
	ExplorerIdentificationChunkLast = byte(0x27)
)

var (
	// ErrExplorerSourceUnavailable means the instance has no admitted source for the read.
	// It covers an unknown, stopped, replaced, unadmitted or withdrawn instance and a
	// requested source other than the admitted one. No frame was sent for the attempt,
	// or the admission ended before its outcome could be used.
	ErrExplorerSourceUnavailable = errors.New("explorer source unavailable")
	// ErrExplorerEmptyResponse means the bus completed the exchange without a response frame.
	ErrExplorerEmptyResponse = errors.New("empty response")
	// ErrExplorerReadProfile means the opcode or chunk is not one of the supported read profiles.
	// Nothing was sent.
	ErrExplorerReadProfile = errors.New("explorer read profile not supported")
)

// ExplorerSourceUnavailable reports whether err is a source-admission failure of an explorer read.
func ExplorerSourceUnavailable(err error) bool {
	return errors.Is(err, ErrExplorerSourceUnavailable) || SourceUnavailable(err)
}

// ExplorerB524GroupDescriptor sends one B524 group descriptor request and returns the response data.
func (a *Acquisition) ExplorerB524GroupDescriptor(dispatch context.Context, source, target, opcode, group byte) ([]byte, error) {
	if !explorerB524Opcode(opcode) {
		return nil, a.explorerProfileError(dispatch, source, "b524 opcode", opcode)
	}
	return a.explorerExchange(dispatch, source, target, explorerB524Primary, explorerB524Secondary,
		[]byte{opcode, 0x00, group, 0x00, 0x00, 0x00})
}

// ExplorerB524Instance sends one B524 instance existence request and returns the response data.
func (a *Acquisition) ExplorerB524Instance(dispatch context.Context, source, target, opcode, group, instance byte) ([]byte, error) {
	if !explorerB524Opcode(opcode) {
		return nil, a.explorerProfileError(dispatch, source, "b524 opcode", opcode)
	}
	return a.explorerExchange(dispatch, source, target, explorerB524Primary, explorerB524Secondary,
		[]byte{opcode, 0x00, group, instance, 0x00, 0x00})
}

// ExplorerB524Register sends one B524 register read request and returns the response data.
func (a *Acquisition) ExplorerB524Register(dispatch context.Context, source, target, opcode, group, instance byte, addr uint16) ([]byte, error) {
	if !explorerB524Opcode(opcode) {
		return nil, a.explorerProfileError(dispatch, source, "b524 opcode", opcode)
	}
	return a.explorerExchange(dispatch, source, target, explorerB524Primary, explorerB524Secondary,
		[]byte{opcode, 0x00, group, instance, byte(addr), byte(addr >> 8)})
}

// ExplorerB509Register sends one B509 register read request and returns the response data.
func (a *Acquisition) ExplorerB509Register(dispatch context.Context, source, target, opcode byte, addr uint16) ([]byte, error) {
	if !explorerB509Opcode(opcode) {
		return nil, a.explorerProfileError(dispatch, source, "b509 opcode", opcode)
	}
	return a.explorerExchange(dispatch, source, target, explorerB509Primary, explorerB509Secondary,
		[]byte{opcode, byte(addr >> 8), byte(addr)})
}

// ExplorerIdentificationChunk sends one B509 identification chunk request and returns the response data.
func (a *Acquisition) ExplorerIdentificationChunk(dispatch context.Context, source, target, chunk byte) ([]byte, error) {
	if chunk < ExplorerIdentificationChunkFirst || chunk > ExplorerIdentificationChunkLast {
		return nil, a.explorerProfileError(dispatch, source, "identification chunk", chunk)
	}
	return a.explorerExchange(dispatch, source, target, explorerB509Primary, explorerB509Secondary, []byte{chunk})
}

// ExplorerIdentification sends one identification request (07 04) and returns the response data.
func (a *Acquisition) ExplorerIdentification(dispatch context.Context, source, target byte) ([]byte, error) {
	return a.explorerExchange(dispatch, source, target, explorerIdentificationPrimary, explorerIdentificationSecondary, nil)
}

func explorerB524Opcode(opcode byte) bool {
	return opcode == ExplorerB524OpcodeLocal || opcode == ExplorerB524OpcodeRemote
}

func explorerB509Opcode(opcode byte) bool {
	return opcode == ExplorerB509OpcodeRead || opcode == ExplorerB509OpcodePassive
}

func (a *Acquisition) explorerProfileError(dispatch context.Context, source byte, name string, value byte) error {
	if _, err := a.explorerAdmittedSource(dispatch, source); err != nil {
		return err
	}
	return fmt.Errorf("%w: %s 0x%02X", ErrExplorerReadProfile, name, value)
}

// explorerStopContext binds a dispatch to the stopping signal of the running generation that
// lent the transport. The signal closes before the admission is withdrawn, so it is read
// synchronously at every boundary instead of waiting for the withdrawal to propagate.
type explorerStopContext struct {
	context.Context
	stopping <-chan struct{}
}

// ExplorerBindStopping binds an admitted dispatch to the stopping signal of its running
// generation. Once the signal is closed every explorer read on the dispatch reports the source
// as unavailable and sends nothing. A nil signal leaves the dispatch unchanged.
func ExplorerBindStopping(dispatch context.Context, stopping <-chan struct{}) context.Context {
	if dispatch == nil || stopping == nil {
		return dispatch
	}
	return explorerStopContext{dispatch, stopping}
}

func explorerStopping(dispatch context.Context) <-chan struct{} {
	switch bound := dispatch.(type) {
	case explorerStopContext:
		return bound.stopping
	case explorerSendContext:
		return bound.stopping
	}
	return nil
}

// explorerSendContext is the context handed to the bus for one exchange. The bus keeps it with
// the queued request and reads Err when it dequeues the request and again before it sends, so Err
// reports the caller's own error and a closed stopping signal synchronously, even while the bus
// worker is busy and the asynchronous cancellation has not been scheduled yet. Done is closed by a
// watcher on the same two signals, which wakes a Send that waits in the queue while the worker is
// blocked.
type explorerSendContext struct {
	context.Context
	stopping <-chan struct{}
	caller   context.Context
}

func (c explorerSendContext) Err() error {
	// The caller's own error comes first, as everywhere else, so its deadline is kept.
	if c.caller != nil {
		if err := c.caller.Err(); err != nil {
			return err
		}
	}
	if err := c.Context.Err(); err != nil {
		return err
	}
	select {
	case <-c.stopping:
		return context.Canceled
	default:
	}
	return nil
}

// explorerSendBinding binds the send context of one exchange to the stopping signal and the original
// caller of the dispatch. The returned release ends the watcher on every exit.
func explorerSendBinding(dispatch context.Context) (context.Context, func()) {
	stopping := explorerStopping(dispatch)
	caller := explorerCaller(dispatch)
	if stopping == nil && caller == nil {
		return dispatch, func() {}
	}
	var callerDone <-chan struct{}
	if caller != nil {
		callerDone = caller.Done()
	}
	derived, cancel := context.WithCancel(dispatch)
	go func() {
		select {
		case <-stopping:
			cancel()
		case <-callerDone:
			cancel()
		case <-derived.Done():
		}
	}()
	return explorerSendContext{derived, stopping, caller}, cancel
}

func explorerStopped(dispatch context.Context) bool {
	if stopping := explorerStopping(dispatch); stopping != nil {
		select {
		case <-stopping:
			return true
		default:
		}
	}
	return false
}

// explorerAdmittedSource returns the source of the dispatch's admission when its generation, owner,
// source and companion are still current and the requested source is zero or equal to it.
// The caller's own cancellation does not end the admission.
func (a *Acquisition) explorerAdmittedSource(dispatch context.Context, requested byte) (byte, error) {
	if a == nil || a.poller == nil {
		return 0, ErrExplorerSourceUnavailable
	}
	if explorerStopped(dispatch) {
		return 0, fmt.Errorf("%w: instance is stopping", ErrExplorerSourceUnavailable)
	}
	admission := admissionFromContext(dispatch)
	if admission == nil {
		return 0, ErrExplorerSourceUnavailable
	}
	source, companion := a.poller.sourceAndCompanion()
	if admission.owner != a || admission.generation.Err() != nil ||
		source != admission.source || companion != admission.companion {
		return 0, ErrExplorerSourceUnavailable
	}
	if requested != 0 && requested != admission.source {
		return 0, fmt.Errorf("%w: requested source 0x%02X is not admitted", ErrExplorerSourceUnavailable, requested)
	}
	return admission.source, nil
}

// explorerExchange sends one request frame through the poller's admitted send path.
// It never retries. The exchange lock is held for the single send, as for the poller's own reads.
func (a *Acquisition) explorerExchange(dispatch context.Context, requested, target, primary, secondary byte, data []byte) ([]byte, error) {
	// The caller is checked first so that its own error outranks an admission that ended as well.
	if err := explorerCallerErr(dispatch); err != nil {
		return nil, a.explorerContextError(dispatch, err)
	}
	source, err := a.explorerAdmittedSource(dispatch, requested)
	if err != nil {
		return nil, err
	}
	poller := a.poller
	if err := a.explorerLock(dispatch); err != nil {
		return nil, err
	}
	defer poller.readMu.Unlock()
	// The caller is checked first: a caller that gave up while waiting for the lock is reported
	// as such even when the admission ended too, whichever of the two events the wait observed.
	if err := explorerCallerErr(dispatch); err != nil {
		return nil, a.explorerContextError(dispatch, err)
	}
	// The stopping signal is read here, after the lock and immediately before the send, so a read
	// queued behind another exchange never sends on a generation that began stopping meanwhile.
	if source, err = a.explorerAdmittedSource(dispatch, source); err != nil {
		return nil, err
	}
	sendCtx, release := explorerSendBinding(dispatch)
	defer release()
	response, err := poller.sendSemanticFrame(sendCtx, protocol.Frame{
		FrameType: protocol.FrameTypeForTarget(target),
		Source:    source,
		Target:    target,
		Primary:   primary,
		Secondary: secondary,
		Data:      data,
	})
	if err != nil {
		// A caller that gave up is reported as such, whatever error the transport returned first;
		// an ended admission is still reported as unavailable.
		if callerErr := explorerCallerErr(dispatch); callerErr != nil {
			return nil, a.explorerContextError(dispatch, callerErr)
		}
		// A generation that began stopping during the exchange reports unavailable for a
		// transport failure as well, even though its admission is not withdrawn yet.
		if explorerStopped(dispatch) {
			return nil, fmt.Errorf("%w: instance is stopping", ErrExplorerSourceUnavailable)
		}
		if errors.Is(err, errRawFrameSourceNotAdmitted) {
			return nil, fmt.Errorf("%w: %w", ErrExplorerSourceUnavailable, err)
		}
		return nil, err
	}
	// The caller's cancellation reaches the dispatch context asynchronously, so it is read from
	// the caller itself: a response that arrives after the caller gave up is never returned.
	if err := explorerCallerErr(dispatch); err != nil {
		return nil, a.explorerContextError(dispatch, err)
	}
	// A generation that began stopping during the exchange discards the response.
	if explorerStopped(dispatch) {
		return nil, fmt.Errorf("%w: instance is stopping", ErrExplorerSourceUnavailable)
	}
	if response == nil {
		return nil, ErrExplorerEmptyResponse
	}
	return append([]byte{}, response.Data...), nil
}

// explorerCallerErr returns the caller's own error first, then the dispatch context's error.
func explorerCallerErr(dispatch context.Context) error {
	if dispatch == nil {
		return nil
	}
	if caller := explorerCaller(dispatch); caller != nil {
		if err := caller.Err(); err != nil {
			return err
		}
	}
	return dispatch.Err()
}

func explorerCaller(dispatch context.Context) context.Context {
	if stop, ok := dispatch.(explorerStopContext); ok {
		dispatch = stop.Context
	}
	if bound, ok := dispatch.(admissionCallerContext); ok {
		return bound.caller
	}
	return nil
}

// explorerLock takes the exchange lock and gives up when the dispatch or its caller ends first.
// A lock acquired after giving up is released again, so the exchange serialization is unchanged.
func (a *Acquisition) explorerLock(dispatch context.Context) error {
	mu := &a.poller.readMu
	acquired := make(chan struct{})
	go func() {
		mu.Lock()
		close(acquired)
	}()
	var callerDone <-chan struct{}
	if caller := explorerCaller(dispatch); caller != nil {
		callerDone = caller.Done()
	}
	select {
	case <-acquired:
		return nil
	case <-dispatch.Done():
	case <-callerDone:
	case <-explorerStopping(dispatch):
	}
	go func() {
		<-acquired
		mu.Unlock()
	}()
	err := explorerCallerErr(dispatch)
	if err == nil {
		err = context.Canceled
	}
	return a.explorerContextError(dispatch, err)
}

// explorerContextError reports a caller that gave up as such, even when the admission ended as well,
// and otherwise an ended admission as unavailable.
func (a *Acquisition) explorerContextError(dispatch context.Context, err error) error {
	if caller := explorerCaller(dispatch); caller != nil {
		if callerErr := caller.Err(); callerErr != nil {
			return callerErr
		}
	}
	if _, admitted := a.explorerAdmittedSource(dispatch, 0); admitted != nil {
		return admitted
	}
	return err
}
