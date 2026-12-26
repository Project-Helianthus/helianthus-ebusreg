package owner

import (
	"bytes"
	"context"
	"encoding/hex"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
)

// writtenProgramController is a synthetic controller that keeps the timer slots
// written to it and answers the reads from them.
type writtenProgramController struct {
	mu          sync.Mutex
	maxSlots    byte
	status      byte // of a configuration read
	configReply []byte
	writeStatus byte
	slots       map[[4]byte][]byte // zone, program, weekday, slot
	counts      map[[2]byte]*[7]byte
	sent        []string
	// alter changes the reply to a request; a nil reply stays unanswered.
	alter func(request, reply []byte) []byte
}

func newWrittenProgramController() *writtenProgramController {
	return &writtenProgramController{maxSlots: 3, slots: map[[4]byte][]byte{}, counts: map[[2]byte]*[7]byte{}}
}

func (c *writtenProgramController) respond(frame []byte) []byte {
	if !bytes.HasPrefix(frame, []byte{zoneTestSource, zoneTestTarget, 0xb5, 0x55}) {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	data := slices.Clone(frame[5:])
	wrote := len(c.sent) > 0 && strings.Contains(strings.Join(c.sent, " "), " a6")
	c.sent = append(c.sent, hex.EncodeToString(data))
	program := [2]byte{data[1], data[2]}
	var reply []byte
	switch data[0] {
	case b555OpcodeConfigRead:
		reply = []byte{c.status, c.maxSlots, 10, 10, 1, 1, 0xff, 0xff, 0}
		if c.configReply != nil {
			reply = c.configReply
		}
	case b555OpcodeSlotsRead:
		reply = make([]byte, 9)
		if counts := c.counts[program]; counts != nil {
			copy(reply[1:], counts[:])
		}
	case b555OpcodeTimerRead:
		reply = append([]byte{0}, c.slots[[4]byte{data[1], data[2], data[3], data[4]}]...)
	case b555OpcodeTimerWrite:
		if c.writeStatus == 0 {
			c.slots[[4]byte{data[1], data[2], data[3], data[4]}] = data[6:12]
			if c.counts[program] == nil {
				c.counts[program] = &[7]byte{}
			}
			c.counts[program][data[3]] = data[5]
		}
		reply = []byte{c.writeStatus}
	}
	// Only the reads that follow a write are altered: the read-back.
	if c.alter != nil && wrote {
		reply = c.alter(data, reply)
	}
	return reply
}

func (c *writtenProgramController) requests() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Join(c.sent, " ")
}

func (c *writtenProgramController) poller(t *testing.T) (context.Context, *vaillantSemanticPoller) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return ctx, settingPoller(ctx, &zoneWire{respond: c.respond}, "controller-720")
}

type timeProgramWrite func(context.Context, *vaillantSemanticPoller, int, []vaillantTimeProgramSlot) (*vaillantTimeProgramWriteResult, error)

func zoneProgramWrite(kind string, zone int) timeProgramWrite {
	return func(ctx context.Context, p *vaillantSemanticPoller, weekday int, slots []vaillantTimeProgramSlot) (*vaillantTimeProgramWriteResult, error) {
		return p.SetZoneTimeProgram(ctx, kind, zone, weekday, slots)
	}
}

func dhwProgramWrite(ctx context.Context, p *vaillantSemanticPoller, weekday int, slots []vaillantTimeProgramSlot) (*vaillantTimeProgramWriteResult, error) {
	return p.SetDhwTimeProgram(ctx, weekday, slots)
}

func circulationProgramWrite(ctx context.Context, p *vaillantSemanticPoller, weekday int, slots []vaillantTimeProgramSlot) (*vaillantTimeProgramWriteResult, error) {
	return p.SetCirculationTimeProgram(ctx, weekday, slots)
}

func silentProgramWrite(ctx context.Context, p *vaillantSemanticPoller, weekday int, slots []vaillantTimeProgramSlot) (*vaillantTimeProgramWriteResult, error) {
	return p.SetSilentTimeProgram(ctx, weekday, slots)
}

