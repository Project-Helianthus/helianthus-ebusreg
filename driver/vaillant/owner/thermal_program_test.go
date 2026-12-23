package owner

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// programBus is a synthetic controller that answers the timer messages and the
// registers of newSettingBus.
type programBus struct {
	mu      sync.Mutex
	configs map[thermalProgramKey][]byte
	counts  map[thermalProgramKey][]byte
	timers  map[[4]byte][]byte
	silent  func(data []byte) bool
}

// timerReply is one A5 reply. Temperature is in tenths of a degree.
func timerReply(startHour, startMinute, endHour, endMinute byte, temperature uint16) []byte {
	return []byte{0, startHour, startMinute, endHour, endMinute, byte(temperature), byte(temperature >> 8)}
}

func newProgramBus() *programBus {
	heating := thermalProgramKey{0, b555HCHeating}
	refused := thermalProgramKey{selectedZone, b555HCHeating}
	hotWater := thermalProgramKey{b555ZoneDHW, b555HCDHW}
	circulation := thermalProgramKey{b555ZoneDHW, b555HCCC}
	bus := &programBus{
		configs: map[thermalProgramKey][]byte{
			heating:     {0, 3, 10, 5, 1, 3, 5, 30, 0},
			refused:     {0x03, 1, 1, 0, 0, 0, 0xff, 0xff, 0},
			hotWater:    {0, 3, 10, 10, 1, 1, 35, 65, 0},
			circulation: {0, 3, 10, 0, 0, 0, 0xff, 0xff, 0},
		},
		counts: map[thermalProgramKey][]byte{
			// Tuesday has no period, Wednesday one whole day and Thursday the
			// largest number of periods the controller states.
			heating:     {0, 1, 0, 1, 3, 1, 0, 0, 0},
			hotWater:    {0, 1, 0, 0, 1, 0, 0, 0, 0},
			circulation: {0, 1, 0, 0, 0, 0, 0, 0, 0},
		},
		timers: map[[4]byte][]byte{},
	}
	for day := byte(0); day < 7; day++ {
		for slot := byte(0); slot < bus.counts[heating][1+day]; slot++ {
			reply := timerReply(2*slot, 10*(slot%6), 2*slot+1, 50, 150+uint16(day)*10+uint16(slot))
			if day == 2 {
				reply = timerReply(0, 0, 24, 0, 225)
			}
			bus.timers[[4]byte{heating.zone, heating.hc, day, slot}] = reply
		}
		for slot := byte(0); slot < bus.counts[hotWater][1+day]; slot++ {
			bus.timers[[4]byte{hotWater.zone, hotWater.hc, day, slot}] = timerReply(5+4*slot, 30, 7+4*slot, 0, 550)
		}
		bus.timers[[4]byte{circulation.zone, circulation.hc, day, 0}] = timerReply(6, 0, 22, 0, 0xffff)
	}
	return bus
}

func (b *programBus) wire() *zoneWire {
	controller := newSettingBus(0, selectedZone)
	// zoneResource expects a manual setpoint of 18 degrees from zone 0.
	controller.values[zoneRegister(0, 0x22)] = float32Bytes(18)
	registers := controller.wire().respond
	return &zoneWire{respond: func(frame []byte) []byte {
		if !bytes.HasPrefix(frame, []byte{zoneTestSource, zoneTestTarget, 0xb5, 0x55}) {
			return registers(frame)
		}
		return b.respond(frame[5:])
	}}
}

func (b *programBus) respond(data []byte) []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(data) < 3 || b.silent != nil && b.silent(data) {
		return nil
	}
	key := thermalProgramKey{data[1], data[2]}
	refused := []byte{0x03, 0, 0, 0, 0, 0, 0, 0, 0}
	switch data[0] {
	case b555OpcodeConfigRead:
		if config, ok := b.configs[key]; ok {
			return config
		}
	case b555OpcodeSlotsRead:
		if counts, ok := b.counts[key]; ok {
			return counts
		}
	case b555OpcodeTimerRead:
		if reply, ok := b.timers[[4]byte{key.zone, key.hc, data[3], data[4]}]; ok {
			return reply
		}
	case b555OpcodeTimerWrite:
		b.timers[[4]byte{key.zone, key.hc, data[3], data[4]}] = append([]byte{0}, data[6:12]...)
		b.counts[key][1+data[3]] = data[5]
		return []byte{0}
	}
	return refused
}

func (b *programBus) change(mutate func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	mutate()
}

