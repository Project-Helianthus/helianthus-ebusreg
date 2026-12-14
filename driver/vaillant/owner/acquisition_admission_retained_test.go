package owner

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

// A Commit that was entered and failed with an error the owner cannot judge may have landed whether the
// admission is still live or not: the candidate stays known, no Celsius value is exposed, and the
// withdrawal is confirmed only once the hub no longer holds the fact. A refusal keeps the candidate for
// an explicit retry. A failure before the Commit leaves nothing uncertain.
func TestAcquisitionAmbiguousCommitWhileLiveKeepsTheCandidateForCleanup(t *testing.T) {
	first := recordingThermalHandle{source: "source:synthetic-boiler", epoch: "epoch:first", generation: "1"}
	setup := func(t *testing.T) (*replaceThermalFixture, *stageThermalHub, context.Context) {
		f := newReplaceThermalFixture(t)
		staged := &stageThermalHub{replaceThermalHub: f.hub, entered: make(chan struct{}, 1), release: make(chan struct{})}
		if err := f.acquired.AdmitChecked(0x31, 0x36, true); err != nil {
			t.Fatal(err)
		}
		if err := f.acquired.BindBoilerThermal(0x31, 0x36, staged, first, replaceThermalQualification(t, first, "binding:first", 0x31)); err != nil {
			t.Fatal(err)
		}
		return f, staged, f.acquired.BoilerThermalAdmission()
	}
	hubFacts := func(f *replaceThermalFixture) int {
		snapshot, _ := f.hub.Snapshot("asset:synthetic-boiler")
		n := 0
		for _, envelope := range snapshot.Facts {
			n += len(envelope.Candidates)
		}
		return n
	}
	t.Run("commit", func(t *testing.T) {
		f, staged, generation := setup(t)
		staged.commitErr = errors.New("ambiguous commit")
		f.readback(800)
		if generation.Err() != nil {
			t.Fatal("the admission ended; the refresh must finish while it is live")
		}
		if staged.commits != 1 || hubFacts(f) != 1 {
			t.Fatalf("host committed %d upserts and holds %d facts, want the landed candidate", staged.commits, hubFacts(f))
		}
		if status := f.state.BoilerStatus(); status != nil && status.State.FlowTemperatureC != nil {
			t.Fatalf("a Celsius value %g is presented after a commit error", *status.State.FlowTemperatureC)
		}
		if f.poller.boilerThermal.published == nil {
			t.Fatal("the landed candidate is unknown to the cleanup")
		}
		// A refused withdrawal confirms nothing and keeps the candidate.
		staged.commitErr = nil
		f.hub.refuse = true
		if applied, err := f.acquired.WithdrawBoundBoilerThermal(generation); !applied || err == nil {
			t.Fatalf("a refused withdrawal = %v, %v; want applied with the refusal", applied, err)
		}
		if hubFacts(f) != 1 || f.poller.boilerThermal.published == nil {
			t.Fatal("a refused withdrawal forgot the landed candidate")
		}
		// The explicit retry withdraws it and only then confirms.
		f.hub.refuse = false
		if applied, err := f.acquired.WithdrawBoundBoilerThermal(generation); !applied || err != nil {
			t.Fatalf("the retry = %v, %v", applied, err)
		}
		f.assertFlow("", "", 0)
		if f.acquired.boundThermal.Load() != nil || f.poller.boilerThermal.published != nil {
			t.Fatal("the withdrawn binding is still known")
		}
	})
	t.Run("fence", func(t *testing.T) {
		f, staged, generation := setup(t)
		staged.commitErr = errors.New("ambiguous commit")
		f.readback(800)
		if got := f.acquired.SuspendForFence(); got != generation {
			t.Fatalf("the fence canceled %v, want the generation of the binding", got)
		}
		staged.commitErr = nil
		if applied, err := f.acquired.WithdrawBoundBoilerThermal(generation); !applied || err != nil {
			t.Fatalf("cleanup of the fenced generation = %v, %v", applied, err)
		}
		f.assertFlow("", "", 0)
	})
	for _, stage := range []string{"begin", "apply"} {
		t.Run("before commit/"+stage, func(t *testing.T) {
			f, staged, _ := setup(t)
			if stage == "begin" {
				f.hub.refuse = true
			} else {
				staged.applyErr = errors.New("hub rejected the batch")
			}
			f.readback(800)
			if f.poller.boilerThermal.published != nil || hubFacts(f) != 0 {
				t.Fatalf("a failure before the Commit left a candidate known (%v) or landed (%d)", f.poller.boilerThermal.published != nil, hubFacts(f))
			}
		})
	}
}

