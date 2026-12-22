package driver

import (
	"context"
	"encoding/json"
	"fmt"
	"log"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
)

// registerInstanceStreams declares the live updates on the instance root node. A host whose registry has
// no streaming port gets every other registration and no streams.
//
// Each stream takes one JSON object as its argument. Its callback ends with the subscription or with
// runCtx, which ends when the instance stops or its start fails.
func registerInstanceStreams(runCtx context.Context, registry semdriver.NativeRegistry, built *instance, acquired *owner.Acquisition) error {
	streams, ok := registry.(semdriver.StreamingNativeRegistry)
	if !ok {
		return nil
	}
	declare := func(name string, produce semdriver.NativeStream) error {
		spec := semdriver.MethodSpec{
			Local: semdriver.MemberID(name), Schema: semdriver.SchemaRef("ebusreg." + name), Scope: semdriver.ScopeID(Kind),
		}
		err := streams.Stream(streams.Root(), spec, func(ctx context.Context, input []byte, emit func([]byte)) error {
			call, cancel := context.WithCancel(ctx)
			defer cancel()
			defer context.AfterFunc(runCtx, cancel)()
			return produce(call, input, emit)
		})
		if err != nil {
			return fmt.Errorf("register %s: %w", name, err)
		}
		return nil
	}
	for _, update := range acquired.PublicationUpdates() {
		if err := declare(update.Name, publicationStream(update)); err != nil {
			return err
		}
	}
	return declare("broadcast", built.streamBroadcasts)
}

// publicationStream emits each payload of one kind of update as the query view encodes it.
func publicationStream(update owner.PublicationUpdate) semdriver.NativeStream {
	return func(ctx context.Context, input []byte, emit func([]byte)) error {
		if err := decodeMethodArguments(input, &struct{}{}); err != nil {
			return err
		}
		payloads, err := update.Subscribe(ctx)
		if err != nil {
			return err
		}
		for payload := range payloads {
			event, err := output.EncodeQueryValue(payload)
			if err != nil {
				log.Printf("ebus stream %s: encode update: %v", update.Name, err)
				continue
			}
			emit(event)
		}
		return nil
	}
}

type broadcastEvent struct {
	Source    int   `json:"source"`
	Target    int   `json:"target"`
	Primary   int   `json:"primary"`
	Secondary int   `json:"secondary"`
	Data      []int `json:"data"`
}

// streamBroadcasts emits the broadcast frames that the passive lane receives, on an owned and on a lent
// bus. The optional primary and secondary arguments select frames by their command bytes. An instance
// without a passive lane receives no frames, so its stream stays silent.
func (i *instance) streamBroadcasts(ctx context.Context, input []byte, emit func([]byte)) error {
	var args struct {
		Primary   *integerArgument `json:"primary"`
		Secondary *integerArgument `json:"secondary"`
	}
	if err := decodeMethodArguments(input, &args); err != nil {
		return err
	}
	for _, filter := range []struct {
		name  string
		value *integerArgument
	}{{"primary", args.Primary}, {"secondary", args.Secondary}} {
		if filter.value != nil && (*filter.value < 0 || *filter.value > 0xFF) {
			return fmt.Errorf("argument %q must be 0-255, got %d", filter.name, *filter.value)
		}
	}
	frames, err := i.subscribeBroadcasts()
	if err != nil {
		return err
	}
	if frames == nil {
		<-ctx.Done()
		return nil
	}
	defer frames.Close()
	selects := func(filter *integerArgument, value byte) bool { return filter == nil || int(*filter) == int(value) }
	for {
		select {
		case <-ctx.Done():
			return nil
		case event, open := <-frames.Events():
			if !open {
				return nil
			}
			frame := event.Request
			if event.Kind != engine.PassiveClassifiedEventBroadcastFrame || !event.HasRequest ||
				!selects(args.Primary, frame.Primary) || !selects(args.Secondary, frame.Secondary) {
				continue
			}
			received := broadcastEvent{
				Source: int(frame.Source), Target: int(frame.Target),
				Primary: int(frame.Primary), Secondary: int(frame.Secondary), Data: make([]int, len(frame.Data)),
			}
			for position, value := range frame.Data {
				received.Data[position] = int(value)
			}
			encoded, err := json.Marshal(received)
			if err != nil {
				return err
			}
			emit(encoded)
		}
	}
}

// subscribeBroadcasts opens a feed of the passive lane, which drops events that its reader does not take.
// A stream can be called while Start still holds the lock; it then waits for the lane that Start installs.
// It returns nil when the instance has no lane or does not run.
func (i *instance) subscribeBroadcasts() (*engine.PassiveClassifiedSubscription, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.cancel == nil || i.passive == nil {
		return nil, nil
	}
	return i.passive.reconstructor.Subscribe("broadcast-stream", engine.PassiveSubscriberNonCritical, 0)
}
