package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

// The fixtures below are synthetic. They name one device of each maker at a bus
// position of the maker's protocol page.
var (
	syntheticWolfBurner    = registry.DeviceInfo{Address: 0x08, Manufacturer: "0x19", DeviceID: "synthetic"}
	syntheticWRSol         = registry.DeviceInfo{Address: 0xf7, Manufacturer: "0x10", DeviceID: "synthetic"}
	syntheticBurnerControl = registry.DeviceInfo{Address: 0x18, Manufacturer: "0x50", DeviceID: "synthetic"}
	syntheticUnknownMaker  = registry.DeviceInfo{Address: 0x26, Manufacturer: "0x99", DeviceID: "synthetic"}

	syntheticWolfFlowID = []byte{0x28, 0x0d, 0x00}
)

const (
	wolfNode          = "native.wolf.address_08"
	weishauptNode     = "native.weishaupt.address_f7"
	kromschroederNode = "native.kromschroeder.address_18"
)

type vendorFixture struct {
	t        *testing.T
	instance *instance
	factory  *Factory
	bound    *indexedRegistry
	stream   *passiveFixtureStream

	mu     sync.Mutex
	now    time.Time
	frames []protocol.Frame
	// answer, when set, replies before the answers of the three makers.
	answer func(command []byte) ([]byte, bool)
}

func vendorWireAnswer(command []byte) ([]byte, bool) {
	// The command holds the header, the data and its check byte.
	target, primary, secondary, data := command[1], command[2], command[3], command[5:5+int(command[4])]
	switch {
	case primary == 0x50 && secondary == 0x22:
		if bytes.Equal(data, syntheticWolfFlowID) {
			return []byte{0xc4, 0x01}, true // 45.2 degrees
		}
		return []byte{0x2a, 0x00}, true
	case primary == 0x07 && secondary == 0x04 && target == 0xfc:
		return []byte{0x10, 'W', 'R', 'S', 'O', 'L', 0x02, 0x40, 0x01, 0x00}, true
	case primary == 0x09 && secondary == 0x00:
		return []byte{0xf4, 0x01}, true
	case primary == 0x50 && secondary == 0x00:
		return []byte{0x07}, true
	}
	return nil, false
}

// startVendorFixture starts one admitted instance on a simulated bus with an
// active wire and a passive lane, with polling held so that each test runs the
// idle pass itself.
func startVendorFixture(t *testing.T, session func(semdriver.NativeRegistry) semdriver.Session, devices ...registry.DeviceInfo) *vendorFixture {
	t.Helper()
	f := &vendorFixture{t: t, stream: newPassiveFixtureStream(), now: time.Date(2040, time.March, 4, 12, 0, 0, 0, time.UTC)}
	source := registry.NewDeviceRegistry(nil)
	for _, device := range devices {
		source.Register(device)
	}
	wire := &steppedPassWire{requested: make(chan struct{}), answer: func(command []byte) ([]byte, bool) {
		switch {
		case command[3] == 0x23 && command[5] == 2:
			return []byte{1, 0}, true
		case command[3] == 0x23, command[3] == 0x12 && command[5] == 4:
			return []byte{1}, true
		}
		if f.answer != nil {
			if data, ok := f.answer(command); ok {
				return data, true
			}
		}
		return vendorWireAnswer(command)
	}}
	chain := &passiveFixtureObserver{wire: wire, pressure: make(chan protocol.BusEvent, 1)}
	busCtx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	bus := protocol.NewBus(wire, protocol.BusConfig{Observer: protocol.BusObserverFunc(func(event protocol.BusEvent) error {
		if event.Kind == protocol.BusEventRequestComplete && event.HasRequest {
			frame := event.Request
			frame.Data = bytes.Clone(frame.Data)
			f.mu.Lock()
			f.frames = append(f.frames, frame)
			f.mu.Unlock()
		}
		return chain.OnBusEvent(event)
	})}, 0)
	bus.Run(busCtx)
	f.factory = NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{Bus: bus, Transport: wire, Registry: source,
			PassiveTransport: f.stream, AttachActiveObserver: chain.attach}, nil
	})
	plans, err := f.factory.Plan(semdriver.Config{
		Instance: "vendor-devices", Enabled: true, Transport: json.RawMessage(passiveFixtureTransport),
		Options: optionsWithoutStartupScan(t, json.RawMessage(passiveStateOptions)),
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
	f.instance.HoldPolling()
	f.instance.SetPollTiming(func() time.Time {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.now
	}, func(_ context.Context, d time.Duration) bool {
		f.advance(d)
		return true
	})
	f.bound = &indexedRegistry{
		instance: plans[0].Instance, root: semdriver.NodeRef{Bridge: "test-bridge", ID: "test-root"},
		members: make(map[semdriver.MemberKey]semdriver.NativeReader),
		methods: make(map[semdriver.MemberKey]semdriver.NativeMethod),
	}
	started := semdriver.Session(&indexedSession{registry: f.bound})
	if session != nil {
		started = session(f.bound)
	}
	if err := built.Start(context.Background(), started); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if report := built.Stop(context.Background()); !report.Confirmed || report.Err != nil {
			t.Errorf("stop: %+v", report)
		}
	})
	if err := f.factory.Admit(f.instance.key, 0x31, 0x36); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *vendorFixture) advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
}