// boilerEventRecorder collects the boiler status updates a publication emits.
type boilerEventRecorder struct {
	mu      sync.Mutex
	updates []*output.BoilerStatus
}

func (r *boilerEventRecorder) PublishZoneUpdate(output.Zone)                  {}
func (r *boilerEventRecorder) PublishDHWUpdate(*output.DhwStatus)             {}
func (r *boilerEventRecorder) PublishEnergyUpdate(*output.EnergyTotals)       {}
func (r *boilerEventRecorder) PublishRadioDevicesUpdate([]output.RadioDevice) {}
func (r *boilerEventRecorder) PublishBoilerStatusUpdate(s *output.BoilerStatus) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.updates = append(r.updates, s)
}

func (r *boilerEventRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.updates)
}

func (r *boilerEventRecorder) last() *output.BoilerStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.updates) == 0 {
		return nil
	}
	return r.updates[len(r.updates)-1]
}

func retainedFlowPath(t *testing.T, state *retainedSemanticState) bool {
	t.Helper()
	snapshot, err := state.SemanticRegistryState()
	if err != nil {
		t.Fatal(err)
	}
	for _, leaf := range snapshot.Leaves {
		if leaf.Path == "/boiler/State/FlowTemperatureC" {
			return true
		}
	}
	return false
}

// The retained flow value belongs to the admission that published it: the instant that exact generation
// is canceled, before any cleanup runs, the public retained read and the inventory stop presenting it,
// while the other boiler fields stay. The mask does not hide the real removal: the cleanup still emits
// the removal notification and the hub withdrawal. A fresh admission's own flow is visible at once.
func TestAcquisitionRetainedFlowEndsWithItsAdmissionBeforeCleanup(t *testing.T) {
	first := recordingThermalHandle{source: "source:synthetic-boiler", epoch: "epoch:first", generation: "1"}
	f := newReplaceThermalFixture(t)
	events := &boilerEventRecorder{}
	f.poller.publication.(*hookedPublication).events = events
	if err := f.acquired.AdmitChecked(0x31, 0x36, true); err != nil {
		t.Fatal(err)
	}
	if err := f.acquired.BindBoilerThermal(0x31, 0x36, f.hub, first, replaceThermalQualification(t, first, "binding:first", 0x31)); err != nil {
		t.Fatal(err)
	}
	pump := true
	f.poller.mu.Lock()
	f.poller.boiler = &vaillantBoilerSnapshot{CentralHeatingPumpActive: &pump}
	f.poller.mu.Unlock()
	f.readback(800)
	f.assertFlow("binding:first", "32315", 50)
	// The catalogue overlay merges into the stored status and keeps the flow's lifetime.
	overlayBoilerCatalogue(f.poller, []output.BoilerSelectorEvidence{{Selector: 0x18, Name: "flow"}}, nil)
	if !retainedFlowPath(t, f.state) {
		t.Fatal("the live flow is missing from the inventory")
	}
	generation := f.acquired.BoilerThermalAdmission()

	// The synchronous part of a fence: the generation is canceled, no cleanup has run.
	if got := f.acquired.SuspendForFence(); got != generation {
		t.Fatalf("the fence canceled %v", got)
	}
	status := f.state.BoilerStatus()
	if status == nil || status.State.FlowTemperatureC != nil || status.State.CentralHeatingPumpActive == nil || !*status.State.CentralHeatingPumpActive {
		t.Fatalf("retained read after the fence = %+v, want the other fields without the flow", status)
	}
	if retainedFlowPath(t, f.state) {
		t.Fatal("the inventory still exposes the flow of an ended admission")
	}
	if snapshot, _ := f.hub.Snapshot("asset:synthetic-boiler"); len(snapshot.Facts) == 0 {
		t.Fatal("the hub fact was withdrawn before the cleanup ran")
	}

	// The cleanup still removes the stored value, tells the host and withdraws the fact.
	before := events.count()
	if applied, err := f.acquired.WithdrawBoundBoilerThermal(generation); !applied || err != nil {
		t.Fatalf("cleanup = %v, %v", applied, err)
	}
	if events.count() != before+1 || events.last() == nil || events.last().State.FlowTemperatureC != nil {
		t.Fatalf("the removal was not announced: %d updates after %d", events.count(), before)
	}
	f.assertFlow("", "", 0)
	if status := f.state.BoilerStatus(); status == nil || status.State.CentralHeatingPumpActive == nil {
		t.Fatalf("the cleanup removed unrelated fields: %+v", status)
	}

	// A fresh admission publishes its own flow, visible at once.
	second := recordingThermalHandle{source: "source:synthetic-boiler", epoch: "epoch:second", generation: "2"}
	f.source = 0x33
	if err := f.acquired.AdmitChecked(0x33, 0x36, true); err != nil {
		t.Fatal(err)
	}
	if err := f.acquired.BindBoilerThermal(0x33, 0x36, f.hub, second, replaceThermalQualification(t, second, "binding:second", 0x33)); err != nil {
		t.Fatal(err)
	}
	f.readback(816)
	f.assertFlow("binding:second", "32415", 51)
	if !retainedFlowPath(t, f.state) {
		t.Fatal("the successor's flow is hidden by the predecessor's end")
	}
}

