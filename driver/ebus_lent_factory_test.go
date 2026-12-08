package driver

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/router"
)

func TestLentFactoryStartsOnHostSubstrate(t *testing.T) {
	raw := newSimulatedTransport()
	t.Cleanup(func() { _ = raw.Close() })
	bus := protocol.NewBus(raw, protocol.BusConfig{}, 1)
	devices := registry.NewDeviceRegistry(nil)
	eventRouter := router.NewBusEventRouter(bus)
	var opened int
	var startContext context.Context
	factory := NewLentFactory(func(ctx context.Context) (any, any, any, any, func() int, func() string, error) {
		opened++
		if ctx != startContext {
			t.Fatal("lend did not receive the Start context")
		}
		if opened == 2 {
			return devices, bus, raw, nil, nil, nil, nil
		}
		return devices, bus, raw, eventRouter, func() int { return 7 }, func() string { return "warming_up" }, nil
	})

	for index, key := range []string{"host-bus", "host-bus-without-router"} {
		built := constructHeld(t, factory, planInstance(t, factory, key, 17, time.Second))
		if opened != index {
			t.Fatal("Plan or Construct called lend")
		}
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		startContext = ctx
		if err := built.Start(ctx, newIndexedSession(built.key)); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { built.Stop(context.Background()) })
		substrate := built.substrate
		if opened != index+1 || !built.running() || !substrate.Lent {
			t.Fatalf("opens = %d, running = %t, lent = %t", opened, built.running(), substrate.Lent)
		}
		if substrate.Registry != devices || substrate.Bus != bus || substrate.Transport != raw {
			t.Fatal("started instance did not retain the host registry, bus and transport")
		}
		if index == 0 {
			if substrate.Router != eventRouter || substrate.RefreshRouterPlanes == nil || substrate.RefreshRouterPlanes() != 7 ||
				substrate.PassiveState == nil || substrate.PassiveState() != "warming_up" {
				t.Fatal("started instance did not retain the host router and callbacks")
			}
		} else if substrate.Router != nil || substrate.RefreshRouterPlanes != nil || substrate.PassiveState != nil {
			t.Fatal("started instance replaced omitted router or callbacks")
		}
		if report := built.Stop(ctx); !report.Confirmed || report.Err != nil || built.running() || raw.closed() {
			t.Fatalf("stop = %+v, running = %t, host transport closed = %t", report, built.running(), raw.closed())
		}
	}
}

func TestLentFactoryRejectsInvalidHostSubstrate(t *testing.T) {
	raw := newSimulatedTransport()
	t.Cleanup(func() { _ = raw.Close() })
	bus := protocol.NewBus(raw, protocol.BusConfig{}, 1)
	valid := map[string]any{
		"registry": registry.NewDeviceRegistry(nil), "bus": bus,
		"transport": raw, "router": router.NewBusEventRouter(bus),
	}
	for _, test := range []struct {
		argument string
		nilValue any
	}{
		{"registry", (*registry.DeviceRegistry)(nil)},
		{"bus", (*protocol.Bus)(nil)},
		{"transport", (*simulatedTransport)(nil)},
		{"router", (*router.BusEventRouter)(nil)},
	} {
		for _, invalid := range []struct {
			name  string
			value any
		}{{"wrong type", "invalid"}, {"typed nil", test.nilValue}} {
			t.Run(test.argument+"/"+invalid.name, func(t *testing.T) {
				values := maps.Clone(valid)
				values[test.argument] = invalid.value
				factory := NewLentFactory(func(context.Context) (any, any, any, any, func() int, func() string, error) {
					return values["registry"], values["bus"], values["transport"], values["router"], nil, nil, nil
				})
				want := fmt.Sprintf("invalid lent %s of type %T", test.argument, invalid.value)
				if err := startRejectedLentInstance(t, factory); err == nil || err.Error() != want {
					t.Fatalf("start error = %v, want %q", err, want)
				}
				if raw.closed() || raw.Writes() != 0 {
					t.Fatal("failed Start used or closed the host transport")
				}
			})
		}
	}
}

func TestLentFactoryReturnsLendError(t *testing.T) {
	want := errors.New("synthetic lend error")
	factory := NewLentFactory(func(context.Context) (any, any, any, any, func() int, func() string, error) {
		return nil, nil, nil, nil, nil, nil, want
	})
	if err := startRejectedLentInstance(t, factory); err != want {
		t.Fatalf("start error = %v, want original error %v", err, want)
	}
}

func startRejectedLentInstance(t *testing.T, factory *Factory) error {
	t.Helper()
	ctx := context.Background()
	built := constructHeld(t, factory, planInstance(t, factory, "host-bus", 17, time.Second))
	t.Cleanup(func() { built.Stop(ctx) })
	session := newIndexedSession(built.key)
	err := built.Start(ctx, session)
	registry := session.registry.(*indexedRegistry)
	if built.running() || built.acquired != nil || len(registry.members) != 0 || registry.view.Root != "" {
		t.Fatal("failed Start ran the instance or registered native members")
	}
	return err
}
