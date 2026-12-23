package driver

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

const explorerTestKey = "explorer"

// explorerRecording holds synthetic replies of a controller (15) and a boiler (08), and what the scan code
// of the gateway made of them: each scan's state and each single read, with the requests it sent.
type explorerRecording struct {
	Replies map[string]string `json:"replies"`
	Scans   []struct {
		Name    string          `json:"name"`
		Request json.RawMessage `json:"request"`
		State   map[string]any  `json:"state"`
		Frames  []string        `json:"frames"`
	} `json:"scans"`
	Reads []struct {
		Method    string          `json:"method"`
		Arguments json.RawMessage `json:"arguments"`
		Result    map[string]any  `json:"result"`
		Frames    []string        `json:"frames"`
	} `json:"reads"`
}

func loadExplorerRecording(t *testing.T) explorerRecording {
	t.Helper()
	data, err := os.ReadFile("testdata/explorer_scan_recorded.json")
	if err != nil {
		t.Fatal(err)
	}
	var recorded explorerRecording
	if err := json.Unmarshal(data, &recorded); err != nil {
		t.Fatal(err)
	}
	if len(recorded.Scans) == 0 || len(recorded.Reads) == 0 {
		t.Fatal("the recording is empty")
	}
	return recorded
}

// explorerGate holds the reply to one request until the test releases it.
type explorerGate struct {
	mu               sync.Mutex
	skip             int
	request          string
	reached, release chan struct{}
}

// hold arms the gate for the request after skip earlier ones of the same bytes. An empty request matches all.
func (g *explorerGate) hold(request string, skip int) (reached <-chan struct{}, release func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.request, g.skip, g.reached, g.release = request, skip, make(chan struct{}), make(chan struct{})
	open := g.release
	return g.reached, sync.OnceFunc(func() { close(open) })
}

func (g *explorerGate) pass(request string) {
	g.mu.Lock()
	reached, release := g.reached, g.release
	if reached == nil || (g.request != "" && g.request != request) {
		g.mu.Unlock()
		return
	}
	if g.skip > 0 {
		g.skip--
		g.mu.Unlock()
		return
	}
	g.reached = nil
	g.mu.Unlock()
	close(reached)
	<-release
}

type explorerFixture struct {
	*methodFixture
	factory *Factory
	gate    *explorerGate
}

// newExplorerFixture starts an instance on a real tree. Its bus answers with the recorded replies and
// does not answer any other request.
func newExplorerFixture(t *testing.T, replies map[string]string) *explorerFixture {
	t.Helper()
	gate := &explorerGate{}
	factory := retainedCallsFactory(t, func(frame protocol.Frame) []byte {
		request := fmt.Sprintf("%02x %02x %x", frame.Target, frame.Secondary, frame.Data)
		text, known := replies[request]
		gate.pass(request)
		if !known {
			return nil
		}
		reply, err := hex.DecodeString(text)
		if err != nil {
			t.Error(err)
		}
		return reply
	})
	f := &explorerFixture{methodFixture: &methodFixture{tree: newOwnedCaptureTree(t)}, factory: factory, gate: gate}
	if err := f.tree.Registry.Reserve(semdriver.Namespace{Owner: Kind, Key: "ebusreg"}, []semdriver.InstanceKey{explorerTestKey}); err != nil {
		t.Fatal(err)
	}
	f.built = constructRetainedCalls(t, factory, explorerTestKey, 0x31)
	awaitFactoryAdmission(t, f.built)
	bound, err := f.tree.Registry.Bind("ebusreg", f.built.key, 1)
	if err != nil {
		t.Fatal(err)
	}
	f.registry = &methodRegistry{InstanceRegistry: bound, methods: map[string]semdriver.NativeMethod{}}
	if err := f.built.Start(context.Background(), lentBusTreeSession{registry: f.registry}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.built.Stop(context.Background()) })
	return f
}

func newAdmittedExplorerFixture(t *testing.T, replies map[string]string) *explorerFixture {
	t.Helper()
	f := newExplorerFixture(t, replies)
	admitFactoryInstance(t, f.built, 0x31, 0x36)
	retainedCallsFrames(f.built)
	return f
}

