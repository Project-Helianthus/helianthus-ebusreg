package writes

import (
	"context"
	"errors"
	"time"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

// ExecuteSetting sends the register writes of one admitted setting in order,
// each once, and then asks confirm to read the registers back. The owner is
// rechecked before every send. confirm reports decisive false when the reply
// does not tell whether the setting took effect.
//
// A rejected first write has no effect. Any failure after a write was accepted
// stops the sequence and leaves the outcome unknown; nothing is written again.
func ExecuteSetting(ctx context.Context, transport Transport, dispatch semdriver.Dispatch, owner func() Owner,
	frames []protocol.Frame, confirm func(context.Context) (operation.ReadbackRelation, bool),
) semdriver.Completion {
	if transport == nil || owner == nil || confirm == nil || ctx == nil || len(frames) == 0 {
		return noContact()
	}
	admitted := func() (Owner, bool) {
		live := owner()
		return live, ctx.Err() == nil && live.Admitted && live.Origin != 0 && live.Controller != 0 && sameFence(live, dispatch)
	}
	start := time.Now()
	var live Owner
	for index, frame := range frames {
		current, ok := admitted()
		if !ok {
			if index == 0 {
				return noContact()
			}
			return interrupted(dispatchDelivery(start, operation.DeliverySent))
		}
		live = current
		delivery, _, err := transport.SendOnce(ctx, frame)
		switch state := deliveryState(delivery); {
		case state == operation.DeliveryNotSent && index == 0:
			completion := noContact()
			completion.Dispatch = dispatchDelivery(start, state)
			return completion
		case state == operation.DeliveryNotSent:
			return interrupted(dispatchDelivery(start, operation.DeliverySent))
		case state == operation.DeliveryUnknown:
			return interrupted(dispatchDelivery(start, state))
		case errors.Is(err, ebuserrors.ErrNACK) && index == 0:
			proof := dispatchDelivery(start, state)
			return semdriver.Completion{
				Outcome: operation.OutcomeNoEffect, Dispatch: proof,
				Acknowledgement: writeAcknowledgement(proof, operation.AckRejected),
			}
		case errors.Is(err, ebuserrors.ErrNACK):
			return interrupted(dispatchDelivery(start, state))
		}
	}
	proof := dispatchDelivery(start, operation.DeliverySent)
	if _, ok := admitted(); !ok {
		return interrupted(proof)
	}
	relation, decisive := confirm(ctx)
	if _, ok := admitted(); !ok || !decisive {
		return interrupted(proof)
	}
	completion := afterWrite(relation, decisive)
	binding, _ := bindingOf(dispatch)
	completion.Dispatch = proof
	completion.Readback = &operation.Readback{
		Relation: relation, BindingID: binding, SourceID: live.Source,
		SourceEpochID: live.Epoch, DriverGeneration: live.Generation,
	}
	return completion
}

func interrupted(proof *operation.DispatchEvidence) semdriver.Completion {
	return semdriver.Completion{Outcome: operation.OutcomeIndeterminate, Dispatch: proof}
}