// startProgramSession reads the bindings and the registers, then every program,
// and returns the session of a host whose reservation holds full weekly
// programs. The programs are read after the start, outside its deadline.
func startProgramSession(t *testing.T, ctx context.Context, bus *programBus) (semdriver.Session, *vaillantSemanticPoller) {
	t.Helper()
	wire := bus.wire()
	poller := settingPoller(ctx, wire, "controller-720", 0, selectedZone)
	poller.scheduleInterval = 10 * time.Minute
	poller.publication = newVaillantSemanticPublication(newRetainedSemanticState(), nil, nil)
	poller.thermalGraph = &diagnosticThermalPublisher{t: t, base: &heat.Publisher{}}
	factory := &zoneTestFactory{poller: poller, started: make(chan semdriver.Session, 1), acquire: func(ctx context.Context) {
		poller.readDhwUint16(ctx, dhwOperationMode)
		poller.readDhwFloat(ctx, dhwTargetTemp)
		for _, zone := range []byte{0, selectedZone} {
			for _, register := range []uint16{zoneTargetTemp, zoneHeatingOpMode, zoneQuickVetoTemp, zoneQuickVetoDuration} {
				poller.readB524ValueLive(ctx, localZones.opcode, localZones.group, zone, register)
			}
		}
		sweepZoneStates(ctx, poller, "controller-720", []byte{0, selectedZone})
	}}
	host, err := runtime.OpenHost(ctx, life.Installation{
		Key: "thermal.synthetic", Bridge: "thermal.bridge", StateDir: t.TempDir(),
		Instances: []life.InstanceConfig{{Driver: "ebusreg", Instance: "synthetic", Enabled: true}},
	}, runtime.HostOptions{RetainedObservationCapacity: 4096}, factory)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = host.Close(context.Background()) })
	if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := host.WaitInitial(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case session := <-factory.started:
		poller.refreshSchedules(ctx)
		return session, poller
	default:
		t.Fatal("acquisition did not publish")
		return nil, nil
	}
}

type publishedPrograms struct {
	// periods is keyed by resource, program, period number and fact.
	periods map[string]string
	// maximum is keyed by resource.
	maximum map[string]string
	// receipts is the receipt of each period fact, by the same key as periods.
	receipts map[string]semreg.Int64
	policies map[semreg.FreshnessPolicy]bool
}

func capturePrograms(t *testing.T, ctx context.Context, session semdriver.Session) (publishedPrograms, semdriver.SemanticCut) {
	t.Helper()
	cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	published := publishedPrograms{periods: map[string]string{}, maximum: map[string]string{},
		receipts: map[string]semreg.Int64{}, policies: map[semreg.FreshnessPolicy]bool{}}
	for _, snapshot := range cut.Snapshots {
		for _, envelope := range snapshot.Facts {
			field, ok := programFactField(envelope.Key.FactID)
			if !ok {
				continue
			}
			for _, candidate := range envelope.Candidates {
				dimensions := map[semreg.DefinitionID]semreg.Value{}
				for _, dimension := range envelope.Key.Dimensions {
					dimensions[dimension.ID] = dimension.Value
				}
				resource := *dimensions["thermal.dimension.function"].Text
				published.policies[candidate.FreshnessPolicy] = true
				if field == "maximum" {
					published.maximum[resource] = programValueText(*candidate.Value)
					continue
				}
				entry := dimensions["thermal.dimension.program_entry"].Quantity.Number
				number, err := strconv.Atoi(entry.Coefficient)
				if err != nil {
					t.Fatal(err)
				}
				for range entry.Exponent10 {
					number *= 10
				}
				key := programKeyText(resource, *dimensions["thermal.dimension.time_program"].Text, number, field)
				published.periods[key] = programValueText(*candidate.Value)
				published.receipts[key] = candidate.Times.ReceivedAt.UnixNanoseconds
			}
		}
	}
	return published, cut
}

func programFactField(id semreg.DefinitionID) (string, bool) {
	field, ok := map[semreg.DefinitionID]string{
		"thermal.program.maximum_entries_per_day": "maximum",
		"thermal.program.entry_days":              "days",
		"thermal.program.entry_start":             "start",
		"thermal.program.entry_end":               "end",
		"thermal.program.entry_heating_setpoint":  "heating",
		"thermal.program.entry_cooling_setpoint":  "cooling",
	}[id]
	return field, ok
}

func programKeyText(resource, program string, entry int, field string) string {
	return fmt.Sprintf("%s %s %d %s", resource, program, entry, field)
}

func programValueText(value semreg.Value) string {
	if len(value.Symbols) == 1 {
		return value.Symbols[0].Token
	}
	return fmt.Sprintf("%se%d %s", value.Quantity.Number.Coefficient, value.Quantity.Number.Exponent10, value.Quantity.Unit)
}

func secondsText(hour, minute int) string {
	return decimalText(int64(hour*3600+minute*60), 0, "unit.second")
}

func decimalText(coefficient int64, exponent int, unit string) string {
	for coefficient != 0 && coefficient%10 == 0 {
		coefficient, exponent = coefficient/10, exponent+1
	}
	if coefficient == 0 {
		exponent = 0
	}
	return fmt.Sprintf("%de%d %s", coefficient, exponent, unit)
}