func (f *explorerFixture) object(t *testing.T, method, arguments string) map[string]any {
	t.Helper()
	object, ok := f.call(t, method, arguments).(map[string]any)
	if !ok {
		t.Fatalf("%s %s returned no object", method, arguments)
	}
	return object
}

func (f *explorerFixture) start(t *testing.T, arguments string) {
	t.Helper()
	if got := f.object(t, "explorer_scan_start", arguments); !reflect.DeepEqual(got, map[string]any{"status": "started"}) {
		t.Fatalf("explorer_scan_start %s = %v", arguments, got)
	}
}

// finished returns the status of the scan once it has ended.
func (f *explorerFixture) finished(t *testing.T) map[string]any {
	t.Helper()
	var state map[string]any
	waitSubstrate(t, "the end of the scan", func() bool {
		state = f.object(t, "explorer_scan_status", "{}")
		return explorerEnded(state["phase"])
	})
	return state
}

func explorerEnded(phase any) bool {
	return phase == explorerScanDone || phase == explorerScanCancelled || phase == explorerScanError
}

// withoutScanTimes checks the two times of an ended scan and drops them.
func withoutScanTimes(t *testing.T, state map[string]any) map[string]any {
	t.Helper()
	for _, name := range []string{"started_utc", "finished_utc"} {
		text, _ := state[name].(string)
		if _, err := time.Parse(time.RFC3339, text); err != nil {
			t.Errorf("%s = %v: %v", name, state[name], err)
		}
		delete(state, name)
	}
	return state
}

func explorerList(state map[string]any, name string) []any {
	list, _ := state[name].([]any)
	return list
}

func TestExplorerScansGiveTheResultsAndRequestsOfTheGatewayScan(t *testing.T) {
	recorded := loadExplorerRecording(t)
	for _, scan := range recorded.Scans {
		t.Run(scan.Name, func(t *testing.T) {
			f := newAdmittedExplorerFixture(t, recorded.Replies)
			f.start(t, string(scan.Request))
			got := withoutScanTimes(t, f.finished(t))
			delete(scan.State, "started_utc")
			if !reflect.DeepEqual(got, scan.State) {
				for name := range scan.State {
					if !reflect.DeepEqual(got[name], scan.State[name]) {
						t.Errorf("%s =\n%v, the gateway scan has\n%v", name, got[name], scan.State[name])
					}
				}
				t.Fatalf("the scan state differs: %d members, want %d", len(got), len(scan.State))
			}
			if frames := retainedCallsFrames(f.built); !slices.Equal(frames, scan.Frames) {
				t.Errorf("sent %v, the gateway scan sends %v", frames, scan.Frames)
			}
			var paged []any
			for {
				page := f.object(t, "explorer_scan_results", fmt.Sprintf(`{"offset":%d,"limit":7}`, len(paged)))
				if page["count"] == 0.0 {
					break
				}
				paged = append(paged, explorerList(page, "results")...)
			}
			if !reflect.DeepEqual(paged, explorerList(scan.State, "results")) {
				t.Errorf("the pages hold %v", paged)
			}
		})
	}
}

func TestExplorerScanTakesItsFirstGroupAndRequestedSource(t *testing.T) {
	recorded := loadExplorerRecording(t)
	f := newAdmittedExplorerFixture(t, recorded.Replies)
	f.start(t, `{"target":21,"source":49,"group_min":6,"group_max":6,"instance_max":1,"register_max":1}`)
	state := f.finished(t)
	groups := explorerList(state, "groups")
	if state["phase"] != explorerScanDone || state["source"] != 49.0 || len(groups) != 1 || groups[0].(map[string]any)["group"] != 6.0 {
		t.Fatalf("state = %v", state)
	}
	frames := retainedCallsFrames(f.built)
	want := []string{"31>15 b524:020006000000", "31>15 b524:020006000000", "31>15 b524:020006010000"}
	if len(frames) < len(want) || !slices.Equal(frames[:len(want)], want) {
		t.Fatalf("frames = %v", frames)
	}
}

