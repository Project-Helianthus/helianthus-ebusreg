package driver

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"reflect"
	"runtime/pprof"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/router"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/tree"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

var instanceStreamNames = []string{
	"boiler_status_update", "broadcast", "dhw_update", "energy_update", "radio_devices_update", "zone_update",
}

// startOnTree starts a constructed instance as the first generation of a real semantic tree.
func startOnTree(t *testing.T, built *instance) (*tree.Tree, semdriver.NodeRef) {
	t.Helper()
	generic := newOwnedCaptureTree(t)
	if err := generic.Registry.Reserve(semdriver.Namespace{Owner: Kind, Key: "ebusreg"}, []semdriver.InstanceKey{built.key}); err != nil {
		t.Fatal(err)
	}
	bound, err := generic.Registry.Bind("ebusreg", built.key, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := built.Start(context.Background(), lentBusTreeSession{registry: bound}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { built.Stop(context.Background()) })
	return generic, bound.Root()
}

func rootMemberRef(t *testing.T, root semdriver.NodeRef, facet tree.Keyword, local string) string {
	t.Helper()
	path, err := tree.ParseNodePath("/" + string(root.ID))
	if err != nil {
		t.Fatal(err)
	}
	segment, err := tree.NativeSegment("ebusreg", semdriver.MemberID(local))
	if err != nil {
		t.Fatal(err)
	}
	return (tree.Key{Node: path, Facet: facet, Domain: tree.KeywordNative, Segment: segment}).String()
}

// subscribeStream subscribes through the tree. The subscription ends with the test.
func subscribeStream(t *testing.T, generic *tree.Tree, root semdriver.NodeRef, name, arguments string) <-chan string {
	t.Helper()
	ref := tree.StreamRef(rootMemberRef(t, root, tree.KeywordStreams, name))
	ctx, cancel := context.WithCancel(context.Background())
	events, ended := make(chan string, 256), make(chan error, 1)
	go func() {
		ended <- generic.Subscribe(ctx, ref, tree.Input{Encoded: []byte(arguments)}, func(event []byte) { events <- string(event) })
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-ended:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("%s ended with %v", name, err)
			}
		case <-time.After(steppedRefreshWatchdog):
			t.Errorf("%s did not end with its subscriber", name)
		}
	})
	return events
}