func programSlot(startHour, startMinute, endHour, endMinute int, temperature ...float64) vaillantTimeProgramSlot {
	slot := vaillantTimeProgramSlot{StartHour: startHour, StartMinute: startMinute, EndHour: endHour, EndMinute: endMinute}
	if len(temperature) != 0 {
		slot.TemperatureC = &temperature[0]
	}
	return slot
}

type writtenProgramCase struct {
	name    string
	write   timeProgramWrite
	weekday int
	slots   []vaillantTimeProgramSlot
	// frames are the requests of one write and its read-back.
	frames string
}

// Each program differs from the others in its program code, zone, day and times.
func writtenProgramCases() []writtenProgramCase {
	return []writtenProgramCase{
		{
			"heating", zoneProgramWrite("heating", 1), 1,
			[]vaillantTimeProgramSlot{programSlot(6, 10, 8, 20, 21.5), programSlot(17, 30, 22, 40, 17)},
			"a30100 a601000100 02060a0814d700 a601000101 02111e1628aa00 a30100 a40100 a501000100 a501000101",
		},
		{
			"cooling", zoneProgramWrite("cooling", 2), 4,
			[]vaillantTimeProgramSlot{programSlot(11, 5, 13, 15, 24.5), programSlot(14, 25, 23, 35, 26)},
			"a30201 a602010400 020b050d0ff500 a602010401 020e1917230401 a30201 a40201 a502010400 a502010401",
		},
		{
			"DHW", dhwProgramWrite, 5,
			[]vaillantTimeProgramSlot{programSlot(5, 40, 7, 50, 55), programSlot(18, 0, 24, 0)},
			"a3ff02 a6ff020500 02052807322602 a6ff020501 0212001800ffff a3ff02 a4ff02 a5ff020500 a5ff020501",
		},
		{
			"circulation", circulationProgramWrite, 6,
			[]vaillantTimeProgramSlot{programSlot(6, 0, 9, 30), programSlot(16, 45, 21, 55)},
			"a3ff03 a6ff030600 020600091effff a6ff030601 02102d1537ffff a3ff03 a4ff03 a5ff030600 a5ff030601",
		},
		{
			"silent", silentProgramWrite, 0,
			[]vaillantTimeProgramSlot{programSlot(0, 0, 5, 0), programSlot(22, 20, 24, 0)},
			"a3ff04 a6ff040000 0200000500ffff a6ff040001 0216141800ffff a3ff04 a4ff04 a5ff040000 a5ff040001",
		},
	}
}

// joinedFrames removes the space that separates the selector of a written slot
// from its count, times and temperature in the table.
func joinedFrames(frames string) string {
	var joined []string
	for _, field := range strings.Fields(frames) {
		if !strings.HasPrefix(field, "a") && len(joined) != 0 {
			joined[len(joined)-1] += field
			continue
		}
		joined = append(joined, field)
	}
	return strings.Join(joined, " ")
}

func TestTimeProgramWriteSendsTheFramesOfItsProgramAndReadsTheDayBack(t *testing.T) {
	for _, tc := range writtenProgramCases() {
		t.Run(tc.name, func(t *testing.T) {
			controller := newWrittenProgramController()
			ctx, poller := controller.poller(t)
			result, err := tc.write(ctx, poller, tc.weekday, tc.slots)
			if err != nil || !result.Success || result.Error != "" || len(result.SlotResults) != len(tc.slots) {
				t.Fatalf("write = %+v, %v", result, err)
			}
			for i, slot := range result.SlotResults {
				if slot.SlotIndex != i || !slot.Accepted || slot.ErrorCode != 0 || slot.ErrorDesc != "accepted" {
					t.Errorf("slot %d = %+v", i, slot)
				}
			}
			if got, want := controller.requests(), joinedFrames(tc.frames); got != want {
				t.Errorf("sent %s\nwant %s", got, want)
			}
		})
	}
}

