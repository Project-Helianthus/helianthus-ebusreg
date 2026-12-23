package owner

import (
	"context"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
)

func newCataloguePoller(send func(context.Context, protocol.Frame) (*protocol.Frame, error)) (*vaillantSemanticPoller, *retainedSemanticState) {
	provider := newRetainedSemanticState()
	poller := &vaillantSemanticPoller{
		controller:     0x15,
		source:         0x7F,
		publication:    newVaillantSemanticPublication(provider, nil, nil),
		scheduler:      engine.NewSemanticReadScheduler(),
		requestTimeout: 50 * time.Millisecond,
		nowFn:          func() time.Time { return time.Date(2024, 3, 15, 8, 0, 0, 123456789, time.UTC) },
		pauseFn:        func(context.Context, time.Duration) bool { return true },
		sendFrameFn:    send,
	}
	return poller, provider
}

type catalogueReplyBus struct {
	payloads map[[2]uint16][]byte
	writes   int
}

func (bus *catalogueReplyBus) send(_ context.Context, frame protocol.Frame) (*protocol.Frame, error) {
	if len(frame.Data) >= 2 && frame.Data[1] == vaillantB524OpWrite {
		bus.writes++
		return &protocol.Frame{Data: []byte{0x00}}, nil
	}
	if len(frame.Data) != 6 {
		return &protocol.Frame{Data: []byte{0x00}}, nil
	}
	group := frame.Data[2]
	addr := uint16(frame.Data[4]) | uint16(frame.Data[5])<<8
	payload := bus.payloads[[2]uint16{uint16(group), addr}]
	if payload == nil {
		payload = []byte{0}
	}
	return testB524ResponseForSelectorPayload(frame.Data, payload...), nil
}

type boilerReplyBus struct {
	values map[uint16][]byte
	reads  []uint16
}

func (bus *boilerReplyBus) send(_ context.Context, frame protocol.Frame) (*protocol.Frame, error) {
	if frame.Primary != vaillantB509Primary || len(frame.Data) < 3 || frame.Data[0] != vaillantB509OpcodeRead {
		return &protocol.Frame{Data: []byte{0x00}}, nil
	}
	addr := uint16(frame.Data[1])<<8 | uint16(frame.Data[2])
	bus.reads = append(bus.reads, addr)
	value := bus.values[addr]
	if value == nil {
		value = []byte{0x00}
	}
	data := append([]byte{vaillantB509OpcodeRead, frame.Data[1], frame.Data[2]}, value...)
	return &protocol.Frame{Data: data}, nil
}

func containsAddress(items []uint16, addr uint16) bool {
	for _, item := range items {
		if item == addr {
			return true
		}
	}
	return false
}

func mutateByte(current *byte) *byte {
	if current == nil {
		value := byte(0)
		return &value
	}
	value := *current + 1
	return &value
}