func (f *vendorFixture) step(name string) {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), steppedRefreshWatchdog)
	defer cancel()
	if err := f.instance.RunRefreshStep(ctx, name); err != nil {
		f.t.Fatal(err)
	}
}

func (f *vendorFixture) drain() []protocol.Frame {
	f.mu.Lock()
	defer f.mu.Unlock()
	frames := f.frames
	f.frames = nil
	return frames
}

func (f *vendorFixture) nodes() []string {
	var nodes []string
	for key := range f.bound.methods {
		if key.Local == "vendor_observations" {
			_, local, _ := strings.Cut(string(key.Node), "/"+string(transportProvider)+"/")
			nodes = append(nodes, local)
		}
	}
	slices.Sort(nodes)
	return nodes
}

type vendorObserved struct {
	Command  struct{ Primary, Secondary byte }
	Name     string
	Raw      []byte
	Value    json.RawMessage
	Selector []byte
}

func (o vendorObserved) key() string {
	return fmt.Sprintf("%02x%02x/%x", o.Command.Primary, o.Command.Secondary, o.Selector)
}

func (f *vendorFixture) observations(node string) map[string]vendorObserved {
	f.t.Helper()
	for key, method := range f.bound.methods {
		if key.Local != "vendor_observations" || !strings.HasSuffix(string(key.Node), "/"+node) {
			continue
		}
		encoded, err := method(context.Background(), []byte("{}"))
		if err != nil {
			f.t.Fatal(err)
		}
		var view struct{ Observations []vendorObserved }
		if err := json.Unmarshal(encoded, &view); err != nil {
			f.t.Fatal(err)
		}
		observed := make(map[string]vendorObserved)
		for _, observation := range view.Observations {
			observed[observation.key()] = observation
		}
		return observed
	}
	f.t.Fatalf("no vendor_observations on %s: %v", node, f.nodes())
	return nil
}

// await returns the observation the passive consumer records for key.
func (f *vendorFixture) await(node, key string) vendorObserved {
	f.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if observation, ok := f.observations(node)[key]; ok {
			return observation
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("no observation %s on %s: %v", key, node, f.observations(node))
		}
		time.Sleep(time.Millisecond)
	}
}

func (f *vendorFixture) assertObserved(node, key, name string, raw []byte, value string) {
	f.t.Helper()
	observation := f.await(node, key)
	if observation.Name != name || !bytes.Equal(observation.Raw, raw) {
		f.t.Fatalf("%s %s = %s raw %x, want %s raw %x", node, key, observation.Name, observation.Raw, name, raw)
	}
	if value == "null" {
		if string(observation.Value) != "null" {
			f.t.Fatalf("%s %s has the value %s, want none", node, key, observation.Value)
		}
	} else if !strings.Contains(string(observation.Value), value) {
		f.t.Fatalf("%s %s value = %s, want %s", node, key, observation.Value, value)
	}
}

