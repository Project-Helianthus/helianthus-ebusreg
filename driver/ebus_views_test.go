package driver

import (
	"bytes"
	"context"
	"net"
	"reflect"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
	"github.com/Project-Helianthus/helianthus-ebusgo/types"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/providers/vaillant"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/router"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestFactoryViewsMatchHostListingAndInvocation(t *testing.T) {
	reply := func(frame protocol.Frame) []byte {
		if frame.Source != 0x31 || frame.Target != 0x08 ||
			frame.Primary != 0xb5 || frame.Secondary != 0x04 || !bytes.Equal(frame.Data, []byte{0}) {
			t.Errorf("unexpected method request: %+v", frame)
		}
		return []byte{1, 0x56, 0x34, 0x12, 0x03, 0x02, 0x04, 0x26, 0x80, 0x14}
	}
	ownedFactory := NewFactory()
	owned := startOwnedViewsFixture(t, ownedFactory, "owned", reply)
	other := startOwnedViewsFixture(t, ownedFactory, "other", reply)
	device := registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant"}
	owned.substrate.Registry.Register(device)
	other.substrate.Registry.Register(device)

	conn, _ := newSubstrateFixtureWire(t, reply)
	raw := transport.NewEbusdTCPTransport(conn, time.Second, time.Second)
	bus := protocol.NewBus(raw, protocol.DefaultBusConfig(), 0)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	bus.Run(ctx)
	gatewayDevices := registry.NewDeviceRegistry(vaillant.Default())
	gatewayDevices.Register(device)
	gatewayRouter := router.NewBusEventRouter(bus)
	refreshRouterPlanes(gatewayDevices, gatewayRouter)
	injectedFactory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{
			Bus: bus, Transport: raw, Registry: gatewayDevices, Router: gatewayRouter,
		}, nil
	})
	injected, session := constructSubstrateFixture(t, injectedFactory, "injected", ownedSubstrateDocument, "")
	startSteppedPassFixture(t, injected, session)

	wantEntries, wantResult := listAndInvokeViewFixture(t, gatewayDevices, gatewayRouter)
	for _, fixture := range []struct {
		factory *Factory
		built   *instance
		devices *registry.DeviceRegistry
		router  *router.BusEventRouter
	}{
		{ownedFactory, owned, owned.substrate.Registry, owned.substrate.Router},
		{ownedFactory, other, other.substrate.Registry, other.substrate.Router},
		{injectedFactory, injected, gatewayDevices, gatewayRouter},
	} {
		t.Run(string(fixture.built.key), func(t *testing.T) {
			devices, registryErr := fixture.factory.Registry(fixture.built.key)
			eventRouter, routerErr := fixture.factory.Router(fixture.built.key)
			if registryErr != nil || routerErr != nil || devices != fixture.devices || eventRouter != fixture.router {
				t.Fatalf("factory views: registry=%p (%v), router=%p (%v), want registry=%p and router=%p",
					devices, registryErr, eventRouter, routerErr, fixture.devices, fixture.router)
			}
			entries, result := listAndInvokeViewFixture(t, devices, eventRouter)
			if !reflect.DeepEqual(entries, wantEntries) || !reflect.DeepEqual(result, wantResult) {
				t.Fatalf("entries and invoke result = %v, %v; want %v, %v", entries, result, wantEntries, wantResult)
			}
		})
	}
}

func TestFactoryViewsRejectInstancesThatAreNotRunning(t *testing.T) {
	factory := NewFactory()
	pending, _ := constructSubstrateFixture(t, factory, "pending", ownedSubstrateDocument, "")
	stopped := startOwnedViewsFixture(t, factory, "stopped", constantSubstrateReply)
	assertSubstrateStop(t, stopped)

	for _, key := range []semdriver.InstanceKey{"unknown", pending.key, stopped.key} {
		t.Run(string(key), func(t *testing.T) {
			if devices, err := factory.Registry(key); devices != nil || err == nil {
				t.Errorf("Registry(%q) = %p, %v; want nil and an error", key, devices, err)
			}
			if eventRouter, err := factory.Router(key); eventRouter != nil || err == nil {
				t.Errorf("Router(%q) = %p, %v; want nil and an error", key, eventRouter, err)
			}
		})
	}
}

func startOwnedViewsFixture(t *testing.T, factory *Factory, key string, reply func(protocol.Frame) []byte) *instance {
	t.Helper()
	built, session := constructSubstrateFixture(t, factory, key, ownedSubstrateDocument, "")
	conn, _ := newSubstrateFixtureWire(t, reply)
	built.cfg.TransportConfig.Dial = func(context.Context, string, string, time.Duration) (net.Conn, error) {
		return conn, nil
	}
	startSteppedPassFixture(t, built, session)
	return built
}

func listAndInvokeViewFixture(t *testing.T, devices *registry.DeviceRegistry, eventRouter *router.BusEventRouter) ([]registry.DeviceEntrySnapshot, any) {
	t.Helper()
	var entries []registry.DeviceEntrySnapshot
	devices.IterateSnapshots(func(entry registry.DeviceEntrySnapshot) bool {
		entries = append(entries, entry)
		return true
	})
	if len(entries) != 1 || entries[0].PrimaryAddress != 0x08 {
		t.Fatalf("registry listing = %v; want one device at the scripted address", entries)
	}
	entry, ok := devices.Lookup(entries[0].PrimaryAddress)
	if !ok {
		t.Fatal("listed device cannot be looked up for invocation")
	}
	var systemPlane router.Plane
	for _, plane := range entry.Planes() {
		if plane.Name() == "system" {
			systemPlane, _ = plane.(router.Plane)
		}
	}
	if systemPlane == nil {
		t.Fatal("listed device has no invocable system plane")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	result, err := eventRouter.Invoke(ctx, systemPlane, "get_operational_data", map[string]any{"source": byte(0x31), "op": byte(0)})
	if err != nil {
		t.Fatalf("invoke operational data: %v", err)
	}
	values, ok := result.(map[string]types.Value)
	if !ok || !values["temp"].Valid || values["temp"].Value != float64(20.5) {
		t.Fatalf("invoke result = %v; want a valid temperature of 20.5", result)
	}
	return entries, result
}