// boilerSinkRecorder is a host sink that records the boiler statuses it is handed, whatever their source.
type boilerSinkRecorder struct {
	HostSink
	mu       sync.Mutex
	statuses []*output.BoilerStatus
}

func (r *boilerSinkRecorder) SetBoilerStatus(s *output.BoilerStatus)          { r.record(s) }
func (r *boilerSinkRecorder) SetBoilerStatusFromCache(s *output.BoilerStatus) { r.record(s) }

func (r *boilerSinkRecorder) record(s *output.BoilerStatus) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.statuses = append(r.statuses, s)
}

func (r *boilerSinkRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.statuses)
}

func (r *boilerSinkRecorder) last() *output.BoilerStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.statuses) == 0 {
		return nil
	}
	return r.statuses[len(r.statuses)-1]
}

// boundFlowFixture is a fixture whose first admission is bound, with a recording host sink and
// notification recorder, and whose boiler snapshot carries a pump field the flow must never take along.
type boundFlowFixture struct {
	*replaceThermalFixture
	sink   *boilerSinkRecorder
	events *boilerEventRecorder
}

func newBoundFlowFixture(t *testing.T) *boundFlowFixture {
	t.Helper()
	f := &boundFlowFixture{replaceThermalFixture: newReplaceThermalFixture(t), sink: &boilerSinkRecorder{}, events: &boilerEventRecorder{}}
	f.state.hostSink = &hostSinkDelivery{sink: f.sink}
	f.poller.publication.(*hookedPublication).events = f.events
	f.bind("binding:first", "epoch:first", "1", 0x31)
	pump := true
	f.poller.mu.Lock()
	f.poller.boiler = &vaillantBoilerSnapshot{CentralHeatingPumpActive: &pump}
	f.poller.mu.Unlock()
	return f
}

func (f *boundFlowFixture) bind(binding string, epoch semreg.SourceEpochID, generation semreg.Uint64, source byte) context.Context {
	f.t.Helper()
	handle := recordingThermalHandle{source: "source:synthetic-boiler", epoch: epoch, generation: generation}
	f.source = source
	if err := f.acquired.AdmitChecked(source, 0x36, true); err != nil {
		f.t.Fatal(err)
	}
	if err := f.acquired.BindBoilerThermal(source, 0x36, f.hub, handle, replaceThermalQualification(f.t, handle, semreg.NativeBindingID(binding), source)); err != nil {
		f.t.Fatal(err)
	}
	return f.acquired.BoilerThermalAdmission()
}

// stageFlow is the first half of a publication: the read is retained and the flow merged into the
// snapshot. It returns the lifetime of the merged value, which the second half carries into its store.
func (f *boundFlowFixture) stageFlow(sixteenths uint16) func() bool {
	f.t.Helper()
	f.tick++
	request := protocol.Frame{FrameType: protocol.FrameTypeInitiatorTarget, Source: f.source, Target: 0x08, Primary: 0xb5, Secondary: 9, Data: []byte{0x0d, 0x18, 0}}
	f.poller.retainBoilerThermalRead(request, &protocol.Frame{Data: []byte{0x0d, 0x18, 0, byte(sixteenths), byte(sixteenths >> 8)}}, nil)
	_, ended := f.poller.mergePublishedBoilerFlow()
	return ended
}

// storeStaged is the second half: the store and notification of the snapshot the first half built,
// with the lifetime that same half produced.
func (f *boundFlowFixture) storeStaged(ended func() bool) {
	f.t.Helper()
	f.poller.mu.Lock()
	snapshot := cloneBoilerSnapshot(f.poller.boiler)
	f.poller.mu.Unlock()
	if !f.poller.publication.publishBoilerStatusView(snapshot, semanticSnapshotSourceLive, ended) {
		f.t.Fatal("the boiler status was not published")
	}
}

func assertBoilerStatusWithoutFlow(t *testing.T, what string, status *output.BoilerStatus) {
	t.Helper()
	if status == nil || status.State.FlowTemperatureC != nil || status.State.CentralHeatingPumpActive == nil || !*status.State.CentralHeatingPumpActive {
		t.Fatalf("%s = %+v, want the other fields without the flow", what, status)
	}
}

