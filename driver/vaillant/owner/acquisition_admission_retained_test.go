package owner

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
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
	// Re-storing the status that was read, as the catalogue overlay does, keeps the flow's lifetime.
	status := f.state.BoilerStatus()
	f.state.SetBoilerStatus(status)
	if !retainedFlowPath(t, f.state) {
		t.Fatal("the live flow is missing from the inventory")
	}
	generation := f.acquired.BoilerThermalAdmission()

	// The synchronous part of a fence: the generation is canceled, no cleanup has run.
	if got := f.acquired.SuspendForFence(); got != generation {
		t.Fatalf("the fence canceled %v", got)
	}
	status = f.state.BoilerStatus()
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