func TestExplorerScanRunsOnAnAdmittedSourceZero(t *testing.T) {
	recorded := loadExplorerRecording(t)
	f := newExplorerFixture(t, recorded.Replies)
	admitFactoryInstance(t, f.built, 0x00, 0x05)
	retainedCallsFrames(f.built)
	f.start(t, `{"kind":"b509","target":8,"b509_addr_max":1}`)
	state := f.finished(t)
	if state["phase"] != explorerScanDone || state["source"] != 0.0 || len(explorerList(state, "results")) != 2 {
		t.Fatalf("state = %v", state)
	}
	if frames, want := retainedCallsFrames(f.built), []string{"00>08 b509:0d0000", "00>08 b509:0d0001"}; !slices.Equal(frames, want) {
		t.Fatalf("frames = %v, want %v", frames, want)
	}
}

// explorerInterruption is a scan held at one request: what it has read before and what it sent.
type explorerInterruption struct {
	name, arguments, request string
	skip, groups, results    int
	frames                   int
}

var explorerInterruptions = []explorerInterruption{
	{"register read", `{"kind":"b509","target":8,"b509_addr_max":5}`, "08 09 0d0002", 0, 0, 2, 3},
	{"first attempt of a silent register", `{"kind":"b509","target":8,"b509_addr_max":5}`, "08 09 0d0004", 0, 0, 4, 5},
	{"group discovery", `{"target":21,"group_max":6,"instance_max":2,"register_max":3}`, "15 24 020002000000", 0, 2, 0, 3},
	{"instance discovery", `{"target":21,"group_max":1,"instance_max":2,"register_max":3}`, "15 24 020001010000", 0, 2, 0, 4},
	{"register scan", `{"target":21,"group_max":6,"instance_max":2,"register_max":3}`, "15 24 020000000200", 0, 7, 2, 22},
}

// hold starts the scan of the case and returns once its held request is on the wire.
func (f *explorerFixture) hold(t *testing.T, tc explorerInterruption) (release func()) {
	t.Helper()
	reached, release := f.gate.hold(tc.request, tc.skip)
	t.Cleanup(release)
	f.start(t, tc.arguments)
	awaitMethodStep(t, "the held request", reached)
	return release
}

func (tc explorerInterruption) check(t *testing.T, f *explorerFixture, state map[string]any, phase string) {
	t.Helper()
	groups, results := explorerList(state, "groups"), explorerList(state, "results")
	if state["phase"] != phase || len(groups) != tc.groups || len(results) != tc.results {
		t.Errorf("phase %v with %d groups and %d results, want %s with %d and %d",
			state["phase"], len(groups), len(results), phase, tc.groups, tc.results)
	}
	// Three attempts with their backoff fit here, so a scan that went on would have sent more.
	time.Sleep(3 * explorerRetryBackoff)
	if frames := retainedCallsFrames(f.built); len(frames) != tc.frames {
		t.Errorf("sent %d requests %v, want %d", len(frames), frames, tc.frames)
	}
}

func TestExplorerCancelledScanSendsNothingMoreAndKeepsItsResults(t *testing.T) {
	recorded := loadExplorerRecording(t)
	for _, tc := range explorerInterruptions {
		t.Run(tc.name, func(t *testing.T) {
			f := newAdmittedExplorerFixture(t, recorded.Replies)
			release := f.hold(t, tc)
			if got := f.object(t, "explorer_scan_cancel", "{}"); got["status"] != "cancelled" {
				t.Fatalf("cancel = %v", got)
			}
			release()
			state := f.finished(t)
			tc.check(t, f, state, explorerScanCancelled)
			if state["error"] != nil {
				t.Errorf("a cancelled scan has the error %v", state["error"])
			}
			if got := f.object(t, "explorer_scan_cancel", "{}"); got["status"] != "no_active_scan" {
				t.Errorf("a second cancel = %v", got)
			}
		})
	}
}