// The second slot of the read-back differs from the request in one field.
func TestTimeProgramWriteSaysWhetherTheDayReadBackEqualsTheRequest(t *testing.T) {
	timerField := func(index int) func([]byte, []byte) []byte {
		return func(request, reply []byte) []byte {
			if request[0] == b555OpcodeTimerRead && request[4] == 1 {
				reply = slices.Clone(reply)
				// One step, kept inside the range of a time.
				if reply[index] == 0 {
					reply[index]++
				} else {
					reply[index]--
				}
			}
			return reply
		}
	}
	countByte := func(request, reply []byte) []byte {
		if request[0] == b555OpcodeSlotsRead {
			reply = slices.Clone(reply)
			for day := 1; day <= 7; day++ {
				reply[day]++
			}
		}
		return reply
	}
	unanswered := func(opcode byte) func([]byte, []byte) []byte {
		return func(request, reply []byte) []byte {
			if request[0] == opcode {
				return nil
			}
			return reply
		}
	}
	for _, tc := range writtenProgramCases() {
		stated := tc.slots[1].TemperatureC != nil
		for _, change := range []struct {
			name  string
			alter func([]byte, []byte) []byte
			want  string
		}{
			{"start hour", timerField(1), timeProgramDiffers},
			{"start minute", timerField(2), timeProgramDiffers},
			{"end hour", timerField(3), timeProgramDiffers},
			{"end minute", timerField(4), timeProgramDiffers},
			// A request without a temperature says nothing about it.
			{"temperature low byte", timerField(5), map[bool]string{true: timeProgramDiffers}[stated]},
			{"temperature high byte", timerField(6), map[bool]string{true: timeProgramDiffers}[stated]},
			{"number of slots", countByte, timeProgramUnverified},
			{"no configuration", unanswered(b555OpcodeConfigRead), timeProgramUnverified},
			{"no slot count", unanswered(b555OpcodeSlotsRead), timeProgramUnverified},
			{"no slot", unanswered(b555OpcodeTimerRead), timeProgramUnverified},
		} {
			t.Run(tc.name+"/"+change.name, func(t *testing.T) {
				controller := newWrittenProgramController()
				controller.alter = change.alter
				ctx, poller := controller.poller(t)
				result, err := tc.write(ctx, poller, tc.weekday, tc.slots)
				if err != nil || result.Success != (change.want == "") || result.Error != change.want {
					t.Fatalf("write = %+v, %v, want %q", result, err, change.want)
				}
				for _, slot := range result.SlotResults {
					if !slot.Accepted {
						t.Errorf("read-back changed the answer to a slot: %+v", slot)
					}
				}
			})
		}
	}
}

// A day that was read whole but has fewer periods than requested differs.
func TestTimeProgramWriteReportsADayWithAnotherNumberOfPeriods(t *testing.T) {
	controller := newWrittenProgramController()
	controller.alter = func(request, reply []byte) []byte {
		if request[0] == b555OpcodeSlotsRead {
			reply = []byte{0, 1, 1, 1, 1, 1, 1, 1, 0}
		}
		return reply
	}
	ctx, poller := controller.poller(t)
	result, err := poller.SetCirculationTimeProgram(ctx, 2, []vaillantTimeProgramSlot{programSlot(1, 0, 2, 0), programSlot(3, 0, 4, 0)})
	if err != nil || result.Success || result.Error != timeProgramDiffers {
		t.Fatalf("write = %+v, %v", result, err)
	}
}

func TestTimeProgramWriteRefusesBeforeAWriteFrame(t *testing.T) {
	for _, tc := range writtenProgramCases() {
		selector, _, _ := strings.Cut(tc.frames, " ")
		for _, refusal := range []struct {
			name             string
			maxSlots, status byte
			want             string
		}{
			{"more slots than reported", 1, 0, "slot count 2 exceeds max_slots 1"},
			{"no slot reported", 0, 0, "slot count 2 exceeds max_slots 0"},
			{"status 03", 3, b555StatusUnavailable, "time program is not available"},
			{"other status", 3, 0x06, "unable to read B555 config for "},
		} {
			t.Run(tc.name+"/"+refusal.name, func(t *testing.T) {
				controller := newWrittenProgramController()
				controller.maxSlots, controller.status = refusal.maxSlots, refusal.status
				ctx, poller := controller.poller(t)
				result, err := tc.write(ctx, poller, tc.weekday, tc.slots)
				if err != nil || result.Success || !strings.Contains(result.Error, refusal.want) || len(result.SlotResults) != 0 {
					t.Fatalf("write = %+v, %v, want %q", result, err, refusal.want)
				}
				if got := controller.requests(); got != selector {
					t.Errorf("sent %s, want the configuration read %s alone", got, selector)
				}
			})
		}
		t.Run(tc.name+"/status 03 to a slot", func(t *testing.T) {
			controller := newWrittenProgramController()
			controller.writeStatus = b555StatusUnavailable
			ctx, poller := controller.poller(t)
			result, err := tc.write(ctx, poller, tc.weekday, tc.slots)
			if err != nil || result.Success || !strings.HasSuffix(result.Error, "time program is not available") ||
				result.SlotResults[0].ErrorCode != 3 || result.SlotResults[0].Accepted {
				t.Fatalf("write = %+v, %v", result, err)
			}
		})
	}
}

