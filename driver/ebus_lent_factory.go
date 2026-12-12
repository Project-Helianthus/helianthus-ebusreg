package driver

import (
	"context"
	"fmt"
	"reflect"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/router"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// NewLentFactory constructs a factory that starts on substrate values supplied by the host.
func NewLentFactory(lend func(ctx context.Context) (registry, bus, transport, router any, refreshPlanes func() int, passiveState func() string, err error)) *Factory {
	factory := NewFactoryWithTransport(func(ctx context.Context, _ owner.Config) (owner.Substrate, error) {
		registryValue, busValue, transportValue, routerValue, refreshPlanes, passiveState, err := lend(ctx)
		if err != nil {
			return owner.Substrate{}, err
		}
		devices, ok := registryValue.(*registry.DeviceRegistry)
		if !ok || devices == nil {
			return owner.Substrate{}, fmt.Errorf("invalid lent registry of type %T", registryValue)
		}
		bus, ok := busValue.(*protocol.Bus)
		if !ok || bus == nil {
			return owner.Substrate{}, fmt.Errorf("invalid lent bus of type %T", busValue)
		}
		raw, ok := transportValue.(transport.RawTransport)
		if !ok || nilLentTransport(raw) {
			return owner.Substrate{}, fmt.Errorf("invalid lent transport of type %T", transportValue)
		}
		eventRouter, ok := routerValue.(*router.BusEventRouter)
		if routerValue != nil && (!ok || eventRouter == nil) {
			return owner.Substrate{}, fmt.Errorf("invalid lent router of type %T", routerValue)
		}
		return owner.Substrate{
			Registry:            devices,
			Bus:                 bus,
			Transport:           raw,
			Router:              eventRouter,
			RefreshRouterPlanes: refreshPlanes,
			PassiveState:        passiveState,
			Lent:                true,
		}, nil
	})
	factory.lentBusViews = make(map[semdriver.InstanceKey]lentBusViewRegistration)
	return factory
}

func nilLentTransport(raw transport.RawTransport) bool {
	value := reflect.ValueOf(raw)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice:
		return value.IsNil()
	default:
		return false
	}
}