func TestEbusFactoryShowsTheDevicesOfOtherMakers(t *testing.T) {
	f := startVendorFixture(t, nil, syntheticWolfBurner, syntheticWRSol, syntheticBurnerControl, syntheticUnknownMaker)
	if got, want := f.nodes(), []string{kromschroederNode, weishauptNode, wolfNode}; !slices.Equal(got, want) {
		t.Fatalf("nodes = %v, want %v", got, want)
	}
	f.step("idle")

	reads := make(map[string]int)
	for _, frame := range f.drain() {
		if frame.Source != 0x31 {
			t.Fatalf("read from %02x: %+v", frame.Source, frame)
		}
		reads[fmt.Sprintf("%02x:%02x%02x", frame.Target, frame.Primary, frame.Secondary)]++
	}
	// The device of the unknown maker gets the one Brink recognition read, which
	// it does not answer.
	wrsolRAM := reads["fc:0900"]
	want := map[string]int{"08:5022": 26, "26:4022": 1, "fc:0704": 1, "fc:0900": wrsolRAM, "18:5000": 5}
	if fmt.Sprint(reads) != fmt.Sprint(want) || wrsolRAM < 2 {
		t.Fatalf("documented reads = %v, want %v", reads, want)
	}

	// Each read is one message with its reply.
	for node, count := range map[string]int{wolfNode: 26, weishauptNode: 1 + wrsolRAM, kromschroederNode: 5} {
		if got := len(f.observations(node)); got != count {
			t.Fatalf("%s observations = %d, want %d", node, got, count)
		}
	}
	f.assertObserved(wolfNode, "5022/280d00", "service_parameter", []byte{0xc4, 0x01}, `"Value":45.2`)
	f.assertObserved(wolfNode, "5022/b80200", "service_parameter", []byte{0x2a, 0x00}, `"temp_vorlauf_soll"`)
	f.assertObserved(weishauptNode, "0704/", "identification", []byte{0x10, 'W', 'R', 'S', 'O', 'L', 0x02, 0x40, 0x01, 0x00}, `"DeviceID":"WRSOL"`)
	f.assertObserved(weishauptNode, "0900/84f402", "ram", []byte{0xf4, 0x01}, `"Value":50`)
	f.assertObserved(kromschroederNode, "5000/580104", "memory_read", []byte{0x07}, `"value_raw"`)

	// The messages the devices send or receive on the bus.
	f.stream.exchange(t, protocol.Frame{Source: 0x10, Target: 0x26, Primary: 0x05, Secondary: 0x07, Data: []byte{0xaa, 0x5a}}, []byte{})
	f.stream.exchange(t, protocol.Frame{Source: 0x03, Target: 0xfe, Primary: 0x05, Secondary: 0x03, Data: []byte{0x01, 0x04, 0x32, 0x10}}, nil)
	f.stream.exchange(t, protocol.Frame{Source: 0x10, Target: 0x08, Primary: 0x05, Secondary: 0x07, Data: []byte{0xaa, 0x5a}}, []byte{})
	dateTime := []byte{0x00, 0x0a, 0x30, 0x15, 0x12, 0x04, 0x03, 0x07, 0x40}
	f.stream.exchange(t, protocol.Frame{Source: 0x10, Target: 0xfe, Primary: 0x07, Secondary: 0x00, Data: dateTime}, nil)
	f.stream.exchange(t, protocol.Frame{Source: 0x13, Target: 0xfe, Primary: 0x09, Secondary: 0x02, Data: []byte{1, 2, 3}}, nil)
	f.stream.exchange(t, protocol.Frame{Source: 0x10, Target: 0x18, Primary: 0x09, Secondary: 0x03, Data: []byte{4}}, []byte{})
	f.stream.exchange(t, protocol.Frame{Source: 0x10, Target: 0x18, Primary: 0x50, Secondary: 0x00, Data: []byte{0x12, 0x01, 0x05}}, []byte{0x0b, 0x0c})
	f.stream.exchange(t, protocol.Frame{Source: 0x03, Target: 0xfe, Primary: 0x05, Secondary: 0x04, Data: []byte{200, 100}}, nil)

	f.assertObserved(wolfNode, "0503/", "burner_status", []byte{0x01, 0x04, 0x32, 0x10}, `"burner_status"`)
	f.assertObserved(wolfNode, "0507/", "heat_request_status", []byte{0xaa, 0x5a}, `"Heizen"`)
	f.assertObserved(weishauptNode, "0700/", "date_time", dateTime, `"OutdoorC":10`)
	// An open layout, and a payload outside the documented range, keep their
	// bytes and have no value.
	f.assertObserved(kromschroederNode, "0902/", "sregr", []byte{1, 2, 3}, "null")
	f.assertObserved(kromschroederNode, "0903/", "sregw", []byte{4}, "null")
	f.assertObserved(wolfNode, "0504/", "modulation_actual", []byte{200, 100}, "null")
	f.assertObserved(kromschroederNode, "5000/120105", "memory_read", []byte{0x0b, 0x0c}, `"value_raw"`)

	// A message of one device is not one of another.
	for node, foreign := range map[string]string{wolfNode: "0700/", weishauptNode: "0503/", kromschroederNode: "0507/"} {
		if observation, ok := f.observations(node)[foreign]; ok {
			t.Fatalf("%s holds %+v", node, observation)
		}
	}
	if got, want := f.nodes(), []string{kromschroederNode, weishauptNode, wolfNode}; !slices.Equal(got, want) {
		t.Fatalf("nodes after the traffic = %v, want %v", got, want)
	}

	// A read is due again only after the configuration refresh interval.
	f.step("idle")
	if frames := vendorFrames(f.drain()); len(frames) != 0 {
		t.Fatalf("reads repeated within the refresh interval: %+v", frames)
	}
	f.advance(5 * time.Minute)
	// The traffic above may have queued tasks; the idle pass follows them.
	f.step("drain_tasks")
	f.drain()
	f.step("idle")
	if got, want := len(vendorFrames(f.drain())), 26+1+wrsolRAM+5; got != want {
		t.Fatalf("reads after the refresh interval = %d, want %d", got, want)
	}
}

