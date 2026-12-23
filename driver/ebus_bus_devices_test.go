package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

type busFixture struct {
	t        *testing.T
	factory  *Factory
	instance *instance
	bound    *indexedRegistry
	devices  *registry.DeviceRegistry
	wire     *steppedPassWire
	mu       sync.Mutex
	frames   []protocol.Frame
}

func startBusFixture(t *testing.T, devices ...registry.DeviceInfo) *busFixture {
	t.Helper()
	f := &busFixture{t: t, devices: registry.NewDeviceRegistry(nil)}
	for _, device := range devices {
		f.devices.Register(device)
	}
	f.wire = &steppedPassWire{requested: make(chan struct{}), answer: func(command []byte) ([]byte, bool) {
		// B523 and the OP04 pump command reply with a positive feedback byte.
		switch {
		case command[3] == 0x23 && command[5] == 2:
			return []byte{1, 0}, true
		case command[3] == 0x23, command[3] == 0x12 && command[5] == 4:
			return []byte{1}, true
		}
		return nil, false
	}}
	busCtx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	bus := protocol.NewBus(f.wire, protocol.BusConfig{Observer: protocol.BusObserverFunc(func(event protocol.BusEvent) error {
		if event.Kind == protocol.BusEventRequestComplete && event.HasRequest {
			frame := event.Request
			frame.Data = bytes.Clone(frame.Data)
			f.mu.Lock()
			f.frames = append(f.frames, frame)
			f.mu.Unlock()
		}
		return nil
	})}, 0)
	bus.Run(busCtx)
	f.factory = NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{Bus: bus, Transport: f.wire, Registry: f.devices}, nil
	})
	plans, err := f.factory.Plan(semdriver.Config{
		Instance: "bus-devices", Enabled: true, Transport: json.RawMessage(`{"scan_source":49}`), Options: optionsWithoutStartupScan(t, nil),
	})
	if err != nil || len(plans) != 1 {
		t.Fatalf("plan: %v, %v", plans, err)
	}
	built, err := f.factory.Construct(context.Background(), plans[0])
	if err != nil {
		t.Fatal(err)
	}
	f.instance = built.(*instance)
	if err := f.factory.AwaitAdmission(plans[0].Instance); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2040, time.March, 4, 12, 0, 0, 0, time.UTC)
	f.instance.HoldPolling()
	f.instance.SetPollTiming(func() time.Time { return now }, func(_ context.Context, d time.Duration) bool {
		now = now.Add(d)
		return true
	})
	f.bound = &indexedRegistry{
		instance: plans[0].Instance, root: semdriver.NodeRef{Bridge: "test-bridge", ID: "test-root"},
		members: make(map[semdriver.MemberKey]semdriver.NativeReader),
		methods: make(map[semdriver.MemberKey]semdriver.NativeMethod),
	}
	startSteppedPassFixture(t, built, &indexedSession{registry: f.bound})
	f.admit(0x31, 0x36)
	return f
}

func (f *busFixture) admit(source, companion byte) {
	f.t.Helper()
	if err := f.factory.Admit(f.instance.key, source, companion); err != nil {
		f.t.Fatal(err)
	}
}

// busDiscoveryWindow ends a discovery step. The scripted wire never completes
// the startup priming, which retries until the step ends.
const busDiscoveryWindow = 2 * time.Second

func (f *busFixture) discover() {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), busDiscoveryWindow)
	defer cancel()
	if err := f.instance.RunRefreshStep(ctx, "discovery"); err != nil {
		f.t.Fatal(err)
	}
}

func (f *busFixture) drain() []protocol.Frame {
	f.mu.Lock()
	defer f.mu.Unlock()
	frames := f.frames
	f.frames = nil
	return frames
}

// nodes returns the sorted methods of every node that is a heat pump, an interface unit or a module.
func (f *busFixture) nodes() map[string][]string {
	nodes := make(map[string][]string)
	for key := range f.bound.methods {
		_, local, found := strings.Cut(string(key.Node), "/"+string(transportProvider)+"/")
		if found && strings.HasPrefix(local, "native.") {
			nodes[local] = append(nodes[local], string(key.Local))
		}
	}
	for _, methods := range nodes {
		slices.Sort(methods)
	}
	return nodes
}

