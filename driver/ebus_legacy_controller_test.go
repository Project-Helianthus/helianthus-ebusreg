package driver

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

// runLegacyControllerPass starts a stepped instance on a controller, runs
// discovery and the older controller read, and returns the member with the
// B504 requests of the whole run.
func runLegacyControllerPass(t *testing.T, answer func(command []byte) ([]byte, bool)) (any, []string) {
	t.Helper()
	wire := &steppedPassWire{requested: make(chan struct{}), answer: answer}
	busCtx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	bus := protocol.NewBus(wire, protocol.BusConfig{Observer: protocol.BusObserverFunc(wire.observe)}, 0)
	bus.Run(busCtx)
	devices := registry.NewDeviceRegistry(nil)
	devices.Register(registry.DeviceInfo{Address: 0x15, Manufacturer: "Vaillant", DeviceID: "CONTROLLER"})
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{Bus: bus, Transport: wire, Registry: devices}, nil
	})
	plans, err := factory.Plan(semdriver.Config{
		Instance: "older", Enabled: true, Transport: json.RawMessage(`{"scan_source":49}`),
		Options: optionsWithoutStartupScan(t, json.RawMessage(`{"state_interval":"1h"}`)),
	})
	if err != nil || len(plans) != 1 {
		t.Fatalf("plan: %v, %v", plans, err)
	}
	built, err := factory.Construct(context.Background(), plans[0])
	if err != nil {
		t.Fatal(err)
	}
	steps := built.(*instance)
	now := time.Date(2040, time.March, 4, 12, 0, 0, 0, time.UTC)
	steps.HoldPolling()
	steps.SetPollTiming(func() time.Time { return now }, func(_ context.Context, d time.Duration) bool {
		now = now.Add(d)
		return true
	})
	session := newIndexedSession(plans[0].Instance)
	startSteppedPassFixture(t, built, session)
	assertSteppedRefresh(t, steps.RunRefreshStep, "discovery")
	assertSteppedRefresh(t, steps.RunRefreshStep, "legacy_controller")
	member, _ := readQueryDocument(t, session.registry.(*indexedRegistry), "legacy_controller")
	var requests []string
	for _, request := range wire.drainRequests() {
		if strings.HasPrefix(request, "b504:") {
			requests = append(requests, request)
		}
	}
	return member, requests
}

// withoutExtendedRegisters refuses every extended register read and answers
// the operational reads it holds.
func withoutExtendedRegisters(operational map[byte][]byte) func([]byte) ([]byte, bool) {
	return func(command []byte) ([]byte, bool) {
		switch command[3] {
		case 0x24:
			return nil, true
		case 0x04:
			return operational[command[5]], true
		}
		return nil, false
	}
}

func TestFactoryServesAnOlderController(t *testing.T) {
	member, requests := runLegacyControllerPass(t, withoutExtendedRegisters(map[byte][]byte{
		0x0D: {0x04}, 0x09: {0x00, 0x14, 0x00, 0x15, 0x03},
	}))
	if !slices.Equal(requests, []string{"b504:0d", "b504:09"}) {
		t.Fatalf("requests = %v", requests)
	}
	planes := member.(map[string]any)["planes"].([]any)
	if len(planes) != 2 {
		t.Fatalf("member = %v", member)
	}
	reads := planes[0].(map[string]any)["reads"].([]any)
	status := reads[0].(map[string]any)
	parameters := reads[1].(map[string]any)
	room := parameters["fields"].([]any)[0].(map[string]any)
	if status["raw_hex"] != "04" || parameters["raw_hex"] != "0014001503" ||
		room["name"] != "room_temp" || room["raw_hex"] != "0014" || room["grade"] != "Hypothesis" ||
		!reflect.DeepEqual(room["value"], decodeMethodJSON(t, "20")) {
		t.Fatalf("member = %v", member)
	}
}

func TestFactoryDoesNotReadAControllerWithExtendedRegisters(t *testing.T) {
	member, requests := runLegacyControllerPass(t, nil)
	if member != nil || len(requests) != 0 {
		t.Fatalf("member = %v, requests = %v", member, requests)
	}
}

func TestFactoryServesAnEmptyMemberForASilentController(t *testing.T) {
	member, requests := runLegacyControllerPass(t, withoutExtendedRegisters(nil))
	if member != nil || !slices.Equal(requests, []string{"b504:0d", "b504:09"}) {
		t.Fatalf("member = %v, requests = %v", member, requests)
	}
}