// vendorFrames keeps the requests to the positions of the three makers'
// devices. A Vaillant read of the fixture goes to another address.
func vendorFrames(frames []protocol.Frame) []protocol.Frame {
	return slices.DeleteFunc(frames, func(frame protocol.Frame) bool {
		return frame.Target != 0x08 && frame.Target != 0xfc && frame.Target != 0x18
	})
}

func TestEbusFactoryAsksADeviceOfAnUnknownMakerOnce(t *testing.T) {
	silent := registry.DeviceInfo{Address: 0x3c}
	// The driver's own companion address is no device to ask.
	own := registry.DeviceInfo{Address: 0x36}
	f := startVendorFixture(t, nil, syntheticUnknownMaker, silent, own)
	var asked []string
	for _, frame := range f.idlePasses() {
		if frame.Primary == 0x40 {
			asked = append(asked, fmt.Sprintf("%02x>%02x %02x%02x %x", frame.Source, frame.Target, frame.Primary, frame.Secondary, frame.Data))
		}
	}
	if want := []string{"31>26 4022 52", "31>3c 4022 52"}; !slices.Equal(asked, want) {
		t.Fatalf("requests = %v, want %v", asked, want)
	}
	f.advance(time.Hour)
	for _, frame := range f.idlePasses() {
		if frame.Primary == 0x40 {
			t.Fatalf("a device that did not answer was asked again: %+v", frame)
		}
	}
	if nodes := f.nodes(); len(nodes) != 0 {
		t.Fatalf("nodes = %v", nodes)
	}
}