func assertBoilerStatusFlow(t *testing.T, what string, status *output.BoilerStatus, celsius float64) {
	t.Helper()
	if status == nil || status.State.FlowTemperatureC == nil || *status.State.FlowTemperatureC != celsius || status.State.CentralHeatingPumpActive == nil {
		t.Fatalf("%s = %+v, want %g C with the other fields", what, status, celsius)
	}
}

// A qualified flow whose admission ends between the read that staged it and the store reaches no
// consumer: the host sink, the notification, the retained read and the inventory all present the
// status without the flow and with every other field, and the caller's own status is not changed. The
// store keeps the real value for the cleanup, which still delivers the removal, and a fresh successor's
// flow is delivered at once. An update without a staged lifetime is the legacy one and stays as it was.
func TestBoilerFlowStoreNeverPresentsAnEndedFlowToTheHost(t *testing.T) {
	f := newBoundFlowFixture(t)
	f.readback(800)
	f.assertFlow("binding:first", "32315", 50)
	assertBoilerStatusFlow(t, "sink while live", f.sink.last(), 50)
	assertBoilerStatusFlow(t, "notification while live", f.events.last(), 50)
	generation := f.acquired.BoilerThermalAdmission()

	staged := f.stageFlow(800)
	if staged == nil {
		t.Fatal("the read produced no lifetime")
	}
	if got := f.acquired.SuspendForFence(); got != generation {
		t.Fatalf("the fence canceled %v", got)
	}
	sinks, events := f.sink.count(), f.events.count()
	f.storeStaged(staged)
	if f.sink.count() != sinks+1 {
		t.Fatalf("the store reached the sink %d times", f.sink.count()-sinks)
	}
	assertBoilerStatusWithoutFlow(t, "sink after the cancellation", f.sink.last())
	// The first publication's equal re-store may or may not notify; whatever was notified omits the flow.
	if f.events.count() > events {
		assertBoilerStatusWithoutFlow(t, "notification after the cancellation", f.events.last())
	}
	assertBoilerStatusWithoutFlow(t, "retained read", f.state.BoilerStatus())
	if retainedFlowPath(t, f.state) {
		t.Fatal("the inventory presents the flow of an ended admission")
	}

	// The cleanup still removes the real value and tells the host.
	sinks, events = f.sink.count(), f.events.count()
	if applied, err := f.acquired.WithdrawBoundBoilerThermal(generation); !applied || err != nil {
		t.Fatalf("cleanup = %v, %v", applied, err)
	}
	if f.sink.count() != sinks+1 || f.events.count() != events+1 {
		t.Fatalf("the removal reached the sink %d and the notification %d times", f.sink.count()-sinks, f.events.count()-events)
	}
	assertBoilerStatusWithoutFlow(t, "sink removal", f.sink.last())
	assertBoilerStatusWithoutFlow(t, "notification removal", f.events.last())
	f.assertFlow("", "", 0)

	// A fresh successor's own flow is delivered at once.
	f.bind("binding:second", "epoch:second", "2", 0x33)
	f.readback(816)
	f.assertFlow("binding:second", "32415", 51)
	assertBoilerStatusFlow(t, "sink of the successor", f.sink.last(), 51)
	assertBoilerStatusFlow(t, "notification of the successor", f.events.last(), 51)
}