// nativePeriods builds the expected facts from the native schedule reply.
func nativePeriods(t *testing.T, poller *vaillantSemanticPoller, zone, hotWater string) map[string]string {
	t.Helper()
	want := map[string]string{}
	for _, program := range poller.publication.(*vaillantSemanticPublication).state.Schedules().Programs {
		resource, temperature := "", false
		switch {
		case program.Zone == 0 && program.HC == "heating":
			resource, temperature = zone, true
		case program.Zone == 255 && program.HC == "dhw":
			resource = hotWater
		default:
			continue
		}
		for weekday, day := range program.Days {
			for slot, period := range day.Slots {
				add := func(field, value string) {
					want[programKeyText(resource, program.HC, weekday*1000+slot, field)] = value
				}
				add("days", day.Weekday)
				add("start", secondsText(period.StartHour, period.StartMinute))
				add("end", secondsText(period.EndHour, period.EndMinute))
				if temperature {
					add("heating", decimalText(int64(*period.TemperatureRaw)*10+27315, -2, "unit.kelvin"))
				}
			}
		}
	}
	return want
}

func hotWaterResource(t *testing.T, cut semdriver.SemanticCut) string {
	t.Helper()
	for _, snapshot := range cut.Snapshots {
		for _, envelope := range snapshot.Facts {
			if envelope.Key.FactID == "thermal.setpoint.dhw_temperature_setpoint" {
				return *envelope.Key.Dimensions[0].Value.Text
			}
		}
	}
	t.Fatal("no hot-water resource")
	return ""
}

func waitForPrograms(t *testing.T, ctx context.Context, session semdriver.Session, done func(publishedPrograms) bool) publishedPrograms {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(250 * time.Millisecond) {
		published, _ := capturePrograms(t, ctx, session)
		if done(published) {
			return published
		}
		if time.Now().After(deadline) {
			t.Fatalf("programs did not change: %v", published.periods)
		}
	}
}