func TestEbusFactoryKeepsVaillantDevicesBesideOtherMakers(t *testing.T) {
	vaillantDevices := []registry.DeviceInfo{
		{Address: 0x15, Manufacturer: "Vaillant", DeviceID: "CTLV2", SerialNumber: "synthetic-controller"},
		{Address: 0x08, Manufacturer: "Vaillant", DeviceID: "BAI00", SerialNumber: "synthetic-boiler"},
	}
	others := []registry.DeviceInfo{
		{Address: 0x50, Manufacturer: "0x19", DeviceID: "synthetic"}, syntheticWRSol, syntheticBurnerControl,
	}
	vendorTargets := map[byte]bool{0x50: true, 0xfc: true, 0x18: true}
	run := func(devices []registry.DeviceInfo) (string, []string, int) {
		f := startVendorFixture(t, nil, devices...)
		var requests []string
		vendorReads := 0
		for range 2 {
			for _, step := range []string{"discovery", "state", "config", "system", "drain_tasks", "idle"} {
				f.step(step)
			}
		}
		for _, frame := range f.drain() {
			if vendorTargets[frame.Target] {
				vendorReads++
				continue
			}
			requests = append(requests, fmt.Sprintf("%02x>%02x %02x%02x %x", frame.Source, frame.Target, frame.Primary, frame.Secondary, frame.Data))
		}
		views, _, err := f.instance.SteppedPublicViews()
		if err != nil {
			t.Fatal(err)
		}
		delete(views, "M8SemanticRegistryState")
		delete(views, "SemanticRegistryState")
		encoded, err := json.Marshal(views)
		if err != nil {
			t.Fatal(err)
		}
		// The order among the requests follows the iteration of Go maps.
		slices.Sort(requests)
		return string(encoded), requests, vendorReads
	}
	aloneViews, aloneRequests, aloneVendor := run(vaillantDevices)
	besideViews, besideRequests, besideVendor := run(append(slices.Clone(vaillantDevices), others...))
	if aloneVendor != 0 || besideVendor == 0 {
		t.Fatalf("vendor reads alone = %d, beside = %d", aloneVendor, besideVendor)
	}
	if len(aloneRequests) == 0 || !slices.Equal(aloneRequests, besideRequests) {
		t.Fatalf("Vaillant requests differ: alone %d, beside %d", len(aloneRequests), len(besideRequests))
	}
	if aloneViews != besideViews {
		t.Fatalf("Vaillant values differ:\nalone  %s\nbeside %s", aloneViews, besideViews)
	}
}

func TestVendorDeviceKeys(t *testing.T) {
	devices := registry.NewDeviceRegistry(nil)
	bound := &indexedRegistry{
		instance: "keys", root: semdriver.NodeRef{Bridge: "test-bridge", ID: "test-root"},
		methods: make(map[semdriver.MemberKey]semdriver.NativeMethod),
	}
	vendor := newVendorDevices(devices, &factoryDevices{registry: bound}, nil)
	names := func() []string {
		var names []string
		for _, device := range vendor.identified() {
			names = append(names, device.maker+"@"+strconv.FormatUint(uint64(device.address), 16))
		}
		return names
	}
	// The maker and the position each name a different device.
	devices.Register(registry.DeviceInfo{Address: 0x08, Manufacturer: "0x19"})
	devices.Register(registry.DeviceInfo{Address: 0x50, Manufacturer: "0x19"})
	devices.Register(registry.DeviceInfo{Address: 0x18, Manufacturer: "0xC5"})
	if got, want := names(), []string{"wolf@8", "weishaupt@18", "wolf@50"}; !slices.Equal(got, want) {
		t.Fatalf("devices = %v, want %v", got, want)
	}
	// Another maker identified at a known position is another device.
	devices.Register(registry.DeviceInfo{Address: 0x18, Manufacturer: "0x50"})
	if got, want := names(), []string{"wolf@8", "kromschroeder@18", "wolf@50"}; !slices.Equal(got, want) {
		t.Fatalf("devices after another maker = %v, want %v", got, want)
	}
	// The command and the selector each name a different message.
	device := vendor.identified()[0]
	at := time.Date(2040, time.March, 4, 12, 0, 0, 0, time.UTC)
	for _, message := range []struct {
		primary, secondary byte
		selector           []byte
	}{{0x50, 0x22, []byte{1}}, {0x50, 0x22, []byte{2}}, {0x50, 0x23, []byte{1}}, {0x51, 0x22, []byte{1}}} {
		vendor.record(device, vendorRowObservation(message.primary, message.secondary, 1), message.selector, at)
	}
	vendor.record(device, vendorRowObservation(0x50, 0x22, 9), []byte{1}, at.Add(-time.Second))
	observed := vendor.observations(device)
	if len(observed) != 4 || observed[0].Raw[0] != 1 {
		t.Fatalf("observations = %+v", observed)
	}
	vendor.record(device, vendorRowObservation(0x50, 0x22, 7), []byte{1}, at.Add(time.Second))
	if observed = vendor.observations(device); len(observed) != 4 || observed[0].Raw[0] != 7 {
		t.Fatalf("observations after a later one = %+v", observed)
	}
}

func vendorRowObservation(primary, secondary, raw byte) native.VendorObservation {
	return native.VendorObservation{Command: native.VendorCommand{Primary: primary, Secondary: secondary}, Raw: []byte{raw}}
}