// The notification of a store is evaluated at the last point before it is emitted, after the store's
// own logger returned. A flow whose admission ends while that logger is parked reaches no consumer
// through the event, whatever generation exists by then, and every other changed field is kept; a flow
// that is still live is delivered as it is. What the store already delivered to the sink is not recalled.
func TestBoilerFlowNotificationFollowsTheAdmissionUntilItIsEmitted(t *testing.T) {
	for _, tc := range []struct {
		name      string
		end       bool
		successor bool
		wantFlow  bool
	}{
		{"flow still live", false, false, true},
		{"admission ended while the logger was parked", true, false, false},
		{"successor of the same temperature", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBoundFlowFixture(t)
			entered, release := make(chan struct{}), make(chan struct{})
			var once, unblock sync.Once
			// Only the logger of the staged store parks; the later stores of the cleanup log freely.
			f.state.phaseLogger = func(string, ...any) {
				parkFirst := false
				once.Do(func() { parkFirst = true; close(entered) })
				if parkFirst {
					<-release
				}
			}
			defer unblock.Do(func() { close(release) })
			generation := f.acquired.BoilerThermalAdmission()
			staged := f.stageFlow(800)
			stored := make(chan struct{})
			go func() {
				defer close(stored)
				f.storeStaged(staged)
			}()
			receiveOrFail(t, entered, "the store's phase logger")
			assertBoilerStatusFlow(t, "sink at the store", f.sink.last(), 50)
			if got := f.events.count(); got != 0 {
				t.Fatalf("a notification was emitted before the store returned: %d", got)
			}
			if tc.end {
				if got := f.acquired.SuspendForFence(); got != generation {
					t.Fatalf("the fence canceled %v", got)
				}
			}
			if tc.successor {
				if applied, err := f.acquired.WithdrawBoundBoilerThermal(generation); !applied || err != nil {
					t.Fatalf("cleanup = %v, %v", applied, err)
				}
				f.bind("binding:second", "epoch:second", "2", 0x33)
				if f.stageFlow(800) == nil {
					t.Fatal("the successor produced no lifetime")
				}
			}
			sinks, events := f.sink.count(), f.events.count()
			unblock.Do(func() { close(release) })
			receiveOrFail(t, stored, "the store to finish")
			if f.sink.count() != sinks {
				t.Fatalf("the emission reached the sink %d times", f.sink.count()-sinks)
			}
			if f.events.count() != events+1 {
				t.Fatalf("the store emitted %d notifications", f.events.count()-events)
			}
			if tc.wantFlow {
				assertBoilerStatusFlow(t, "notification", f.events.last(), 50)
				return
			}
			assertBoilerStatusWithoutFlow(t, "notification", f.events.last())
		})
	}
}

func TestBoilerFlowStoreKeepsTheCallersStatusAndLegacyUpdates(t *testing.T) {
	f := newBoundFlowFixture(t)
	f.bind("binding:first", "epoch:third", "3", 0x31)
	status := &output.BoilerStatus{State: output.BoilerState{FlowTemperatureC: new(float64)}}
	*status.State.FlowTemperatureC = 50
	f.state.storeBoilerStatus(status, semanticDataSourceLive, "boiler_live_update", func() bool { return true })
	if status.State.FlowTemperatureC == nil || *status.State.FlowTemperatureC != 50 {
		t.Fatalf("the store changed the caller's status: %+v", status.State)
	}
	if got := f.sink.last(); got == nil || got.State.FlowTemperatureC != nil {
		t.Fatalf("the sink received %+v for an ended flow", got)
	}
	if got := f.sink.last(); got == status {
		t.Fatal("the sink received the caller's own status")
	}

	// A legacy update without any lifetime is delivered, stored and read exactly as given.
	f.state.SetBoilerStatus(status)
	if got := f.sink.last(); got != status {
		t.Fatalf("the legacy update reached the sink as %+v", got)
	}
	assertFlowOnly := f.state.BoilerStatus()
	if assertFlowOnly == nil || assertFlowOnly.State.FlowTemperatureC == nil || *assertFlowOnly.State.FlowTemperatureC != 50 {
		t.Fatalf("the legacy flow is not presented: %+v", assertFlowOnly)
	}
}