func (f *busFixture) method(node string, local semdriver.MemberID) semdriver.NativeMethod {
	f.t.Helper()
	for key, method := range f.bound.methods {
		if key.Local == local && strings.HasSuffix(string(key.Node), "/"+node) {
			return method
		}
	}
	f.t.Fatalf("no method %s on %s: %v", local, node, f.nodes())
	return nil
}

func sortedMethods(extra ...string) []string {
	methods := append([]string{"decode_b517_local_guard", "decode_vaillant_catalogue", "retained_registers", "write_legacy_symbolic"}, extra...)
	slices.Sort(methods)
	return methods
}

var (
	heatPumpMethods = sortedMethods("read_power_limits", "set_accessory_relays", "set_circulation_pump",
		"set_diverter_valve", "set_heating_pump", "set_io_expander")
	interfaceUnitMethods = sortedMethods()
	moduleMethods        = sortedMethods("set_module_mixer", "set_module_outputs")
)

func syntheticBusDevices(serial func(string) string) []registry.DeviceInfo {
	var devices []registry.DeviceInfo
	for _, device := range []struct {
		address byte
		id      string
	}{{0x08, "EHP00"}, {0x76, "HMU00"}, {0x52, "VR_70"}, {0x26, "VR_71"}} {
		devices = append(devices, registry.DeviceInfo{
			Address: device.address, Manufacturer: "Vaillant", DeviceID: device.id, SerialNumber: serial(device.id),
		})
	}
	return devices
}

func TestEbusFactoryRegistersBusDevicesWithoutSerial(t *testing.T) {
	f := startBusFixture(t, syntheticBusDevices(func(string) string { return "" })...)
	f.discover()
	f.discover()
	want := map[string][]string{
		"native.heat_pump.address_08":                heatPumpMethods,
		"native.heat_pump_interface_unit.address_76": interfaceUnitMethods,
		"native.function_module_vr_70.address_52":    moduleMethods,
		"native.function_module_vr_71.address_26":    moduleMethods,
	}
	if got := f.nodes(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("nodes = %v, want %v", got, want)
	}
	if value, err := f.method("native.heat_pump.address_08", "retained_registers")(context.Background(), []byte("{}")); err == nil {
		t.Fatalf("a device without a qualified identity served retained replies: %s", value)
	}
}

func TestEbusFactoryRegistersBusDevicesBySerial(t *testing.T) {
	f := startBusFixture(t, syntheticBusDevices(func(id string) string { return "synthetic-" + id })...)
	f.discover()
	f.discover()
	got := f.nodes()
	if len(got) != 4 {
		t.Fatalf("nodes = %v, want four", got)
	}
	for node, methods := range got {
		if strings.Contains(node, "address_") {
			t.Errorf("serial device is named after its bus position: %s", node)
		}
		class := strings.Split(node, ".")[1]
		want := moduleMethods
		switch class {
		case "heat_pump":
			want = heatPumpMethods
		case "heat_pump_interface_unit":
			want = interfaceUnitMethods
		}
		if fmt.Sprint(methods) != fmt.Sprint(want) {
			t.Errorf("%s methods = %v, want %v", node, methods, want)
		}
		if value, err := f.method(node, "retained_registers")(context.Background(), []byte("{}")); err != nil || string(value) != "[]" {
			t.Errorf("%s retained replies = %s, %v", node, value, err)
		}
	}
}

func TestEbusFactoryHasNoBusDeviceNodeWithoutDevice(t *testing.T) {
	// A boiler, an unrelated identity and another manufacturer's identical device IDs.
	devices := []registry.DeviceInfo{
		{Address: 0x08, Manufacturer: "Vaillant", DeviceID: "BAI00"},
		{Address: 0x15, Manufacturer: "Vaillant", DeviceID: "test-device"},
		{Address: 0x52, Manufacturer: "other", DeviceID: "VR_70"},
		{Address: 0x26, Manufacturer: "other", DeviceID: "VR_71"},
		{Address: 0x76, Manufacturer: "other", DeviceID: "HMU00"},
	}
	f := startBusFixture(t, devices...)
	f.discover()
	if got := f.nodes(); len(got) != 0 {
		t.Fatalf("nodes without a heat pump or module: %v", got)
	}
}

type busCommand struct {
	node      string
	local     semdriver.MemberID
	input     string
	target    byte
	secondary byte
	data      []byte
}