func TestThermalProgramsMatchTheNativeScheduleReply(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	bus := newProgramBus()
	session, poller := startProgramSession(t, ctx, bus)
	published, cut := capturePrograms(t, ctx, session)
	zone, refused, hotWater := zoneResource(t, cut, 0), zoneResource(t, cut, selectedZone), hotWaterResource(t, cut)

	compare := func(stage string, published publishedPrograms) {
		t.Helper()
		if want := nativePeriods(t, poller, zone, hotWater); !maps.Equal(published.periods, want) {
			t.Fatalf("%s: published %v\nnative %v", stage, published.periods, want)
		}
	}
	compare("first read", published)

	// A program the controller does not offer has no fact at all. A day
	// without a period and a whole day differ in an offered program.
	want := map[string]string{zone: "3e0 unit.one", hotWater: "3e0 unit.one"}
	if !maps.Equal(published.maximum, want) || refused == zone {
		t.Fatalf("maximum %v, want %v", published.maximum, want)
	}
	for key, value := range published.periods {
		if value == "tuesday" && key == programKeyText(zone, "heating", 1000, "days") {
			t.Fatalf("day without a period has %s", key)
		}
	}
	whole := programKeyText(zone, "heating", 2000, "")
	if published.periods[whole+"start"] != "0e0 unit.second" || published.periods[whole+"end"] != "864e2 unit.second" ||
		published.periods[whole+"days"] != "wednesday" || published.periods[programKeyText(zone, "heating", 3002, "days")] != "thursday" {
		t.Fatalf("whole day or full day missing: %v", published.periods)
	}
	for policy := range published.policies {
		if policy.FreshForNS != semreg.Uint64(strconv.FormatInt(int64(10*time.Minute), 10)) ||
			policy.RetainForNS != semreg.Uint64(strconv.FormatInt(int64(25*time.Minute), 10)) {
			t.Fatalf("freshness policy %+v", policy)
		}
	}

	// A failed read keeps the last facts; only their age changes.
	bus.change(func() { bus.silent = func([]byte) bool { return true } })
	poller.refreshSchedules(ctx)
	failed, cut := capturePrograms(t, ctx, session)
	if !maps.Equal(failed.periods, published.periods) || !maps.Equal(failed.receipts, published.receipts) ||
		!maps.Equal(failed.maximum, published.maximum) {
		t.Fatalf("failed read changed the programs: %v", failed.periods)
	}
	assertProgramsStale(t, cut, 11*time.Minute)

	// One unread period keeps the whole last weekday; another day still moves.
	bus.change(func() {
		bus.silent = func(data []byte) bool {
			return data[0] == b555OpcodeTimerRead && data[3] == 3 && data[4] == 2
		}
		bus.timers[[4]byte{0, b555HCHeating, 3, 0}] = timerReply(0, 10, 1, 0, 290)
		bus.timers[[4]byte{0, b555HCHeating, 4, 0}] = timerReply(3, 0, 4, 0, 180)
	})
	poller.refreshSchedules(ctx)
	partial, _ := capturePrograms(t, ctx, session)
	thursday, friday := programKeyText(zone, "heating", 3000, "start"), programKeyText(zone, "heating", 4000, "start")
	if partial.periods[thursday] != published.periods[thursday] || partial.receipts[thursday] != published.receipts[thursday] ||
		partial.periods[friday] != "108e2 unit.second" || partial.receipts[friday] == published.receipts[friday] ||
		len(partial.periods) != len(published.periods) {
		t.Fatalf("partial read: thursday %s, friday %s", partial.periods[thursday], partial.periods[friday])
	}
	bus.change(func() { bus.silent = nil })

	// The written weekday shows the values read back, and the other periods
	// keep their numbers.
	poller.refreshSchedules(ctx)
	before, _ := capturePrograms(t, ctx, session)
	compare("second read", before)
	warm, cool := 21.5, 20.0
	result, err := poller.SetZoneTimeProgram(ctx, "heating", 0, 1, []vaillantTimeProgramSlot{
		{StartHour: 6, EndHour: 8, TemperatureC: &warm}, {StartHour: 17, EndHour: 24, TemperatureC: &cool},
	})
	if err != nil || !result.Success {
		t.Fatalf("write %+v, %v", result, err)
	}
	written := waitForPrograms(t, ctx, session, func(current publishedPrograms) bool {
		return current.periods[programKeyText(zone, "heating", 1001, "heating")] != ""
	})
	compare("after the zone write", written)
	if written.periods[programKeyText(zone, "heating", 1001, "end")] != "864e2 unit.second" ||
		written.periods[programKeyText(zone, "heating", 1000, "heating")] != "29465e-2 unit.kelvin" {
		t.Fatalf("written day %v", written.periods)
	}
	for key, receipt := range before.receipts {
		if written.receipts[key] != receipt {
			t.Fatalf("a write of Tuesday changed %s", key)
		}
	}

	result, err = poller.SetDhwTimeProgram(ctx, 2, []vaillantTimeProgramSlot{{StartHour: 9, EndHour: 10}})
	if err != nil || !result.Success {
		t.Fatalf("hot-water write %+v, %v", result, err)
	}
	written = waitForPrograms(t, ctx, session, func(current publishedPrograms) bool {
		return current.periods[programKeyText(hotWater, "dhw", 2000, "start")] != ""
	})
	compare("after the hot-water write", written)

	// A controller that now states it does not offer the program withdraws it.
	bus.change(func() {
		bus.configs[thermalProgramKey{0, b555HCHeating}] = []byte{0x03, 1, 1, 0, 0, 0, 0xff, 0xff, 0}
	})
	poller.refreshSchedules(ctx)
	withdrawn, _ := capturePrograms(t, ctx, session)
	if _, ok := withdrawn.maximum[zone]; ok || len(withdrawn.maximum) != 1 {
		t.Fatalf("refused program kept its maximum: %v", withdrawn.maximum)
	}
	compare("after the refusal", publishedPrograms{periods: withdrawn.periods})
}

// assertProgramsStale evaluates the captured programs a given time after their
// receipt.
func assertProgramsStale(t *testing.T, cut semdriver.SemanticCut, after time.Duration) {
	t.Helper()
	at := time.Now().Add(after).UnixNano()
	found := 0
	for _, snapshot := range cut.Snapshots {
		view, err := semreg.EvaluateSnapshot(snapshot, semreg.EvaluationContext{
			EvaluatedAt:       semreg.TimePoint{UnixNanoseconds: semreg.Int64(strconv.FormatInt(at, 10)), ClockID: "clock.utc", UncertaintyNS: "0"},
			EvaluateMonotonic: semreg.MonotonicPoint{ClockEpochID: "clock.evaluation", Nanoseconds: "1"},
		})
		if err != nil {
			t.Fatal(err)
		}
		freshness := map[semreg.CandidateID]semreg.Freshness{}
		for _, fact := range view.Facts {
			freshness[fact.CandidateID] = fact.Freshness
		}
		for _, envelope := range snapshot.Facts {
			if _, ok := programFactField(envelope.Key.FactID); !ok {
				continue
			}
			for _, candidate := range envelope.Candidates {
				found++
				if freshness[candidate.CandidateID] != semreg.FreshnessStale {
					t.Fatalf("%s is %s", candidate.CandidateID, freshness[candidate.CandidateID])
				}
			}
		}
	}
	if found == 0 {
		t.Fatal("no program fact to evaluate")
	}
}