// The catalogue overlay merges only its selectors and operations into the status that is stored when it
// runs. It cannot put back a flow that its admission ended, whether the cleanup ran or not and whether
// a successor with the same or another temperature exists, and it keeps the lifetime of a live flow.
func TestBoilerCatalogueOverlayMergesOnlyItsOwnMetadata(t *testing.T) {
	selectors := []output.BoilerSelectorEvidence{{Selector: 0x18, Name: "flow"}}
	operations := []output.RawOperation{{Namespace: "ebusreg", Name: "special", Group: 2, Register: 7}}
	assertMerged := func(t *testing.T, status *output.BoilerStatus) {
		t.Helper()
		if status == nil || len(status.Selectors) != 1 || status.Selectors[0].Name != "flow" || len(status.Operations) != 1 || status.Operations[0].Name != "special" {
			t.Fatalf("the overlay metadata is missing: %+v", status)
		}
	}
	for _, c := range []struct {
		name    string
		cleaned bool
	}{{"after the fence before the cleanup", false}, {"after the cleanup", true}} {
		t.Run(c.name, func(t *testing.T) {
			f := newBoundFlowFixture(t)
			f.readback(800)
			generation := f.acquired.BoilerThermalAdmission()
			f.acquired.SuspendForFence()
			if c.cleaned {
				if applied, err := f.acquired.WithdrawBoundBoilerThermal(generation); !applied || err != nil {
					t.Fatalf("cleanup = %v, %v", applied, err)
				}
			}
			overlayBoilerCatalogue(f.poller, selectors, operations)
			status := f.state.BoilerStatus()
			assertBoilerStatusWithoutFlow(t, "retained read", status)
			assertMerged(t, status)
			assertBoilerStatusWithoutFlow(t, "sink", f.sink.last())
			if retainedFlowPath(t, f.state) {
				t.Fatal("the inventory presents the flow after the overlay")
			}
			if !c.cleaned {
				// The real removal still happens, and tells the host, after the overlay.
				events := f.events.count()
				if applied, err := f.acquired.WithdrawBoundBoilerThermal(generation); !applied || err != nil {
					t.Fatalf("cleanup = %v, %v", applied, err)
				}
				if f.events.count() != events+1 {
					t.Fatal("the overlay dropped the removal of the stored flow")
				}
			}
			f.assertFlow("", "", 0)
			assertMerged(t, f.state.BoilerStatus())
		})
	}
	for _, c := range []struct {
		name       string
		sixteenths uint16
		kelvin     string
		celsius    float64
	}{{"with a successor of the same temperature", 800, "32315", 50}, {"with a successor of another temperature", 816, "32415", 51}} {
		t.Run(c.name, func(t *testing.T) {
			f := newBoundFlowFixture(t)
			f.readback(800)
			generation := f.acquired.BoilerThermalAdmission()
			f.acquired.SuspendForFence()
			if applied, err := f.acquired.WithdrawBoundBoilerThermal(generation); !applied || err != nil {
				t.Fatalf("cleanup = %v, %v", applied, err)
			}
			successor := f.bind("binding:second", "epoch:second", "2", 0x33)
			f.readback(c.sixteenths)
			f.assertFlow("binding:second", c.kelvin, c.celsius)
			overlayBoilerCatalogue(f.poller, selectors, operations)
			status := f.state.BoilerStatus()
			assertBoilerStatusFlow(t, "retained read", status, c.celsius)
			assertMerged(t, status)
			assertBoilerStatusFlow(t, "sink", f.sink.last(), c.celsius)
			if !retainedFlowPath(t, f.state) {
				t.Fatal("the overlay hid the successor's flow")
			}
			// The successor's flow kept its own lifetime through the overlay.
			if got := f.acquired.SuspendForFence(); got != successor {
				t.Fatalf("the fence canceled %v", got)
			}
			assertBoilerStatusWithoutFlow(t, "retained read after the successor ended", f.state.BoilerStatus())
			if retainedFlowPath(t, f.state) {
				t.Fatal("the successor's flow outlived its admission after the overlay")
			}
		})
	}
	t.Run("the lifetime carried by a store is left alone", func(t *testing.T) {
		f := newBoundFlowFixture(t)
		f.stageFlow(800)
		f.state.SetBoilerStatus(&output.BoilerStatus{})
		staged := f.stageFlow(800)
		overlayBoilerCatalogue(f.poller, selectors, operations)
		f.storeStaged(staged)
		f.assertFlow("binding:first", "32315", 50)
		if f.acquired.SuspendForFence() == nil {
			t.Fatal("no admission was fenced")
		}
		assertBoilerStatusWithoutFlow(t, "retained read after the fence", f.state.BoilerStatus())
	})
}

// A catalogue overlay whose read of the stored status happens while the flow's admission is live and
// whose store would happen only after that admission ended and its cleanup ran must not put the flow
// back. The overlay reads the lifetime of the stored flow while it holds the status, which is where the
// test holds it, so the fence and the whole cleanup land between that read and the store.
func TestBoilerCatalogueOverlayCannotRestoreAFlowAfterCleanup(t *testing.T) {
	f := newBoundFlowFixture(t)
	f.readback(800)
	generation := f.acquired.BoilerThermalAdmission()
	live := f.state.boilerFlowLife
	entered, release := make(chan struct{}), make(chan struct{})
	var armed atomic.Bool
	armed.Store(true)
	f.state.boilerFlowLife = func() bool {
		if armed.CompareAndSwap(true, false) {
			close(entered)
			<-release
			return false
		}
		return live()
	}
	overlaid, cleaned := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(overlaid)
		overlayBoilerCatalogue(f.poller, []output.BoilerSelectorEvidence{{Selector: 0x18}}, nil)
	}()
	receiveOrFail(t, entered, "the overlay reading the lifetime of the stored flow")
	f.acquired.SuspendForFence()
	go func() {
		defer close(cleaned)
		if applied, err := f.acquired.WithdrawBoundBoilerThermal(generation); !applied || err != nil {
			t.Errorf("cleanup = %v, %v", applied, err)
		}
	}()
	// The cleanup is waiting for the provider before the overlay is let go.
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if !f.state.mu.TryRLock() {
			break
		}
		f.state.mu.RUnlock()
	}
	close(release)
	receiveOrFail(t, overlaid, "the overlay finishing")
	receiveOrFail(t, cleaned, "the cleanup finishing")
	status := f.state.BoilerStatus()
	assertBoilerStatusWithoutFlow(t, "retained read", status)
	if len(status.Selectors) != 1 {
		t.Fatalf("the overlay metadata is lost: %+v", status)
	}
	if retainedFlowPath(t, f.state) {
		t.Fatal("the inventory presents the flow the cleanup removed")
	}
	f.assertFlow("", "", 0)
}