func busCommands() []busCommand {
	const pump, unit = "native.heat_pump.address_08", "native.heat_pump_interface_unit.address_76"
	const six, twelve = "native.function_module_vr_70.address_52", "native.function_module_vr_71.address_26"
	arguments := func(data ...byte) string {
		encoded, _ := json.Marshal(append([]byte{}, data...))
		return string(encoded)
	}
	const symbolic = `{"address":4660,"data":"Qg=="}`
	symbolicData := []byte{0xc0, 0, 0x34, 0x12, 0x42}
	return []busCommand{
		{pump, "set_circulation_pump", arguments(100), 0x08, 0x12, []byte{0, 100}},
		{pump, "set_diverter_valve", arguments(0xfe), 0x08, 0x12, []byte{2, 0xfe}},
		{pump, "set_heating_pump", arguments(0xff), 0x08, 0x12, []byte{4, 0xff}},
		{pump, "set_accessory_relays", arguments(1, 100, 255), 0x08, 0x12, []byte{5, 1, 100, 255}},
		{pump, "read_power_limits", arguments(), 0x08, 0x12, []byte{7}},
		{pump, "set_io_expander", arguments(3, 2), 0x08, 0x12, []byte{0x0f, 3, 2}},
		{six, "set_module_outputs", arguments(0, 1, 2, 3, 254, 255, 250), 0x52, 0x23, []byte{1, 0, 1, 2, 3, 254, 255, 250}},
		{six, "set_module_mixer", arguments(1, 1, 60), 0x52, 0x23, []byte{2, 1, 1, 60}},
		{twelve, "set_module_outputs", arguments(0, 1, 2, 3, 4, 5, 6, 7, 8, 253, 254, 255, 200, 255), 0x26, 0x23,
			[]byte{5, 0, 1, 2, 3, 4, 5, 6, 7, 8, 253, 254, 255, 200, 255}},
		{twelve, "set_module_mixer", arguments(2, 5, 60), 0x26, 0x23, []byte{2, 2, 5, 60}},
		{pump, "write_legacy_symbolic", symbolic, 0x08, 0x01, symbolicData},
		{unit, "write_legacy_symbolic", symbolic, 0x76, 0x01, symbolicData},
		{six, "write_legacy_symbolic", symbolic, 0x52, 0x01, symbolicData},
		{twelve, "write_legacy_symbolic", symbolic, 0x26, 0x01, symbolicData},
	}
}

func TestEbusFactoryBusDeviceCommandsUseCurrentSource(t *testing.T) {
	f := startBusFixture(t, syntheticBusDevices(func(string) string { return "" })...)
	f.discover()
	f.drain()
	call := func(source byte) {
		t.Helper()
		for _, command := range busCommands() {
			if _, err := f.method(command.node, command.local)(context.Background(), []byte(command.input)); err != nil {
				t.Fatalf("%s on %s: %v", command.local, command.node, err)
			}
			frames := f.drain()
			if len(frames) != 1 || frames[0].Source != source || frames[0].Target != command.target || frames[0].Primary != 0xb5 ||
				frames[0].Secondary != command.secondary || !bytes.Equal(frames[0].Data, command.data) {
				t.Fatalf("%s on %s from %#x sent %+v", command.local, command.node, source, frames)
			}
		}
	}
	call(0x31)
	f.admit(0x33, 0x38)
	f.drain()
	call(0x33)
	// Source address zero is a valid initiator.
	f.admit(0x00, 0x05)
	f.drain()
	call(0x00)

	if err := f.factory.Withdraw(f.instance.key); err != nil {
		t.Fatal(err)
	}
	refused := func(state string) {
		t.Helper()
		f.drain()
		for _, command := range busCommands() {
			if result, err := f.method(command.node, command.local)(context.Background(), []byte(command.input)); err == nil {
				t.Errorf("%s on %s %s returned %s", command.local, command.node, state, result)
			}
		}
		if frames := f.drain(); len(frames) != 0 {
			t.Errorf("commands %s sent %+v", state, frames)
		}
	}
	refused("without an admitted source")
	f.admit(0x31, 0x36)
	if report := f.instance.Stop(context.Background()); !report.Confirmed {
		t.Fatalf("stop: %+v", report)
	}
	refused("after the instance stopped")
}
