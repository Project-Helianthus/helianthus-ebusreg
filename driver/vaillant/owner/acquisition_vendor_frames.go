package owner

import (
	"context"
	"errors"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
)

// SendAdmittedFrame sends the frame that request builds for the source of the
// dispatch's admission and returns the reply; a broadcast has none. Nothing is
// sent without an admission or when request refuses.
func (a *Acquisition) SendAdmittedFrame(ctx context.Context, request func(source byte) (protocol.Frame, error)) (*protocol.Frame, error) {
	source, err := a.registerSource(ctx)
	if err != nil {
		return nil, err
	}
	frame, err := request(source)
	if err != nil {
		return nil, err
	}
	return a.poller.sendSemanticFrame(ctx, frame)
}

// RequestUndelivered reports whether a failed send says nothing about the
// addressed device: the request did not reach it, or the call was ended.
func RequestUndelivered(err error) bool {
	for _, class := range []error{
		errRawFrameSourceNotAdmitted, context.Canceled, ebuserrors.ErrBusCollision, ebuserrors.ErrQueueFull,
		ebuserrors.ErrTransportClosed, ebuserrors.ErrAdapterReset, ebuserrors.ErrAdapterHostError,
	} {
		if errors.Is(err, class) {
			return true
		}
	}
	return false
}