func receiveOrFail(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(30 * time.Second):
		t.Fatalf("%s did not happen", what)
	}
}

// parkedBoilerPublication wraps a fixture's publication. One armed publishBoilerStatusView call parks
// before it stores, which is the instant a configuration readback holds its detached snapshot, and the
// attempts to take the boiler publication lock are counted.
type parkedBoilerPublication struct {
	vaillantSemanticPublisher
	inner            *hookedPublication
	armed            atomic.Bool
	entered, release chan struct{}
	lockAttempts     atomic.Int32
}

func (p *parkedBoilerPublication) retainedState() *retainedSemanticState {
	return p.inner.retainedState()
}

func (p *parkedBoilerPublication) boilerPublishLock() sync.Locker {
	return countingLocker{Locker: p.inner.boilerPublishLock(), attempts: &p.lockAttempts}
}

func (p *parkedBoilerPublication) publishBoilerStatusView(snapshot *vaillantBoilerSnapshot, source semanticSnapshotSource, flowEnded func() bool) bool {
	if p.armed.CompareAndSwap(true, false) {
		close(p.entered)
		<-p.release
	}
	return p.inner.publishBoilerStatusView(snapshot, source, flowEnded)
}

type countingLocker struct {
	sync.Locker
	attempts *atomic.Int32
}

func (l countingLocker) Lock() {
	l.attempts.Add(1)
	l.Locker.Lock()
}

// A configuration readback that holds its detached snapshot of a qualified flow, with the end of that
// flow's admission produced together with it, stores that flow with that lifetime whatever a competing
// poll does meanwhile. The admission is fenced while the readback is held and a poll that finds nothing
// new, or has no address at all, then attempts the withheld path: it is ordered behind the readback's
// publication lock, the readback's store and notification never present the ended flow, nothing
// deadlocks, the competing poll's own withheld result removes the stored value, and a fresh successor
// publishes its own flow.
func TestBoilerFlowReadbackKeepsItsLifetimeAgainstACompetingWithheldPoll(t *testing.T) {
	for _, c := range []struct {
		name       string
		controller byte
	}{{"poll without any address", 0}, {"poll that read nothing new", 0x15}} {
		t.Run(c.name, func(t *testing.T) {
			f := newBoundFlowFixture(t)
			park := &parkedBoilerPublication{inner: f.poller.publication.(*hookedPublication), entered: make(chan struct{}), release: make(chan struct{})}
			park.vaillantSemanticPublisher = park.inner
			f.poller.publication = park
			var unblock sync.Once
			defer unblock.Do(func() { close(park.release) })
			generation := f.acquired.BoilerThermalAdmission()

			park.armed.Store(true)
			readback := make(chan struct{})
			go func() {
				defer close(readback)
				f.readback(800)
			}()
			receiveOrFail(t, park.entered, "the readback reaching its store")
			if got := f.acquired.SuspendForFence(); got != generation {
				t.Fatalf("the fence canceled %v", got)
			}
			sinks, events := f.sink.count(), f.events.count()
			f.poller.mu.Lock()
			f.poller.controller, f.poller.boilerAddress = c.controller, 0
			f.poller.mu.Unlock()
			poll := make(chan struct{})
			go func() {
				defer close(poll)
				f.poller.refreshBoilerStatusTier(context.Background(), boilerStatusTierFast)
			}()
			// The poll is ordered behind the held readback: it reaches the publication lock.
			for deadline := time.Now().Add(3 * time.Second); park.lockAttempts.Load() < 2 && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			}
			if park.lockAttempts.Load() < 2 {
				t.Fatal("the competing poll merged its withheld result outside the publication lock")
			}
			unblock.Do(func() { close(park.release) })
			receiveOrFail(t, readback, "the held readback finishing")
			receiveOrFail(t, poll, "the competing poll finishing")

			f.sink.mu.Lock()
			for i, status := range f.sink.statuses[sinks:] {
				if status != nil && status.State.FlowTemperatureC != nil {
					t.Errorf("sink delivery %d after the fence presented the ended flow %g", i, *status.State.FlowTemperatureC)
				}
			}
			f.sink.mu.Unlock()
			f.events.mu.Lock()
			for i, status := range f.events.updates[events:] {
				if status != nil && status.State.FlowTemperatureC != nil {
					t.Errorf("notification %d after the fence presented the ended flow %g", i, *status.State.FlowTemperatureC)
				}
			}
			f.events.mu.Unlock()
			if f.sink.count() == sinks {
				t.Fatal("the held readback never stored")
			}
			assertBoilerStatusWithoutFlow(t, "retained read", f.state.BoilerStatus())
			if retainedFlowPath(t, f.state) {
				t.Fatal("the inventory presents the flow of an ended admission")
			}

			// The cleanup still ends the binding, and a fresh successor publishes its own flow.
			if _, err := f.acquired.WithdrawBoundBoilerThermal(generation); err != nil {
				t.Fatalf("cleanup: %v", err)
			}
			f.assertFlow("", "", 0)
			f.poller.mu.Lock()
			f.poller.controller, f.poller.boilerAddress = 0, 0x08
			f.poller.mu.Unlock()
			f.bind("binding:second", "epoch:second", "2", 0x33)
			f.readback(816)
			f.assertFlow("binding:second", "32415", 51)
			assertBoilerStatusFlow(t, "sink of the successor", f.sink.last(), 51)
			assertBoilerStatusFlow(t, "notification of the successor", f.events.last(), 51)
		})
	}
}