func TestTimeProgramWriteRefusesASlotTheProgramCannotTake(t *testing.T) {
	warm := programSlot(1, 0, 2, 0, 20)
	plain := programSlot(1, 0, 2, 0)
	for _, tc := range []struct {
		name, frames, want string
		write              timeProgramWrite
		slot               vaillantTimeProgramSlot
	}{
		{"cooling without a temperature", "a30001", "slot 0: temperature_c is required for cooling", zoneProgramWrite("cooling", 0), plain},
		{"circulation with a temperature", "a3ff03", "slot 0: the circulation program has no temperature_c", circulationProgramWrite, warm},
		{"silent with a temperature", "a3ff04", "slot 0: the silent program has no temperature_c", silentProgramWrite, warm},
		{"no kind", "", "kind must be heating or cooling", zoneProgramWrite("", 0), warm},
		{"a kind of another method", "", "kind must be heating or cooling", zoneProgramWrite("silent", 0), warm},
		{"cooling of a fourth zone", "", "zone must be 0-2", zoneProgramWrite("cooling", 3), warm},
	} {
		t.Run(tc.name, func(t *testing.T) {
			controller := newWrittenProgramController()
			ctx, poller := controller.poller(t)
			result, err := tc.write(ctx, poller, 0, []vaillantTimeProgramSlot{tc.slot})
			if err != nil || result.Success || result.Error != tc.want {
				t.Fatalf("write = %+v, %v, want %q", result, err, tc.want)
			}
			if got := controller.requests(); got != tc.frames {
				t.Errorf("sent %q, want %q", got, tc.frames)
			}
		})
	}
}

func TestTimeProgramWriteUsesOnlyReportedCoolingBounds(t *testing.T) {
	for _, tc := range []struct {
		name                string
		minimum, maximum    byte
		temperature         float64
		wantError, wantWire string
	}{
		{"no upper bound", 5, 0xff, 31, "", "a30001 a60001000001010002003601 a30001 a40001 a500010000"},
		{"no lower bound", 0xff, 30, 4, "", "a30001 a60001000001010002002800 a30001 a40001 a500010000"},
		{"both bounds", 5, 30, 31, "slot 0: temperature_c 31.0 out of range [5, 30]", "a30001"},
		{"only upper bound", 0xff, 30, 31, "slot 0: temperature_c 31.0 exceeds maximum 30", "a30001"},
		{"only lower bound", 5, 0xff, 4, "slot 0: temperature_c 4.0 below minimum 5", "a30001"},
		{"no bound, lowest setpoint", 0xff, 0xff, 0, "", "a30001 a60001000001010002000000 a30001 a40001 a500010000"},
		{"no bound, highest setpoint", 0xff, 0xff, 6553.4, "", "a30001 a6000100000101000200feff a30001 a40001 a500010000"},
		{"no bound, negative", 0xff, 0xff, -5, "slot 0: temperature_c -5.0 cannot be written as a setpoint", "a30001"},
		{"no bound, one step below zero", 0xff, 0xff, -0.1, "slot 0: temperature_c -0.1 cannot be written as a setpoint", "a30001"},
		{"no bound, the no-temperature value", 0xff, 0xff, 6553.5, "slot 0: temperature_c 6553.5 cannot be written as a setpoint", "a30001"},
		{"no bound, above the field", 0xff, 0xff, 6580, "slot 0: temperature_c 6580.0 cannot be written as a setpoint", "a30001"},
		{"no bound, not a number", 0xff, 0xff, math.NaN(), "slot 0: temperature_c NaN cannot be written as a setpoint", "a30001"},
		{"no lower bound, negative", 0xff, 30, -5, "slot 0: temperature_c -5.0 cannot be written as a setpoint", "a30001"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			controller := newWrittenProgramController()
			controller.configReply = []byte{0, 3, 10, 10, 1, 1, tc.minimum, tc.maximum, 0}
			ctx, poller := controller.poller(t)
			result, err := poller.SetZoneTimeProgram(ctx, "cooling", 0, 0, []vaillantTimeProgramSlot{programSlot(1, 0, 2, 0, tc.temperature)})
			if err != nil || result == nil || result.Success != (tc.wantError == "") || result.Error != tc.wantError {
				t.Fatalf("write = %+v, %v, want %q", result, err, tc.wantError)
			}
			if got := controller.requests(); got != tc.wantWire {
				t.Errorf("sent %q, want %q", got, tc.wantWire)
			}
		})
	}
}

