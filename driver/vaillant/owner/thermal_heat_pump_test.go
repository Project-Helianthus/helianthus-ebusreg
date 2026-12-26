package owner

import (
	"context"
	"encoding/hex"
	"errors"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/thermal"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

// refrigerantBus is a simulated bus that records the refrigerant requests.
type refrigerantBus struct {
	mu      sync.Mutex
	sent    []protocol.Frame
	replies map[string]string
}

func (b *refrigerantBus) send(_ context.Context, frame protocol.Frame) (*protocol.Frame, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sent = append(b.sent, frame)
	reply, ok := b.replies[hex.EncodeToString(frame.Data)]
	if !ok {
		return nil, errors.New("no reply")
	}
	data, err := hex.DecodeString(reply)
	if err != nil {
		return nil, err
	}
	return &protocol.Frame{Data: data}, nil
}

func (b *refrigerantBus) take() []protocol.Frame {
	b.mu.Lock()
	defer b.mu.Unlock()
	sent := b.sent
	b.sent = nil
	return sent
}

func TestRefrigerantReadsFollowTheCycle(t *testing.T) {
	for _, tc := range []struct {
		id, class string
		reads     int
	}{
		{"EHP00", "heat_pump", 6},
		{"HMU00", "heat_pump_interface_unit", 7},
		{"BAI00", "", 0},
		{"XYZ00", "", 0},
	} {
		t.Run(tc.id, func(t *testing.T) {
			bus := &refrigerantBus{}
			now := time.Unix(100, 0)
			p := &vaillantSemanticPoller{
				source: 0x31, nowFn: func() time.Time { return now }, sendFrameFn: bus.send,
				reg: newTestRegistry(registry.DeviceInfo{Address: 0x26, Manufacturer: "Vaillant", DeviceID: tc.id}),
			}
			// The owner's refrigerant tasks, on a clock that the test steps.
			owner := p.pollSchedule()
			schedule := &semanticPollSchedule{pollMu: &p.pollMu}
			keep := func(tasks []semanticPollTask) (out []semanticPollTask) {
				for _, task := range tasks {
					if task.key == semanticTaskRefreshRefrigerant {
						out = append(out, task)
					}
				}
				return out
			}
			schedule.initial, schedule.recurring = keep(owner.initial), keep(owner.recurring)
			if len(schedule.initial) != 1 || len(schedule.recurring) != 1 || schedule.recurring[0].interval != time.Minute {
				t.Fatalf("scheduled %+v and %+v", schedule.initial, schedule.recurring)
			}
			ticks := make(chan time.Time)
			schedule.newTicker = func(time.Duration) *semanticPollTicker {
				return &semanticPollTicker{C: ticks, stop: func() {}}
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer func() {
				cancel()
				schedule.workers.Wait()
			}()
			// The initial task and the loop run without the queue worker.
			schedule.enqueueTask(schedule.initial[0].key, schedule.initial[0].priority, schedule.initial[0].refresh)
			task, done := schedule.recurring[0], make(chan struct{})
			schedule.launch(func() {
				schedule.runLoop(ctx, task.interval, task.key, task.priority, func(ctx context.Context) {
					task.refresh(ctx)
					done <- struct{}{}
				}, task.restart)
			})
			want := thermal.RefrigerantReads(tc.class, 0x31, 0x26)
			if len(want) != tc.reads {
				t.Fatalf("class %q has %d reads", tc.class, len(want))
			}
			for minute := 0; minute < 3; minute++ {
				if minute > 0 {
					now = now.Add(time.Minute)
					ticks <- now
					<-done
				}
				got := bus.take()
				if len(got) != len(want) || (len(want) != 0 && !reflect.DeepEqual(got, want)) {
					t.Fatalf("minute %d sent %+v, want %+v", minute, got, want)
				}
			}
		})
	}
}

func TestDelayedInitialRefrigerantReadStartsTheCycle(t *testing.T) {
	bus := &refrigerantBus{}
	now := time.Unix(100, 0)
	p := &vaillantSemanticPoller{
		source: 0x31, nowFn: func() time.Time { return now }, sendFrameFn: bus.send,
		reg: newTestRegistry(registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant", DeviceID: "HMU00"}),
	}
	owner := p.pollSchedule()
	refrigerant := func(tasks []semanticPollTask) semanticPollTask {
		return tasks[slices.IndexFunc(tasks, func(task semanticPollTask) bool { return task.key == semanticTaskRefreshRefrigerant })]
	}
	initial, recurring := refrigerant(owner.initial), refrigerant(owner.recurring)
	ticks, resets, done := make(chan time.Time), make(chan time.Duration, 1), make(chan struct{})
	schedule := &semanticPollSchedule{pollMu: &p.pollMu, newTicker: func(time.Duration) *semanticPollTicker {
		return &semanticPollTicker{C: ticks, stop: func() {}, reset: func(d time.Duration) { resets <- d }}
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		schedule.workers.Wait()
	}()
	schedule.launch(func() {
		schedule.runLoop(ctx, recurring.interval, recurring.key, recurring.priority, func(ctx context.Context) {
			recurring.refresh(ctx)
			done <- struct{}{}
		}, recurring.restart)
	})
	tick := func(at int64) int {
		now = time.Unix(at, 0)
		ticks <- now
		<-done
		return len(bus.take())
	}

	// Startup work delays the initial read to second 50.
	now = time.Unix(150, 0)
	schedule.enqueueTask(initial.key, initial.priority, initial.refresh)
	if sent := len(bus.take()); sent != 7 {
		t.Fatalf("initial read sent %d requests", sent)
	}
	select {
	case d := <-resets:
		if d != time.Minute {
			t.Fatalf("interval restarted with %s", d)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the initial read did not restart the interval")
	}
	// A tick that was already due sends nothing.
	if sent := tick(160); sent != 0 {
		t.Fatalf("second 60 sent %d requests", sent)
	}
	if sent := tick(210); sent != 7 {
		t.Fatalf("second 110 sent %d requests", sent)
	}
}

func TestSteppedIdleReadsRefrigerantRegisters(t *testing.T) {
	bus := &refrigerantBus{}
	now := time.Unix(100, 0)
	p := &vaillantSemanticPoller{
		tasks: newSemanticTaskScheduler(), scheduler: engine.NewSemanticReadScheduler(), source: 0x31,
		nowFn: func() time.Time { return now }, sendFrameFn: bus.send,
		reg: newTestRegistry(registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant", DeviceID: "HMU00"}),
	}
	acquisition := &Acquisition{poller: p}
	want := thermal.RefrigerantReads("heat_pump_interface_unit", 0x31, 0x08)
	for step, elapsed := range []time.Duration{0, time.Second, time.Minute} {
		now = time.Unix(100, 0).Add(elapsed)
		if err := acquisition.RunRefreshStep(context.Background(), "idle"); err != nil {
			t.Fatal(err)
		}
		sent := 0
		for _, frame := range bus.take() {
			if slices.ContainsFunc(want, func(read protocol.Frame) bool { return reflect.DeepEqual(read.Data, frame.Data) }) {
				sent++
			}
		}
		expected := len(want)
		if step == 1 {
			expected = 0
		}
		if sent != expected {
			t.Fatalf("step %d read %d refrigerant registers, want %d", step, sent, expected)
		}
	}
}

// An interface unit with a serial number needs no other device for its values.
func TestRefrigerantValuesNeedNoControllerOrBoiler(t *testing.T) {
	bus := &refrigerantBus{replies: map[string]string{evaporatingRequest: "0201a70e000080c0"}}
	reg := registry.NewDeviceRegistry(nil)
	reg.Register(registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant", DeviceID: "HMU00", SerialNumber: "synthetic-pump"})
	recorder := &pumpRecorder{}
	p := &vaillantSemanticPoller{
		source: 0x31, reg: reg, nowFn: func() time.Time { return time.Unix(100, 0) }, sendFrameFn: bus.send,
		dhwStaleTTL: 15 * time.Minute, installationSession: recorder, installationCtx: context.Background(),
		thermalGraph: &heat.Publisher{},
	}
	p.refreshRefrigerant(context.Background())
	if len(recorder.staged) == 0 {
		t.Fatal("nothing was published")
	}
	facts := recorder.staged[len(recorder.staged)-1].FactUpserts
	if len(facts) != 1 || facts[0].Key.FactID != "thermal.measurement.refrigerant_evaporating_temperature" ||
		facts[0].Value.Quantity.Number != (semreg.Decimal{Coefficient: "26915", Exponent10: -2}) {
		t.Fatalf("published %+v", facts)
	}
}

func TestRegisterSweepLeavesRefrigerantRegistersToTheirTask(t *testing.T) {
	for _, tc := range []struct{ id, class string }{{"EHP00", "heat_pump"}, {"HMU00", "heat_pump_interface_unit"}} {
		t.Run(tc.id, func(t *testing.T) {
			bus := &refrigerantBus{}
			p := &vaillantSemanticPoller{
				tasks: newSemanticTaskScheduler(), scheduler: engine.NewSemanticReadScheduler(), source: 0x31,
				reg: newTestRegistry(registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant", DeviceID: tc.id}), sendFrameFn: bus.send,
			}
			p.sweepRegisters(context.Background())
			swept := bus.take()
			refrigerant := thermal.RefrigerantReads(tc.class, 0x31, 0x08)
			if len(swept) == 0 || len(refrigerant) == 0 {
				t.Fatalf("swept %d registers", len(swept))
			}
			for _, frame := range swept {
				if slices.ContainsFunc(refrigerant, func(read protocol.Frame) bool { return reflect.DeepEqual(read.Data, frame.Data) }) {
					t.Errorf("sweep read % X", frame.Data)
				}
			}
		})
	}
}

// pumpRecorder publishes the poller's statements through the thermal publisher
// and keeps what it staged.
type pumpRecorder struct {
	semdriver.Session
	staged []semreg.PublicationBatch
}

func (s *pumpRecorder) Publisher() semdriver.Publisher               { return s }
func (s *pumpRecorder) Native() semdriver.NativeRegistry             { return nil }
func (s *pumpRecorder) SemanticInput() semdriver.SemanticInput       { return nil }
func (s *pumpRecorder) ScopedOperations() semdriver.ScopedOperations { return nil }
func (s *pumpRecorder) Prepare(mutate func(*semreg.PublicationBatch)) (semreg.PublicationBatch, error) {
	batch := semreg.PublicationBatch{
		Contract: semreg.ContractKernelV1, BatchID: "batch.pump", AssetID: "asset.pump",
		SourceID: "source.pump", SourceEpochID: "epoch.pump", DriverGeneration: "1", ExpectedSemanticRevision: "0",
		ObservedAt:    semreg.TimePoint{UnixNanoseconds: "0", ClockID: "clock.utc", UncertaintyNS: "0"},
		SourceUpserts: []semreg.SourceDescriptor{}, SourceRetirements: []semreg.SourceEpochID{},
		BindingUpserts: []semreg.NativeBinding{}, IdentityLinkUpserts: []semreg.IdentityLink{},
		FactUpserts: []semreg.FactCandidate{}, FactWithdrawals: []semreg.CandidateID{},
		ServiceUpserts: []semreg.ServiceInstance{}, ServiceWithdrawals: []semreg.ServiceInstanceID{},
		CapabilityUpserts: []semreg.CapabilityInstance{}, CapabilityWithdrawals: []semreg.CapabilityInstanceID{},
		GenerationFences: []semreg.GenerationFence{},
	}
	mutate(&batch)
	return batch, nil
}
func (s *pumpRecorder) Begin(context.Context) (semdriver.PublicationTransaction, error) {
	return pumpTransaction{session: s}, nil
}

// pumpTransaction serves the calls of a publication that declares no setting.
type pumpTransaction struct {
	semdriver.PublicationTransaction
	session *pumpRecorder
}

func (tx pumpTransaction) Stage(batch semreg.PublicationBatch) error {
	tx.session.staged = append(tx.session.staged, batch)
	return nil
}
func (tx pumpTransaction) Commit(context.Context) error { return nil }
func (tx pumpTransaction) Abort(context.Context) error  { return nil }
func (tx pumpTransaction) OperatorLinks([]semreg.NativeBinding) []semreg.IdentityLink {
	return nil
}

const (
	evaporatingRequest = "540200a70e"
	speedRequest       = "5402000d0a"
	pressureRequest    = "5402006a09"
)

// Retention identity fields, and the production mutation each assertion catches
// (TestRefrigerantReadingsKeepTheirIdentity for the first three):
//   - request body: one sample for each register. A key without it keeps one of the three values of a heat pump.
//   - target: one sample for each heat pump. A key without it keeps the values of one of the two.
//   - identity witness: a value of a replaced device is dropped. Dropping the check publishes it for the new serial.
//   - source: a reading acquired by another initiator is dropped. Ignoring it keeps the fact after the source changed.
func TestRefrigerantRepliesReachTheRefrigerantResource(t *testing.T) {
	for name, tc := range map[string]struct {
		request, reply string
		fact           semreg.DefinitionID
		resource       string
		number         semreg.Decimal
		unit           semreg.DefinitionID
	}{
		"evaporating temperature": {evaporatingRequest, "0201a70e000080c0", "thermal.measurement.refrigerant_evaporating_temperature",
			"thermal.refrigerant.", semreg.Decimal{Coefficient: "26915", Exponent10: -2}, "unit.kelvin"},
		"compressor speed": {speedRequest, "02010d0ae1fa6a42", "thermal.measurement.compressor_speed",
			"thermal.compressor.", semreg.Decimal{Coefficient: "58745", Exponent10: -3}, "unit.reciprocal_second"},
		"high pressure": {pressureRequest, "02016a0933334341", "thermal.measurement.refrigerant_high_side_pressure",
			"thermal.refrigerant.", semreg.Decimal{Coefficient: "1321325"}, "unit.pascal"},
	} {
		t.Run(name, func(t *testing.T) {
			bus := &refrigerantBus{replies: map[string]string{}}
			now := time.Unix(100, 0)
			reg := registry.NewDeviceRegistry(nil)
			reg.Register(registry.DeviceInfo{Address: 0x15, Manufacturer: "Vaillant", DeviceID: "70000", SerialNumber: "synthetic-controller"})
			reg.Register(registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant", DeviceID: "HMU00", SerialNumber: "synthetic-pump"})
			recorder := &pumpRecorder{}
			p := &vaillantSemanticPoller{
				source: 0x31, controller: 0x15, reg: reg, nowFn: func() time.Time { return now }, sendFrameFn: bus.send,
				dhwStaleTTL: 15 * time.Minute, installationSession: recorder, installationCtx: context.Background(),
				thermalGraph: &heat.Publisher{},
			}
			published := func() []semreg.FactCandidate {
				t.Helper()
				if len(recorder.staged) == 0 {
					t.Fatal("nothing was published")
				}
				return recorder.staged[len(recorder.staged)-1].FactUpserts
			}

			// A read without any earlier value gives no fact.
			for _, reply := range []string{"", "0208" + tc.request[6:]} {
				if reply != "" {
					bus.replies[tc.request] = reply
				}
				p.refreshRefrigerant(context.Background())
				if facts := published(); len(facts) != 0 {
					t.Fatalf("reply %q published %+v", reply, facts)
				}
				now = now.Add(time.Minute)
			}

			bus.replies[tc.request] = tc.reply
			p.refreshRefrigerant(context.Background())
			facts := published()
			if len(facts) != 1 {
				t.Fatalf("published %+v", facts)
			}
			fact := facts[0]
			resource := *fact.Key.Dimensions[0].Value.Text
			if fact.Key.FactID != tc.fact || fact.Value.Quantity.Number != tc.number || fact.Value.Quantity.Unit != tc.unit ||
				len(resource) <= len(tc.resource) || resource[:len(tc.resource)] != tc.resource ||
				fact.Quality.Freshness != semreg.FreshnessFresh {
				t.Fatalf("fact %+v", fact)
			}
			received := fact.Times.ReceivedAt

			// The next read gets no value: the old value stays, and is not fresh.
			delete(bus.replies, tc.request)
			now = now.Add(time.Second)
			p.refreshRefrigerant(context.Background())
			facts = published()
			if len(facts) != 1 || facts[0].CandidateID != fact.CandidateID || facts[0].Quality.Freshness != semreg.FreshnessStale ||
				facts[0].Times.ReceivedAt != received || facts[0].Value.Quantity.Number != tc.number {
				t.Fatalf("missed read published %+v", facts)
			}

			p.source = 0x33
			now = now.Add(time.Second)
			p.refreshRefrigerant(context.Background())
			last := recorder.staged[len(recorder.staged)-1]
			if len(last.FactUpserts) != 0 || !slices.Equal(last.FactWithdrawals, []semreg.CandidateID{fact.CandidateID}) {
				t.Fatalf("reading of another source stayed: %+v", last)
			}
		})
	}
}

func TestRefrigerantReadingsKeepTheirIdentity(t *testing.T) {
	bus := &refrigerantBus{replies: map[string]string{
		evaporatingRequest: "0201a70e000080c0", speedRequest: "02010d0ae1fa6a42", pressureRequest: "02016a0933334341",
	}}
	other := &refrigerantBus{replies: map[string]string{
		evaporatingRequest: "0201a70e0000a040", speedRequest: "02010d0a00002041", pressureRequest: "02016a0900000000",
	}}
	reg := registry.NewDeviceRegistry(nil)
	reg.Register(registry.DeviceInfo{Address: 0x15, Manufacturer: "Vaillant", DeviceID: "70000", SerialNumber: "synthetic-controller"})
	reg.Register(registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant", DeviceID: "HMU00", SerialNumber: "synthetic-pump-a"})
	reg.Register(registry.DeviceInfo{Address: 0x26, Manufacturer: "Vaillant", DeviceID: "HMU01", SerialNumber: "synthetic-pump-b"})
	recorder := &pumpRecorder{}
	p := &vaillantSemanticPoller{
		source: 0x31, controller: 0x15, reg: reg, nowFn: func() time.Time { return time.Unix(100, 0) },
		dhwStaleTTL: 15 * time.Minute, installationSession: recorder, installationCtx: context.Background(),
		thermalGraph: &heat.Publisher{},
		sendFrameFn: func(ctx context.Context, frame protocol.Frame) (*protocol.Frame, error) {
			if frame.Target == 0x26 {
				return other.send(ctx, frame)
			}
			return bus.send(ctx, frame)
		},
	}
	p.refreshRefrigerant(context.Background())
	facts := recorder.staged[len(recorder.staged)-1].FactUpserts
	got := make(map[semreg.DefinitionID][]string)
	resources := make(map[string]bool)
	for _, fact := range facts {
		number := plainDecimal(fact.Value.Quantity.Number)
		got[fact.Key.FactID] = append(got[fact.Key.FactID], number)
		resources[*fact.Key.Dimensions[0].Value.Text] = true
	}
	for _, numbers := range got {
		slices.Sort(numbers)
	}
	want := map[semreg.DefinitionID][]string{
		"thermal.measurement.refrigerant_evaporating_temperature": {"269.15", "278.15"},
		"thermal.measurement.compressor_speed":                    {"10", "58.745"},
		"thermal.measurement.refrigerant_high_side_pressure":      {"101325", "1321325"},
	}
	// Each heat pump has its own refrigerant circuit and compressor.
	if !reflect.DeepEqual(got, want) || len(resources) != 4 {
		t.Fatalf("facts %v on %v", got, resources)
	}

	reg.Register(registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant", DeviceID: "HMU00", SerialNumber: "synthetic-pump-c"})
	if published, err := p.publishThermalGraph(); !published || err != nil {
		t.Fatalf("published=%t, error=%v", published, err)
	}
	last := recorder.staged[len(recorder.staged)-1]
	if len(last.FactUpserts) != 0 || len(last.FactWithdrawals) != 3 {
		t.Fatalf("values of the replaced device: %+v", last)
	}
}