// An explicit withdrawal that is waiting for the boiler publication lock selects its publisher only
// once it holds the lock. A readmission that retires and detaches the earlier publisher meanwhile, and
// then lets a fresh legacy Celsius value be refreshed, is never undone by the stale withdrawal: the
// retained status and the native value stay, the earlier fact is really gone from the hub, and a
// repeated withdrawal changes nothing. It holds for new and for the same addresses.
func TestAcquisitionExplicitWithdrawalNeverClearsASuccessorThroughAStalePublisher(t *testing.T) {
	for _, entry := range []struct {
		name   string
		source byte
	}{{"new address", 0x33}, {"same address", 0x31}} {
		t.Run(entry.name, func(t *testing.T) {
			f := newBoundFlowFixture(t)
			f.readback(800)
			f.assertFlow("binding:first", "32315", 50)

			hooked := &lockHookedPublication{vaillantSemanticPublication: f.poller.publication.(*hookedPublication).vaillantSemanticPublication}
			hooked.lock = &lockHookLocker{Locker: hooked.vaillantSemanticPublication.boilerPublishLock()}
			f.poller.publication = hooked

			entered, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
			hooked.lock.before = func() {
				close(entered)
				<-release
			}
			go func() { done <- f.acquired.WithdrawBoilerThermal() }()
			<-entered

			// The readmission retires the earlier fact and detaches its publisher.
			if err := f.acquired.AdmitChecked(entry.source, 0x36, true); err != nil {
				t.Fatal(err)
			}
			f.assertFlow("", "", 0)
			f.poller.mu.Lock()
			detached := f.poller.boilerThermal == nil
			f.poller.mu.Unlock()
			if !detached {
				t.Fatal("the readmission left the earlier publisher attached")
			}
			// A fresh legacy Celsius value is refreshed on the successor.
			legacy := 41.5
			pump := true
			f.poller.mu.Lock()
			f.poller.boiler = &vaillantBoilerSnapshot{FlowTemperatureC: &legacy, CentralHeatingPumpActive: &pump}
			f.poller.boilerFlowCached = true
			f.poller.boilerFlowObservedAt = f.poller.now()
			f.poller.mu.Unlock()
			f.poller.publishBoilerStatus(semanticSnapshotSourceLive)
			assertBoilerStatusFlow(t, "legacy refresh", f.state.BoilerStatus(), 41.5)

			close(release)
			if err := <-done; err != nil {
				t.Fatalf("the stale withdrawal = %v", err)
			}
			assertBoilerStatusFlow(t, "status after the stale withdrawal", f.state.BoilerStatus(), 41.5)
			f.poller.mu.Lock()
			native := f.poller.boiler != nil && f.poller.boiler.FlowTemperatureC != nil && *f.poller.boiler.FlowTemperatureC == 41.5
			f.poller.mu.Unlock()
			if !native {
				t.Fatal("the stale withdrawal cleared the successor's native flow value")
			}
			if f.hub.withdrawals != 1 {
				t.Fatalf("hub saw %d withdrawals, want the one of the readmission", f.hub.withdrawals)
			}
			// A repeated explicit withdrawal is idempotent.
			if err := f.acquired.WithdrawBoilerThermal(); err != nil {
				t.Fatal(err)
			}
			assertBoilerStatusFlow(t, "status after the repeated withdrawal", f.state.BoilerStatus(), 41.5)
			assertAcquisitionAddresses(t, f.poller, entry.source, 0x36)
		})
	}
}
