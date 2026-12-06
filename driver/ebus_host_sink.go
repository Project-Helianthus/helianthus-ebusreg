package driver

import (
	"fmt"
	"reflect"

	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
)

type hostSinkRegistration struct {
	sink    owner.HostSink
	started bool
}

// AttachHostSink registers the sink for an instance key before the owner starts.
func (f *Factory) AttachHostSink(instance semdriver.InstanceKey, sink owner.HostSink) error {
	if nilHostSink(sink) {
		return fmt.Errorf("nil host sink for instance %q", instance)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	registration := f.hostSinks[instance]
	if registration.started {
		return fmt.Errorf("instance %q already started", instance)
	}
	if registration.sink != nil {
		return fmt.Errorf("instance %q already has a host sink", instance)
	}
	registration.sink = sink
	f.hostSinks[instance] = registration
	return nil
}

func nilHostSink(sink owner.HostSink) bool {
	if sink == nil {
		return true
	}
	value := reflect.ValueOf(sink)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice:
		return value.IsNil()
	default:
		return false
	}
}

func (f *Factory) startHostSink(key semdriver.InstanceKey) owner.HostSink {
	f.mu.Lock()
	defer f.mu.Unlock()
	registration := f.hostSinks[key]
	registration.started = true
	f.hostSinks[key] = registration
	return registration.sink
}