func TestExplorerScanOfAStoppedInstanceIsCancelled(t *testing.T) {
	recorded := loadExplorerRecording(t)
	for _, tc := range explorerInterruptions {
		t.Run(tc.name, func(t *testing.T) {
			f := newAdmittedExplorerFixture(t, recorded.Replies)
			release := f.hold(t, tc)
			stopping := f.built.stopSignal()
			reports := make(chan semdriver.CloseReport, 1)
			go func() { reports <- f.built.Stop(context.Background()) }()
			awaitMethodStep(t, "the instance to begin stopping", stopping)
			release()
			if report := <-reports; !report.Confirmed || report.Err != nil {
				t.Fatalf("Stop = %+v", report)
			}
			// No waiting: the stop's drain includes the end of the scan.
			tc.check(t, f, f.object(t, "explorer_scan_status", "{}"), explorerScanCancelled)
			refused := f.object(t, "explorer_scan_start", tc.arguments)
			if code := explorerCode(refused); code != explorerCodeSource {
				t.Errorf("a start after Stop = %v", refused)
			}
		})
	}
}

func explorerCode(reply map[string]any) string {
	failure, _ := reply["error"].(map[string]any)
	code, _ := failure["code"].(string)
	return code
}

func TestExplorerScanEndsWithAnErrorWhenTheAdmissionIsWithdrawn(t *testing.T) {
	recorded := loadExplorerRecording(t)
	for _, tc := range explorerInterruptions {
		t.Run(tc.name, func(t *testing.T) {
			f := newAdmittedExplorerFixture(t, recorded.Replies)
			release := f.hold(t, tc)
			if err := f.factory.Withdraw(f.built.key); err != nil {
				t.Fatal(err)
			}
			release()
			state := f.finished(t)
			tc.check(t, f, state, explorerScanError)
			if state["error"] != ErrExplorerSourceUnavailable.Error() {
				t.Errorf("error = %v", state["error"])
			}
		})
	}
}

func TestExplorerRunningScanRefusesASecondOne(t *testing.T) {
	recorded := loadExplorerRecording(t)
	f := newAdmittedExplorerFixture(t, recorded.Replies)
	release := f.hold(t, explorerInterruptions[0])
	for _, arguments := range []string{`{"target":21}`, `{"kind":"b509","target":8}`} {
		if got := f.object(t, "explorer_scan_start", arguments); explorerCode(got) != explorerCodeRunning {
			t.Errorf("a second scan %s = %v", arguments, got)
		}
	}
	if got := f.object(t, "explorer_scan_status", "{}"); got["phase"] != explorerScanRegisters || got["total_reads"] != 6.0 {
		t.Errorf("running status = %v", got)
	}
	release()
	if state := f.finished(t); state["phase"] != explorerScanDone || len(explorerList(state, "results")) != 6 {
		t.Fatalf("state = %v", state)
	}
	// The next scan replaces the results.
	f.start(t, `{"kind":"b509","target":8,"b509_addr_min":1,"b509_addr_max":1}`)
	if state := f.finished(t); len(explorerList(state, "results")) != 1 {
		t.Fatalf("state = %v", state)
	}
}

// explorerReplay rebuilds a scan from the events of one subscriber, up to the end of the scan.
type explorerReplay struct {
	groups, results []any
	kinds           []string
	completed       []float64
}

func (r *explorerReplay) read(t *testing.T, events <-chan string) map[string]any {
	t.Helper()
	for {
		event := nextStreamEvent(t, explorerProgressStream, events).(map[string]any)
		kind, _ := event["event"].(string)
		r.kinds = append(r.kinds, kind)
		switch kind {
		case explorerEventStep:
			if event["groups"] != nil || event["results"] != nil {
				t.Fatalf("a step carries lists: %v", event)
			}
			if group := event["group_result"]; group != nil {
				r.groups = append(r.groups, group)
			}
			if result := event["register_result"]; result != nil {
				r.results = append(r.results, result)
			}
			r.completed = append(r.completed, event["completed_reads"].(float64))
		case explorerEventState, explorerEventStart:
			r.groups, r.results = explorerList(event, "groups"), explorerList(event, "results")
		}
		if explorerEnded(event["phase"]) {
			return event
		}
	}
}

func (r *explorerReplay) check(t *testing.T, end, state map[string]any) {
	t.Helper()
	if !reflect.DeepEqual(r.groups, explorerList(state, "groups")) || !reflect.DeepEqual(r.results, explorerList(state, "results")) {
		t.Errorf("the events give %d groups and %d results, the status has other ones", len(r.groups), len(r.results))
	}
	delete(end, "event")
	if !reflect.DeepEqual(end, state) {
		t.Errorf("the last event is\n%v, the status is\n%v", end, state)
	}
}

