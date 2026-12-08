package driver

import (
	"fmt"

	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/router"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// Registry returns the device registry of the running instance.
func (f *Factory) Registry(key semdriver.InstanceKey) (*registry.DeviceRegistry, error) {
	devices, _, err := f.runningViews(key)
	return devices, err
}

// Router returns the device method router of the running instance.
func (f *Factory) Router(key semdriver.InstanceKey) (*router.BusEventRouter, error) {
	_, eventRouter, err := f.runningViews(key)
	return eventRouter, err
}

func (f *Factory) runningViews(key semdriver.InstanceKey) (*registry.DeviceRegistry, *router.BusEventRouter, error) {
	built, err := f.admissionInstance(key)
	if err != nil {
		return nil, nil, err
	}
	built.mu.Lock()
	defer built.mu.Unlock()
	if built.cancel == nil {
		return nil, nil, fmt.Errorf("instance %q is not running", key)
	}
	return built.substrate.Registry, built.substrate.Router, nil
}