func readRootAttribute(t *testing.T, generic *tree.Tree, root semdriver.NodeRef, local string) any {
	t.Helper()
	cut, err := generic.Capture(context.Background(), tree.CutOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer closeMethodCut(t, cut)
	value, err := cut.Read(context.Background(), tree.AttrRef(rootMemberRef(t, root, tree.KeywordAttributes, local)), tree.ReadOptions{})
	if err != nil || value.Status == tree.StatusUnavailable {
		t.Fatalf("read %s: %+v, %v", local, value, err)
	}
	return decodeMethodJSON(t, string(value.Encoded))
}

// awaitStreamReaders waits until n callbacks of the named producer are parked on their feed.
func awaitStreamReaders(t *testing.T, producer string, n int) {
	t.Helper()
	waitSubstrate(t, fmt.Sprintf("%d waiting %s callbacks", n, producer), func() bool {
		var stacks bytes.Buffer
		if err := pprof.Lookup("goroutine").WriteTo(&stacks, 2); err != nil {
			t.Fatal(err)
		}
		waiting := 0
		for _, stack := range strings.Split(stacks.String(), "\n\n") {
			lines := strings.SplitN(stack, "\n", 3)
			if len(lines) == 3 && strings.Contains(lines[1], producer) &&
				(strings.Contains(lines[0], "[select") || strings.Contains(lines[0], "[chan receive")) {
				waiting++
			}
		}
		return waiting == n
	})
}

func nextStreamEvent(t *testing.T, name string, events <-chan string) any {
	t.Helper()
	select {
	case event := <-events:
		return decodeMethodJSON(t, event)
	case <-time.After(steppedRefreshWatchdog):
		t.Fatalf("%s delivered no event", name)
		return nil
	}
}

func (f *methodFixture) refresh(t *testing.T, steps ...string) {
	t.Helper()
	for _, step := range steps {
		if err := f.built.RunRefreshStep(context.Background(), step); err != nil {
			t.Fatalf("%s: %v", step, err)
		}
	}
}

// useClock gives the held acquisition a clock whose returned function passes the reuse window of its replies.
func (f *methodFixture) useClock() (pass func()) {
	var elapsed atomic.Int64
	start := time.Now()
	f.built.acquired.PrepareSteppedPass(context.Background(), func() time.Time {
		return start.Add(time.Duration(elapsed.Load()))
	}, func(context.Context, time.Duration) bool { return true })
	return func() { elapsed.Add(int64(time.Hour)) }
}

func (f *methodFixture) setFloat(group, instance, register byte, value float32) {
	f.site.registers[string([]byte{group, instance, register, 0})] = binary.LittleEndian.AppendUint32(nil, math.Float32bits(value))
}

func TestInstanceRootNodeListsEachStreamOnce(t *testing.T) {
	f := newMethodFixture(t, []byte{0x15}, "XCTL0")
	cut, err := f.tree.Capture(context.Background(), tree.CutOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer closeMethodCut(t, cut)
	page, err := cut.List(context.Background(), f.registry.Root(), tree.Page{Size: 100, Filter: tree.Filter{Kind: tree.EntryStream}})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, listed := range page.Entries {
		names = append(names, listed.Local)
		if listed.Schema != semdriver.SchemaRef("ebusreg."+listed.Local) || listed.Namespace != "ebusreg" || listed.Scope != "ebusreg" {
			t.Errorf("stream descriptor = %+v", listed)
		}
	}
	slices.Sort(names)
	want := append(slices.Clone(instanceStreamNames), explorerProgressStream)
	slices.Sort(want)
	if !slices.Equal(names, want) {
		t.Fatalf("the instance root node lists streams %v, want %v", names, want)
	}
}

func TestInstanceZoneChangeStreamsOnlyTheChangedZone(t *testing.T) {
	f := newMethodFixture(t, []byte{0x15}, "XCTL0")
	pass := f.useClock()
	f.admit(t, 0x31, 0x36)
	f.refresh(t, "state", "config")
	subscribers := []<-chan string{
		subscribeStream(t, f.tree, f.registry.Root(), "zone_update", ""),
		subscribeStream(t, f.tree, f.registry.Root(), "zone_update", "{}"),
	}
	awaitStreamReaders(t, "publicationStream", len(subscribers))
	// An extra event of the first change would arrive in place of the second one.
	for _, change := range []struct {
		instance    byte
		id          string
		temperature float64
	}{{2, "zone-3", 21.5}, {4, "zone-5", 19.25}} {
		f.setFloat(3, change.instance, 0x0F, float32(change.temperature))
		pass()
		f.refresh(t, "state")
		zones := readRootAttribute(t, f.tree, f.registry.Root(), "query.zones").([]any)
		at := slices.IndexFunc(zones, func(zone any) bool { return zone.(map[string]any)["id"] == change.id })
		if at < 0 || len(zones) != 9 {
			t.Fatalf("the query view has %d zones, %s at %d", len(zones), change.id, at)
		}
		for number, events := range subscribers {
			zone := nextStreamEvent(t, "zone_update", events).(map[string]any)
			if !reflect.DeepEqual(zone, zones[at]) {
				t.Fatalf("subscriber %d received\n%v, the query view has\n%v", number, zone, zones[at])
			}
			if got := zone["state"].(map[string]any)["zone_room_temperature"]; got != change.temperature {
				t.Fatalf("%s room temperature = %v, want %v", change.id, got, change.temperature)
			}
		}
	}
	for number, events := range subscribers {
		if len(events) != 0 {
			t.Fatalf("subscriber %d received %d more events", number, len(events))
		}
	}
}

// withoutAges drops the ages, which each read computes for its own instant.
func withoutAges(value any) any {
	switch value := value.(type) {
	case map[string]any:
		delete(value, "age_seconds")
		for _, member := range value {
			withoutAges(member)
		}
	case []any:
		for _, member := range value {
			withoutAges(member)
		}
	}
	return value
}

func TestInstanceUpdateStreamsCarryTheQueryViewRecords(t *testing.T) {
	f := newMethodFixture(t, []byte{0x15}, "XCTL0")
	f.setFloat(1, 0, 0x05, 48.5)
	f.site.registers[string([]byte{9, 1, 0x01, 0})] = []byte{1}
	f.site.registers[string([]byte{9, 1, 0x02, 0})] = []byte{0x15}
	f.setFloat(9, 1, 0x0F, 22.25)
	f.admit(t, 0x31, 0x36)
	for _, tc := range []struct {
		stream, attribute, step string
		register                [3]byte // group, instance and address of the changed register
		value                   float32
		has                     func(any) bool
	}{
		{"dhw_update", "query.dhw", "state", [3]byte{1, 0, 0x05}, 51.5, func(value any) bool {
			return value.(map[string]any)["state"].(map[string]any)["dhw_temperature"] == 51.5
		}},
		{"energy_update", "query.energy_totals", "energy", [3]byte{}, 0, func(value any) bool {
			totals := value.(map[string]any)
			return totals["gas"] != nil && totals["electric"] != nil
		}},
		{"boiler_status_update", "query.boiler_status", "boiler_fast", [3]byte{}, 0, func(value any) bool {
			return value.(map[string]any)["state"].(map[string]any)["boiler_state_code"] == 0.0
		}},
		{"radio_devices_update", "query.radio_devices", "radio_devices", [3]byte{9, 1, 0x0F}, 23.75, func(value any) bool {
			devices := value.([]any)
			return len(devices) == 1 && devices[0].(map[string]any)["room_temperature_c"] == 23.75
		}},
	} {
		t.Run(tc.stream, func(t *testing.T) {
			first := subscribeStream(t, f.tree, f.registry.Root(), tc.stream, "")
			second := subscribeStream(t, f.tree, f.registry.Root(), tc.stream, "")
			awaitStreamReaders(t, "publicationStream", 2)
			if tc.value != 0 {
				f.setFloat(tc.register[0], tc.register[1], tc.register[2], tc.value)
			}
			f.refresh(t, tc.step)
			want := withoutAges(readRootAttribute(t, f.tree, f.registry.Root(), tc.attribute))
			for _, events := range []<-chan string{first, second} {
				// One step can publish more than once; its last publication is the retained record.
				got := withoutAges(nextStreamEvent(t, tc.stream, events))
				for !reflect.DeepEqual(got, want) {
					select {
					case event := <-events:
						got = withoutAges(decodeMethodJSON(t, event))
					case <-time.After(2 * time.Second):
						t.Fatalf("last event\n%v, the query view has\n%v", got, want)
					}
				}
				if !tc.has(got) {
					t.Fatalf("the event lacks the published values: %v", got)
				}
			}
		})
	}
}

// broadcastStreamFrames differ from one another in both command bytes, in one of them, or only in the data.
// The last frame passes every filter of the test, so it marks the end of each subscription's events.
func broadcastStreamFrames() []protocol.Frame {
	frame := func(source, primary, secondary byte, data ...byte) protocol.Frame {
		return protocol.Frame{Source: source, Target: protocol.AddressBroadcast, Primary: primary, Secondary: secondary, Data: data}
	}
	return []protocol.Frame{
		substrateEnergyBroadcast(),
		frame(0x10, 0xB5, 0x05, 0x01),
		frame(0x30, 0x07, 0x16, 0x02, 0xAA),
		frame(0x10, 0x07, 0x00, 0x03),
		frame(0x03, 0xB5, 0x16, 0xFF, 0x00),
	}
}

func broadcastStreamEvent(frame protocol.Frame) string {
	data := make([]string, len(frame.Data))
	for i, value := range frame.Data {
		data[i] = fmt.Sprint(value)
	}
	return fmt.Sprintf(`{"source":%d,"target":254,"primary":%d,"secondary":%d,"data":[%s]}`,
		frame.Source, frame.Primary, frame.Secondary, strings.Join(data, ","))
}

func testBroadcastStream(t *testing.T, generic *tree.Tree, root semdriver.NodeRef, send func(protocol.Frame, []byte)) {
	t.Helper()
	filters := []struct {
		arguments string
		frames    []int
	}{
		{"", []int{0, 1, 2, 3, 4}},
		{`{}`, []int{0, 1, 2, 3, 4}},
		{`{"primary":181}`, []int{0, 1, 4}},
		{`{"secondary":22}`, []int{0, 2, 4}},
		{`{"primary":181,"secondary":22}`, []int{0, 4}},
	}
	var subscribers []<-chan string
	for _, filter := range filters {
		subscribers = append(subscribers, subscribeStream(t, generic, root, "broadcast", filter.arguments))
	}
	awaitStreamReaders(t, "streamBroadcasts", len(filters))
	frames := broadcastStreamFrames()
	addressed := frames[0]
	addressed.Target = 0x08
	send(addressed, []byte{1, 2})
	for _, frame := range frames {
		send(frame, nil)
	}
	for number, filter := range filters {
		for _, at := range filter.frames {
			select {
			case got := <-subscribers[number]:
				if want := broadcastStreamEvent(frames[at]); got != want {
					t.Fatalf("filter %q received %s, want %s", filter.arguments, got, want)
				}
			case <-time.After(steppedRefreshWatchdog):
				t.Fatalf("filter %q did not receive frame %d", filter.arguments, at)
			}
		}
		if len(subscribers[number]) != 0 {
			t.Fatalf("filter %q received %d more events", filter.arguments, len(subscribers[number]))
		}
	}
}

func TestOwnedBusStreamsBroadcastsAndTheirEnergyUpdate(t *testing.T) {
	built, _ := constructSubstrateFixture(t, NewFactory(), "broadcast", passiveFixtureTransport, `{"broadcast_listen":true}`)
	built.listenWarmup = testListenWarmup
	active, activePeer := net.Pipe()
	passive, passivePeer := net.Pipe()
	for _, conn := range []net.Conn{active, activePeer, passive, passivePeer} {
		t.Cleanup(func() { _ = conn.Close() })
	}
	var dials atomic.Int32
	built.cfg.TransportConfig.Dial = func(context.Context, string, string, time.Duration) (net.Conn, error) {
		switch dials.Add(1) {
		case 1:
			return active, nil
		case 2:
			return passive, nil
		}
		return nil, errors.New("unexpected extra passive connection")
	}
	sink := &broadcastEnergySink{broadcasts: make(chan router.BroadcastEvent, 8), energy: make(chan *output.EnergyTotals, 8)}
	if err := built.factory.AttachHostSink(built.key, sink); err != nil {
		t.Fatal(err)
	}
	generic, root := startOnTree(t, built)
	waitSubstrate(t, "passive stream ready", func() bool { return built.substrate.PassiveState() == "warming_up" })
	built.substrate.Router.SetPlanes([]router.Plane{broadcastTestPlane()})
	view := built.acquired.RetainedView()
	view.(interface{ SetEnergyClock(func() time.Time) }).SetEnergyClock(func() time.Time {
		return time.Date(2026, 2, 26, 12, 0, 0, 0, time.UTC)
	})
	energy := subscribeStream(t, generic, root, "energy_update", "")
	awaitStreamReaders(t, "publicationStream", 1)

	testBroadcastStream(t, generic, root, func(frame protocol.Frame, response []byte) {
		if err := passivePeer.SetWriteDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := passivePeer.Write(broadcastTestWire(frame, response)); err != nil {
			t.Fatalf("write passive frame: %v", err)
		}
	})

	// The host sink receives the same update that the stream carries.
	select {
	case totals := <-sink.energy:
		assertBroadcastEnergy(t, totals)
	case <-time.After(steppedRefreshWatchdog):
		t.Fatal("the host sink did not receive the energy update")
	}
	got := withoutAges(nextStreamEvent(t, "energy_update", energy))
	if want := withoutAges(readRootAttribute(t, generic, root, "query.energy_totals")); !reflect.DeepEqual(got, want) {
		t.Fatalf("energy_update carries\n%v, the query view has\n%v", got, want)
	}
	if today := got.(map[string]any)["gas"].(map[string]any)["climate"].(map[string]any)["today"]; today != 12.5 {
		t.Fatalf("gas heating energy today = %v, want 12.5", today)
	}
}

func TestSuppliedPassiveTransportStreamsBroadcasts(t *testing.T) {
	stream := newPassiveFixtureStream()
	f := constructPassiveFixture(t, passiveStateOptions, passiveFixtureTransport, stream)
	f.built.HoldPolling()
	f.built.listenWarmup = testListenWarmup
	generic, root := startOnTree(t, f.built)
	if f.built.passive == nil {
		t.Fatal("the supplied passive transport has no passive lane")
	}
	testBroadcastStream(t, generic, root, func(frame protocol.Frame, response []byte) { stream.exchange(t, frame, response) })
	if f.dials.Load() != 0 {
		t.Fatal("the instance dialed beside the supplied passive transport")
	}
}

// streamCallbacks keeps the callbacks that an instance registers, for direct calls.
type streamCallbacks struct {
	semdriver.NativeRegistry
	callbacks map[string]semdriver.NativeStream
}

func (*streamCallbacks) Root() semdriver.NodeRef { return semdriver.NodeRef{} }

func (r *streamCallbacks) Stream(_ semdriver.NodeRef, spec semdriver.MethodSpec, produce semdriver.NativeStream) error {
	r.callbacks[string(spec.Local)] = produce
	return nil
}

func registerStreamCallbacks(t *testing.T, runCtx context.Context, built *instance) map[string]semdriver.NativeStream {
	t.Helper()
	registered := &streamCallbacks{callbacks: map[string]semdriver.NativeStream{}}
	if err := registerInstanceStreams(runCtx, registered, built, built.acquired); err != nil {
		t.Fatal(err)
	}
	if len(registered.callbacks) != len(instanceStreamNames) {
		t.Fatalf("registered %d streams, want %d", len(registered.callbacks), len(instanceStreamNames))
	}
	return registered.callbacks
}

func TestInstanceStreamsRefuseInvalidArguments(t *testing.T) {
	f := newMethodFixture(t, []byte{0x15}, "XCTL0")
	callbacks := registerStreamCallbacks(t, context.Background(), f.built)
	for _, name := range instanceStreamNames {
		arguments := []string{`{"id":"zone-1"}`, `[]`, `{`}
		if name == "broadcast" {
			arguments = append(arguments, `{"primary":256}`, `{"primary":-1}`, `{"secondary":256}`, `{"secondary":-1}`, `{"primary":"b5"}`)
		}
		for _, input := range arguments {
			ctx, cancel := context.WithTimeout(context.Background(), steppedRefreshWatchdog)
			err := callbacks[name](ctx, []byte(input), func([]byte) { t.Errorf("%s emitted an event for %s", name, input) })
			if err == nil || ctx.Err() != nil {
				t.Errorf("%s accepted %s: %v", name, input, err)
			}
			cancel()
		}
	}
}

func TestInstanceStreamsEndWithTheRun(t *testing.T) {
	f := newMethodFixture(t, []byte{0x15}, "XCTL0")
	runCtx, stop := context.WithCancel(context.Background())
	defer stop()
	ended := make(chan error, len(instanceStreamNames))
	for _, produce := range registerStreamCallbacks(t, runCtx, f.built) {
		go func() { ended <- produce(context.Background(), nil, func([]byte) {}) }()
	}
	awaitStreamReaders(t, "publicationStream", len(instanceStreamNames)-1)
	awaitStreamReaders(t, "streamBroadcasts", 1)
	if len(ended) != 0 {
		t.Fatalf("a stream ended while the instance runs: %v", <-ended)
	}
	stop()
	for range instanceStreamNames {
		select {
		case err := <-ended:
			if err != nil {
				t.Errorf("a stream ended with %v", err)
			}
		case <-time.After(steppedRefreshWatchdog):
			t.Fatal("a stream outlived the run of its instance")
		}
	}
}

func TestInstanceStopEndsItsStreamCallbacks(t *testing.T) {
	f := newMethodFixture(t, []byte{0x15}, "XCTL0")
	for _, name := range instanceStreamNames {
		subscribeStream(t, f.tree, f.registry.Root(), name, "")
	}
	awaitStreamReaders(t, "publicationStream", len(instanceStreamNames)-1)
	awaitStreamReaders(t, "streamBroadcasts", 1)
	if report := f.built.Stop(context.Background()); !report.Confirmed || report.Err != nil {
		t.Fatalf("Stop = %+v", report)
	}
	awaitStreamReaders(t, "publicationStream", 0)
	awaitStreamReaders(t, "streamBroadcasts", 0)
}

func TestInstanceStreamThatDoesNotReadNeverDelaysAcquisition(t *testing.T) {
	f := newMethodFixture(t, []byte{0x15}, "XCTL0")
	pass := f.useClock()
	f.admit(t, 0x31, 0x36)
	f.refresh(t, "state", "config")
	runCtx, stop := context.WithCancel(context.Background())
	stuck, release, ended := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	produce := registerStreamCallbacks(t, runCtx, f.built)["zone_update"]
	var taken atomic.Int32
	go func() {
		ended <- produce(context.Background(), nil, func([]byte) {
			if taken.Add(1) == 1 {
				close(stuck)
			}
			<-release
		})
	}()
	t.Cleanup(func() {
		stop()
		close(release)
		if err := <-ended; err != nil {
			t.Errorf("the stream ended with %v", err)
		}
	})
	reading := subscribeStream(t, f.tree, f.registry.Root(), "zone_update", "")
	awaitStreamReaders(t, "publicationStream", 2)
	zones := func() []any { return readRootAttribute(t, f.tree, f.registry.Root(), "query.zones").([]any) }
	before, published := zones(), 0
	for round := range 6 {
		for zone := range before {
			f.setFloat(3, byte(zone), 0x0F, float32(20+round))
		}
		pass()
		done := make(chan error, 1)
		go func() { done <- f.built.RunRefreshStep(context.Background(), "state") }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(steppedRefreshWatchdog):
			t.Fatal("a subscriber that does not read delayed the refresh step")
		}
		after := zones()
		for zone := range after {
			if reflect.DeepEqual(before[zone], after[zone]) {
				continue
			}
			published++
			if got := nextStreamEvent(t, "zone_update", reading); !reflect.DeepEqual(got, after[zone]) {
				t.Fatalf("round %d: the reading subscriber received\n%v, want\n%v", round, got, after[zone])
			}
		}
		before = after
	}
	// The stuck subscriber holds one event and a buffer of 16; the rest was published past it.
	if published < 2*17 {
		t.Fatalf("only %d updates were published", published)
	}
	awaitMethodStep(t, "the first event of the stuck subscriber", stuck)
	if taken.Load() != 1 {
		t.Fatalf("the stuck subscriber took %d events", taken.Load())
	}
}

func TestInstanceStartsOnAHostWithoutTheStreamingPort(t *testing.T) {
	factory := NewFactoryWithTransport(newMethodFixture(t, []byte{0x15}, "XCTL0").built.factory.open)
	built := constructRetainedCalls(t, factory, "no-streams", 0x31)
	awaitFactoryAdmission(t, built)
	session := newIndexedSession(built.key)
	if _, streaming := session.registry.(semdriver.StreamingNativeRegistry); streaming {
		t.Fatal("the fixture registry has the streaming port")
	}
	startSteppedPassFixture(t, built, session)
	registered := session.registry.(*indexedRegistry)
	if len(registered.members) == 0 || len(registered.view.Records) == 0 || len(registered.rootMethods) != len(instanceMethodNames)+len(standardMethodNames)+len(explorerMethodNames) {
		t.Fatalf("registered %d attributes, %d view records and %d methods",
			len(registered.members), len(registered.view.Records), len(registered.rootMethods))
	}
	for key, read := range registered.members {
		if key.Local != "query.zones" {
			continue
		}
		value, err := read(context.Background())
		if err != nil || !json.Valid(value) {
			t.Fatalf("query.zones = %s, %v", value, err)
		}
		return
	}
	t.Fatal("the instance registered no query.zones attribute")
}