func TestExplorerProgressStreamReportsStartStepsAndEndAlsoToALateSubscriber(t *testing.T) {
	recorded := loadExplorerRecording(t)
	f := newAdmittedExplorerFixture(t, recorded.Replies)
	subscribe := func() <-chan string {
		return subscribeStream(t, f.tree, f.registry.Root(), explorerProgressStream, "")
	}
	early := subscribe()
	idle := nextStreamEvent(t, explorerProgressStream, early).(map[string]any)
	if idle["event"] != explorerEventState || idle["phase"] != explorerScanIdle {
		t.Fatalf("first event = %v", idle)
	}
	// Held at the third register read of the recorded local scan.
	reached, release := f.gate.hold("15 24 020000000200", 0)
	t.Cleanup(release)
	f.start(t, string(recorded.Scans[0].Request))
	awaitMethodStep(t, "the held request", reached)
	late := subscribe()
	joined := nextStreamEvent(t, explorerProgressStream, late).(map[string]any)
	if joined["event"] != explorerEventState || joined["phase"] != explorerScanRegisters ||
		len(explorerList(joined, "groups")) != 7 || len(explorerList(joined, "results")) != 2 {
		t.Fatalf("the late subscriber joined with %v", joined)
	}
	release()
	state := f.finished(t)

	var first explorerReplay
	first.check(t, first.read(t, early), state)
	// 7 groups, instance discovery, 6 instance probes, register scan and 16 registers.
	const steps = 7 + 1 + 6 + 1 + 16
	want := []string{explorerEventStart}
	for range steps {
		want = append(want, explorerEventStep)
	}
	if want = append(want, explorerEventEnd); !slices.Equal(first.kinds, want) {
		t.Errorf("event kinds = %v", first.kinds)
	}
	counted := []float64{0, 0, 0, 0, 0, 0, 0, 0, 1, 2, 3, 4, 5, 6, 0}
	for read := 1; read <= 16; read++ {
		counted = append(counted, float64(read))
	}
	if !slices.Equal(first.completed, counted) {
		t.Errorf("completed reads of the steps = %v, want %v", first.completed, counted)
	}

	second := explorerReplay{groups: explorerList(joined, "groups"), results: explorerList(joined, "results")}
	second.check(t, second.read(t, late), state)
	if len(second.kinds) != 14+1 {
		t.Errorf("the late subscriber received %v", second.kinds)
	}

	done := nextStreamEvent(t, explorerProgressStream, subscribe()).(map[string]any)
	if done["event"] != explorerEventState || done["phase"] != explorerScanDone {
		t.Fatalf("a subscriber after the end received %v", done)
	}
	// The stream stays open for the next scan.
	f.start(t, `{"kind":"b509","target":8,"b509_addr_max":1}`)
	var next explorerReplay
	next.check(t, next.read(t, early), f.finished(t))
	if want := []string{explorerEventStart, explorerEventStep, explorerEventStep, explorerEventEnd}; !slices.Equal(next.kinds, want) {
		t.Errorf("the next scan gave %v", next.kinds)
	}
}

func TestExplorerProgressStreamReportsTheEndWhenTheInstanceStops(t *testing.T) {
	recorded := loadExplorerRecording(t)
	f := newAdmittedExplorerFixture(t, recorded.Replies)
	events := subscribeStream(t, f.tree, f.registry.Root(), explorerProgressStream, "{}")
	nextStreamEvent(t, explorerProgressStream, events)
	release := f.hold(t, explorerInterruptions[0])
	stopping := f.built.stopSignal()
	reports := make(chan semdriver.CloseReport, 1)
	go func() { reports <- f.built.Stop(context.Background()) }()
	awaitMethodStep(t, "the instance to begin stopping", stopping)
	release()
	<-reports
	var replay explorerReplay
	replay.check(t, replay.read(t, events), f.object(t, "explorer_scan_status", "{}"))
	if last := replay.kinds[len(replay.kinds)-1]; last != explorerEventEnd || len(replay.results) != 2 {
		t.Errorf("events = %v with %d results", replay.kinds, len(replay.results))
	}
	awaitStreamReaders(t, "(*explorerScans).stream", 0)
}