func TestTimeProgramWriteDistinguishesUnavailableFromTruncatedSuccess(t *testing.T) {
	const unavailable = "circulation time program is not available"
	for _, tc := range []struct {
		name       string
		readback   byte
		reply      byte
		wantError  string
		wantWrites int
	}{
		{"initial A3 unavailable", 0, 3, unavailable, 0},
		{"initial A3 truncated success", 0, 0, "unable to read B555 config for circulation", 0},
		{"readback A3 unavailable", 0xa3, 3, unavailable, 1},
		{"readback A3 truncated success", 0xa3, 0, timeProgramUnverified, 1},
		{"readback A4 unavailable", 0xa4, 3, unavailable, 1},
		{"readback A4 truncated success", 0xa4, 0, timeProgramUnverified, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			controller := newWrittenProgramController()
			if tc.readback == 0 {
				controller.configReply = []byte{tc.reply}
			} else {
				controller.alter = func(request, reply []byte) []byte {
					if request[0] == tc.readback {
						return []byte{tc.reply}
					}
					return reply
				}
			}
			ctx, poller := controller.poller(t)
			result, err := poller.SetCirculationTimeProgram(ctx, 0, []vaillantTimeProgramSlot{programSlot(1, 0, 2, 0)})
			if err != nil || result == nil || result.Success || result.Error != tc.wantError || len(result.SlotResults) != tc.wantWrites {
				t.Fatalf("write = %+v, %v, want %q with %d slot results", result, err, tc.wantError, tc.wantWrites)
			}
			if tc.wantWrites == 0 && controller.requests() != "a3ff03" {
				t.Errorf("sent %q, want just the configuration read", controller.requests())
			}
			for _, slot := range result.SlotResults {
				if !slot.Accepted {
					t.Errorf("readback changed the slot result: %+v", slot)
				}
			}
		})
	}
}

func TestTimeProgramWriteKeepsTheLastCompleteWeekday(t *testing.T) {
	controller := newWrittenProgramController()
	controller.alter = func(request, reply []byte) []byte {
		if request[0] == b555OpcodeTimerRead && request[4] == 1 {
			return nil
		}
		return reply
	}
	ctx, poller := controller.poller(t)
	state := newRetainedSemanticState()
	poller.publication = newVaillantSemanticPublication(state, nil, nil)
	poller.publication.publishSchedulePrograms([]vaillantScheduleProgram{{
		Zone: 255, HC: "circulation", SlotsUsed: []int{2, 0, 0, 0, 0, 0, 0},
		Days: []vaillantScheduleDay{{Weekday: "Monday", Slots: []vaillantScheduleTimerSlot{
			{StartHour: 5, EndHour: 7},
			{StartHour: 19, EndHour: 21},
		}}},
	}})
	want := state.Schedules()
	slots := []vaillantTimeProgramSlot{programSlot(6, 0, 8, 0), programSlot(20, 0, 22, 0)}
	result, err := poller.SetCirculationTimeProgram(ctx, 0, slots)
	if err != nil || result == nil || result.Success || result.Error != timeProgramUnverified {
		t.Fatalf("write = %+v, %v, want unverified readback", result, err)
	}
	got := state.Schedules()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("retained weekday = %+v, want %+v", got.Programs[0].Days[0], want.Programs[0].Days[0])
	}
}
