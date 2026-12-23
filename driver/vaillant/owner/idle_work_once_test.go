package owner

import (
	"context"
	"fmt"
	"testing"
	"time"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
)

type refusedWire struct{}

func (refusedWire) StartArbitration(byte) error {
	return fmt.Errorf("grant: %w", ebuserrors.ErrTimeout)
}
func (refusedWire) ReadByte() (byte, error)        { return protocol.SymbolSyn, nil }
func (refusedWire) Write(data []byte) (int, error) { return len(data), nil }
func (refusedWire) Close() error                   { return nil }

func TestReadIdleOnceReportsARequestThatWasNotSent(t *testing.T) {
	bus := protocol.NewBus(refusedWire{}, protocol.DefaultBusConfig(), 4)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bus.Run(ctx)
	poller := &vaillantSemanticPoller{bus: bus, source: 0x31, requestTimeout: 100 * time.Millisecond}
	delivery, _, err := poller.readIdleOnce(ctx, func(source byte) (protocol.Frame, error) {
		return protocol.Frame{Source: source, Target: 0x26, Primary: 0x40, Secondary: 0x22, Data: []byte{0x52},
			FrameType: protocol.FrameTypeForTarget(0x26)}, nil
	})
	if delivery != protocol.RequestNotSent || err == nil || RequestUndelivered(err) {
		t.Fatalf("delivery = %d, error = %v", delivery, err)
	}
}
