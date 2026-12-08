package driver

import (
	"encoding/json"
	"fmt"
	"sync"

	"github.com/Project-Helianthus/helianthus-ebusgo/adaptermux"
	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type lentObservation struct {
	attach     func(busEvent func(event any) error, symbol func(event any)) (detach func())
	efficiency lentWatchEfficiency
	started    bool
}

// AttachLentPassive registers the host's passive and active event attachment before Start.
func (f *Factory) AttachLentPassive(key semdriver.InstanceKey, attach func(busEvent func(event any) error, symbol func(event any)) (detach func())) error {
	if attach == nil {
		return fmt.Errorf("nil lent passive attachment for instance %q", key)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	registration := f.lentObservations[key]
	if registration.started {
		return fmt.Errorf("instance %q already started", key)
	}
	if registration.attach != nil {
		return fmt.Errorf("instance %q already has a lent passive attachment", key)
	}
	registration.attach = attach
	f.lentObservations[key] = registration
	return nil
}

// AttachLentWatchEfficiency registers the host's read and direct-apply callbacks before Start.
func (f *Factory) AttachLentWatchEfficiency(key semdriver.InstanceKey, read, directApply func(doc []byte)) error {
	if read == nil || directApply == nil {
		return fmt.Errorf("nil lent watch-efficiency callback for instance %q", key)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	registration := f.lentObservations[key]
	if registration.started {
		return fmt.Errorf("instance %q already started", key)
	}
	if registration.efficiency.read != nil {
		return fmt.Errorf("instance %q already has lent watch-efficiency callbacks", key)
	}
	registration.efficiency = lentWatchEfficiency{read: read, directApply: directApply}
	f.lentObservations[key] = registration
	return nil
}

func (f *Factory) startLentObservation(key semdriver.InstanceKey, cfg *owner.Config, substrate *owner.Substrate) (closeStream func() error) {
	f.mu.Lock()
	registration := f.lentObservations[key]
	registration.started = true
	f.lentObservations[key] = registration
	f.mu.Unlock()

	if !substrate.Lent {
		return nil
	}
	if registration.efficiency.read != nil {
		cfg.WatchEfficiencyObserver = registration.efficiency
	}
	if registration.attach == nil {
		return nil
	}
	stream, deliver := adaptermux.NewPassiveStream()
	substrate.PassiveTransport = stream
	substrate.AttachActiveObserver = func(observer protocol.BusObserver) func() {
		return registration.attachObserver(observer, deliver)
	}
	return stream.Close
}

func (registration lentObservation) attachObserver(observer protocol.BusObserver, deliver func(transport.StreamEvent)) func() {
	var mu sync.RWMutex
	attached := true
	busEvent := func(value any) error {
		event, ok := value.(protocol.BusEvent)
		if !ok {
			return nil
		}
		mu.RLock()
		defer mu.RUnlock()
		if !attached {
			return nil
		}
		return observer.OnBusEvent(event)
	}
	symbol := func(value any) {
		event, ok := value.(transport.StreamEvent)
		if !ok {
			return
		}
		mu.RLock()
		defer mu.RUnlock()
		if attached {
			deliver(event)
		}
	}
	disarm := func() {
		mu.Lock()
		attached = false
		mu.Unlock()
	}
	detach := registration.attach(busEvent, symbol)
	if detach == nil {
		disarm()
		return nil
	}
	return func() {
		disarm()
		detach()
	}
}

type lentWatchEfficiency struct {
	read        func(doc []byte)
	directApply func(doc []byte)
}

type lentWatchKey struct {
	Canonical string
	Family    engine.WatchFamily
}

func lentWatchKeyDocument(key engine.WatchKey) *lentWatchKey {
	if key == nil {
		return nil
	}
	return &lentWatchKey{Canonical: key.Canonical(), Family: key.Family()}
}

type lentWatchDescriptor struct {
	engine.WatchDescriptor
	Key *lentWatchKey
}

func (observer lentWatchEfficiency) ObserveWatchRead(event engine.WatchEfficiencyReadEvent) {
	doc, err := json.Marshal(struct {
		engine.WatchEfficiencyReadEvent
		Key        *lentWatchKey
		Descriptor lentWatchDescriptor
	}{
		WatchEfficiencyReadEvent: event,
		Key:                      lentWatchKeyDocument(event.Key),
		Descriptor:               lentWatchDescriptor{WatchDescriptor: event.Descriptor, Key: lentWatchKeyDocument(event.Descriptor.Key)},
	})
	if err == nil {
		observer.read(doc)
	}
}

func (observer lentWatchEfficiency) ObserveWatchDirectApply(event engine.WatchEfficiencyDirectApplyEvent) {
	doc, err := json.Marshal(struct {
		engine.WatchEfficiencyDirectApplyEvent
		Key        *lentWatchKey
		Descriptor lentWatchDescriptor
	}{
		WatchEfficiencyDirectApplyEvent: event,
		Key:                             lentWatchKeyDocument(event.Key),
		Descriptor:                      lentWatchDescriptor{WatchDescriptor: event.Descriptor, Key: lentWatchKeyDocument(event.Descriptor.Key)},
	})
	if err == nil {
		observer.directApply(doc)
	}
}
