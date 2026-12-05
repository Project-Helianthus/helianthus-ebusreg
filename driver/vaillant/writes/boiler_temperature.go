package writes

import (
	"context"
	"encoding/binary"
	"errors"
	"math/big"
	"time"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/input"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

// BoilerTemperatureNotSent reports refusal before the transport is called.
func BoilerTemperatureNotSent() semdriver.Completion {
	completion := noContact()
	completion.Dispatch = dispatchDelivery(time.Now(), operation.DeliveryNotSent)
	return completion
}

// BoilerTemperaturePayload encodes an exact, bounded managed ceiling request.
func BoilerTemperaturePayload(value semreg.Value, min, max int64) ([]byte, bool) {
	kelvin, ok := quantity(semreg.TypedField{Value: value}, "unit.kelvin")
	if !ok {
		return nil, false
	}
	celsius := kelvin.Sub(kelvin, big.NewRat(27315, 100))
	if celsius.Cmp(big.NewRat(min, 1)) < 0 || celsius.Cmp(big.NewRat(max, 1)) > 0 {
		return nil, false
	}
	scaled := celsius.Mul(celsius, big.NewRat(16, 1))
	if !scaled.IsInt() {
		return nil, false
	}
	return binary.LittleEndian.AppendUint16(nil, uint16(scaled.Num().Int64())), true
}

// ExchangeBoilerTemperature sends a single invocation and returns its delivery
// evidence and exact-selector readback, if available. The owner commits the readback.
func ExchangeBoilerTemperature(ctx context.Context, transport Transport, source, target byte, address uint16,
	payload []byte, current func(requireFresh bool) bool, sent func(), acknowledged func(*protocol.Frame, uint16) bool) (semdriver.Completion, *protocol.Frame) {
	if ctx.Err() != nil || !current(true) {
		return BoilerTemperatureNotSent(), nil
	}
	frame := protocol.Frame{FrameType: protocol.FrameTypeInitiatorTarget, Source: source, Target: target, Primary: 0xb5, Secondary: 9,
		Data: (input.B509Selector{Opcode: 0x0e, Register: address}).WithValue(payload)}
	start := time.Now()
	delivery, reply, err := transport.SendOnce(ctx, frame)
	completion := semdriver.Completion{Dispatch: dispatchDelivery(start, deliveryState(delivery))}
	if completion.Dispatch.Delivery == operation.DeliveryNotSent {
		completion.Outcome = operation.OutcomeFailedNoContact
		return completion, nil
	}
	completion.Outcome = operation.OutcomeIndeterminate
	if completion.Dispatch.Delivery != operation.DeliverySent {
		sent()
		return completion, nil
	}
	if errors.Is(err, ebuserrors.ErrNACK) {
		completion.Acknowledgement = writeAcknowledgement(completion.Dispatch, operation.AckRejected)
		completion.Outcome = operation.OutcomeNoEffect
		return completion, nil
	}
	sent()
	if err != nil || !acknowledged(reply, address) {
		return completion, nil
	}
	completion.Acknowledgement = writeAcknowledgement(completion.Dispatch, operation.AckAccepted)
	completion.Outcome = operation.OutcomeAcknowledgedUnverified
	if ctx.Err() != nil || !current(false) {
		return completion, nil
	}
	frame.Data = (input.B509Selector{Opcode: 0x0d, Register: address}).WithValue(nil)
	reply, err = transport.Send(ctx, frame)
	if err != nil || ctx.Err() != nil || !current(false) {
		return completion, nil
	}
	return completion, reply
}
