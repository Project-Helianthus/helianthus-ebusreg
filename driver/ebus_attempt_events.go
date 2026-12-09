package driver

import (
	"fmt"
	"strings"
	"sync"

	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// AttemptObserver receives synchronous start outcomes and the first loss of a started instance.
// Generations count successful starts for the key. Handshake is empty when no INIT outcome is available.
// Callbacks must return promptly and must not call the host.
type AttemptObserver interface {
	Started(generation int)
	Failed(category, cause, handshake string, rejected bool)
	Lost(trigger string, generation int)
}

type attemptObserverRegistration struct {
	mu         sync.Mutex
	observer   AttemptObserver
	begun      bool
	generation int
}

// AttachAttemptObserver registers one observer for all instances of key before its first Start.
func (f *Factory) AttachAttemptObserver(key semdriver.InstanceKey, observer AttemptObserver) error {
	if observer == nil {
		return fmt.Errorf("nil attempt observer for instance %q", key)
	}
	f.mu.Lock()
	registration := f.attemptObserverFor(key)
	f.mu.Unlock()
	registration.mu.Lock()
	defer registration.mu.Unlock()
	if registration.begun {
		return fmt.Errorf("instance %q already attempted to start", key)
	}
	if registration.observer != nil {
		return fmt.Errorf("instance %q already has an attempt observer", key)
	}
	registration.observer = observer
	return nil
}

// attemptObserverFor must be called with the factory mutex held.
func (f *Factory) attemptObserverFor(key semdriver.InstanceKey) *attemptObserverRegistration {
	registration := f.attemptObservers[key]
	if registration == nil {
		registration = &attemptObserverRegistration{}
		f.attemptObservers[key] = registration
	}
	return registration
}

func (registration *attemptObserverRegistration) begin() {
	registration.mu.Lock()
	defer registration.mu.Unlock()
	registration.begun = true
}

func (registration *attemptObserverRegistration) failed(err error) {
	registration.mu.Lock()
	defer registration.mu.Unlock()
	if observer := registration.observer; observer != nil {
		failure := &StartFailure{err: err}
		handshake := strings.TrimSuffix(strings.TrimPrefix(failure.Handshake(), ", handshake=("), ")")
		observer.Failed(failure.Category(), failure.Cause(), handshake, failure.ConfigRejected())
	}
}

func (failure *terminalFailure) started(registration *attemptObserverRegistration) {
	failure.mu.Lock()
	defer failure.mu.Unlock()
	registration.mu.Lock()
	defer registration.mu.Unlock()
	registration.generation++
	observer := registration.observer
	if observer == nil {
		return
	}
	failure.attempts = registration
	failure.generation = registration.generation
	observer.Started(failure.generation)
	if failure.trigger != "" {
		observer.Lost(string(failure.trigger), failure.generation)
	}
}

func (registration *attemptObserverRegistration) lost(trigger string, generation int) {
	registration.mu.Lock()
	defer registration.mu.Unlock()
	registration.observer.Lost(trigger, generation)
}
