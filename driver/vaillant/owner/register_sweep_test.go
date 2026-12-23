package owner

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type sweepTestNamespace struct {
	semdriver.NativeRegistry
	method semdriver.NativeMethod
}

func (r *sweepTestNamespace) Method(_ semdriver.NodeRef, _ semdriver.MethodSpec, method semdriver.NativeMethod) error {
	r.method = method
	return nil
}

func TestVaillantRegisterSweepUsesIdleOwnerReadSlots(t *testing.T) {
	for _, tc := range []struct {
		id        string
		ventGroup byte
		ventRegs  []uint16
	}{
		{"70000", 0, []uint16{0x16, 0x42, 0x43, 0xa4}},
		{"BASV2", 9, []uint16{2, 0x0d, 0x0e}},
	} {
		t.Run(tc.id, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			now := time.Unix(100, 0).UTC()
			p := &vaillantSemanticPoller{
				tasks: newSemanticTaskScheduler(), scheduler: engine.NewSemanticReadScheduler(),
				controller: 0x15, source: 0x31,
				reg:      newTestRegistry(registry.DeviceInfo{Address: 0x15, Manufacturer: "Vaillant", DeviceID: tc.id}),
				zones:    map[byte]*vaillantZoneSnapshot{1: {Present: true}, 2: {Present: false}},
				circuits: map[byte]*vaillantCircuitSnapshot{3: {Active: true}, 4: {Active: false}},
				nowFn:    func() time.Time { return now },
				pauseFn:  func(context.Context, time.Duration) bool { return true },
			}
			p.scheduler.SetClock(p.now)
			var order []string
			requests := make(map[native.RegisterSelector]int)
			sends := 0
			firstSweep := true
			p.sendFrameFn = func(_ context.Context, f protocol.Frame) (*protocol.Frame, error) {
				sends++
				if f.Primary != 0xb5 || f.Secondary != 0x24 || len(f.Data) != 6 || f.Data[1] != 0 {
					t.Errorf("unexpected register request: %+v", f)
					return nil, context.Canceled
				}
				op, group, instance := f.Data[0], f.Data[2], f.Data[3]
				register := binary.LittleEndian.Uint16(f.Data[4:])
				key := native.RegisterSelector{Primary: f.Primary, Secondary: f.Secondary, Opcode: op, Group: group, Instance: instance, Register: register}
				requests[key]++
				payload := []byte{0x42}
				if op == 2 && group == 1 && register == 4 {
					order = append(order, "foreground read")
				} else if firstSweep {
					firstSweep = false
					order = append(order, "first idle read")
					p.enqueueTask("foreground-during-sweep", semanticTaskPriorityLow, func(context.Context) {
						order = append(order, "queued foreground")
					})
				} else if len(order) == 3 {
					order = append(order, "resumed idle read")
				}
				if op == 6 && register == 1 {
					payload[0] = 0
					if group == 3 && instance == 5 {
						payload[0] = 1
					}
				}
				if op == 2 && group == 1 && register == 5 {
					payload = []byte{0, 0, 0x48, 0x42}
				}
				if op == 2 && group == 0 && register == 0x3d {
					payload = []byte{50, 0, 0, 0}
				}
				return &protocol.Frame{Data: append([]byte{0, instance, group, byte(register), byte(register >> 8)}, payload...)}, nil
			}
			schedule := p.pollSchedule()
			schedule.initial = []semanticPollTask{{key: "foreground", priority: semanticTaskPriorityLow, refresh: func(ctx context.Context) {
				p.readB524Value(ctx, 2, 1, 0, 4)
			}}}
			schedule.recurring = nil
			schedule.adapter = nil
			idle := schedule.idle
			if idle == nil {
				t.Fatal("owner schedule has no idle register sweep")
			}
			schedule.idle = func(ctx context.Context) {
				idle(ctx)
				if p.tasks.idleAvailable(ctx) {
					cancel()
				}
			}
			schedule.startPollingLoops(ctx)
			p.tasks.run(ctx)
			if p.registerSweep.attempted != nil {
				t.Fatal("register sweep stopped with no foreground work before completing")
			}

			if got := strings.Join(order, ","); got != "foreground read,first idle read,queued foreground,resumed idle read" {
				t.Fatalf("task order = %q", got)
			}
			if count := requests[native.RegisterSelector{Primary: 0xb5, Secondary: 0x24, Opcode: 2, Group: 1, Register: 4}]; count != 1 {
				t.Fatalf("owned foreground selector sent %d times", count)
			}
			var zone, circuit bool
			for key := range requests {
				if key.Opcode != 2 {
					continue
				}
				switch key.Group {
				case 2:
					circuit = true
					if key.Instance != 3 {
						t.Errorf("requested absent circuit %d", key.Instance)
					}
				case 3:
					zone = true
					if key.Instance != 1 {
						t.Errorf("requested absent zone %d", key.Instance)
					}
				}
			}
			if requests[native.RegisterSelector{Primary: 0xb5, Secondary: 0x24, Opcode: 2, Group: 0x0a, Instance: 10, Register: 1}] != 1 {
				t.Error("missing documented local-parameter selector")
			}
			if !zone || !circuit {
				t.Fatal("a present circuit or zone was omitted")
			}
			for _, reg := range tc.ventRegs {
				key := native.RegisterSelector{Primary: 0xb5, Secondary: 0x24, Opcode: 2, Group: tc.ventGroup, Instance: 5, Register: reg}
				if requests[key] != 1 {
					t.Errorf("ventilation selector %+v sent %d times", key, requests[key])
				}
			}
			a := &Acquisition{poller: p}
			reg := &sweepTestNamespace{}
			err := native.DeclareScopedRetainedRegisters(reg, semdriver.NodeRef{}, "device",
				func() ([]native.RetainedRegister, error) { return a.RetainedRegisters(0x15), nil }, func() time.Time { return now.Add(time.Second) })
			if err != nil {
				t.Fatal(err)
			}
			before := sends
			result, err := reg.method(context.Background(), []byte(`{"group":1,"instance":0}`))
			var observations []struct {
				native.RetainedRegister
				Age   time.Duration `json:"age_ns"`
				Error string        `json:"decode_error"`
			}
			if err != nil || json.Unmarshal(result, &observations) != nil {
				t.Fatalf("retained namespace: %s, %v", result, err)
			}
			var good, wrongWidth bool
			for i, entry := range observations {
				if entry.Selector.Group != 1 || entry.Selector.Instance != 0 ||
					!entry.ReceivedAt.Equal(now) || entry.Age != time.Second ||
					(i > 0 && entry.Selector.Register <= observations[i-1].Selector.Register) {
					t.Fatalf("unexpected observation %+v", entry)
				}
				if entry.Selector.Register == 5 {
					good = entry.Native != nil && entry.Native.Native == "50" && entry.SI != nil && entry.SI.SI == "323.15"
				}
				if entry.Error != "" && entry.Native == nil && bytes.Equal(entry.Raw, []byte{0x42}) {
					wrongWidth = true
				}
			}
			if !good || !wrongWidth || sends != before {
				t.Fatalf("namespace good=%t wrongWidth=%t, requests %d -> %d", good, wrongWidth, before, sends)
			}
			var solar bool
			for _, direction := range retainedEnergyDirections(p) {
				if direction.Source == "solar" {
					solar = direction.ValueKWh != nil && *direction.ValueKWh == 50 && direction.Period == "all" &&
						direction.Usage == "yield" && direction.Freshness != "" && direction.ObservedAt == now.Format(time.RFC3339Nano)
				}
			}
			if !solar {
				t.Fatalf("the existing energy view omitted the acquired sweep direction: %+v", retainedEnergyDirections(p))
			}
		})
	}
}

func TestVaillantControllerCodebookFamilyUsesBusIdentity(t *testing.T) {
	for id, want := range map[string]string{
		"70000": "controller-700", "B7V00": "controller-700", "72000": "controller-720",
		"BASV2": "controller-720", "CTLV2": "controller-720", "BASS2": "controller-720", "Unknown": "unknown",
	} {
		p := &vaillantSemanticPoller{controller: 0x15, reg: newTestRegistry(registry.DeviceInfo{Address: 0x15, DeviceID: id})}
		identity, _ := p.controllerIdentity()
		if got := controllerCodebookFamily(identity); got != want {
			t.Errorf("bus identity %q family = %q, want %q", id, got, want)
		}
	}
}

func TestVaillantControllerCodebookFamilyUsesExactProductNumber(t *testing.T) {
	device := registry.DeviceEntrySnapshot{
		DeviceID: "CTLX0", Manufacturer: "Vaillant", SoftwareVersion: "0127", HardwareVersion: "0404",
	}
	if got := controllerCodebookFamily(device); got != "controller-720" {
		t.Fatalf("declared controller family = %q", got)
	}
	device.HardwareVersion = "9601"
	if got := controllerCodebookFamily(device); got != "ctlx0" {
		t.Fatalf("unlisted product borrowed a controller family: %q", got)
	}
}

func TestVaillantRegisterSweepLeavesBusyReadAlone(t *testing.T) {
	p := &vaillantSemanticPoller{tasks: newSemanticTaskScheduler(), scheduler: engine.NewSemanticReadScheduler(), controller: 0x15}
	p.sendFrameFn = func(context.Context, protocol.Frame) (*protocol.Frame, error) {
		t.Fatal("sweep sent a request while foreground transport was busy")
		return nil, nil
	}
	p.readMu.Lock()
	defer p.readMu.Unlock()
	p.sweepRegisters(context.Background())
	if len(p.registerSweep.attempted) != 0 || len(p.registerSweep.snapshot(0x15)) != 0 {
		t.Fatal("busy register was marked attempted or retained")
	}
}

func TestVaillantRegisterSweepUsesHeatPumpIdentityWithoutController(t *testing.T) {
	for _, tc := range []struct {
		deviceID string
		opcode   byte
		width    int
	}{{"EHP00", 0x0d, 3}, {"HMU00", 0x54, 5}} {
		t.Run(tc.deviceID, func(t *testing.T) {
			p := &vaillantSemanticPoller{
				tasks: newSemanticTaskScheduler(), scheduler: engine.NewSemanticReadScheduler(),
				source: 0x31,
				reg:    newTestRegistry(registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant", DeviceID: tc.deviceID}),
			}
			count := 0
			p.sendFrameFn = func(_ context.Context, frame protocol.Frame) (*protocol.Frame, error) {
				count++
				if frame.Target != 0x08 || frame.Primary != 0xb5 || frame.Secondary != 9 ||
					len(frame.Data) != tc.width || frame.Data[0] != tc.opcode {
					t.Fatalf("heat-pump selector = %+v", frame)
				}
				if tc.opcode == 0x54 {
					return &protocol.Frame{Data: []byte{2, 1, frame.Data[3], frame.Data[4], 0x42}}, nil
				}
				return &protocol.Frame{Data: []byte{frame.Data[1], frame.Data[2], 0x42}}, nil
			}
			p.sweepRegisters(context.Background())
			entries := p.registerSweep.snapshot(0x08)
			if count == 0 || len(entries) != count || !bytes.Equal(entries[0].Raw, []byte{0x42}) {
				t.Fatalf("heat-pump requests=%d, entries=%d", count, len(entries))
			}
		})
	}
}

func TestVaillantPublishedCodebookKeepsRegisteredIdentity(t *testing.T) {
	p := &vaillantSemanticPoller{controller: 0x15, reg: newTestRegistry(registry.DeviceInfo{Address: 0x15, DeviceID: "BASV2"})}
	if got := p.codebookFamily(); got != "basv2" {
		t.Fatalf("published catalogue lookup = %q, want basv2", got)
	}
}

func TestVaillantRegisterSweepReadsIdentifiedFunctionModules(t *testing.T) {
	now := time.Unix(100, 0)
	p := &vaillantSemanticPoller{
		tasks: newSemanticTaskScheduler(), scheduler: engine.NewSemanticReadScheduler(), source: 0x31,
		configInterval: time.Minute,
		reg: newTestRegistry(
			registry.DeviceInfo{Address: 0x52, Manufacturer: "Vaillant", DeviceID: "VR_70"},
			registry.DeviceInfo{Address: 0x26, Manufacturer: "Vaillant", DeviceID: "VR_71"},
			registry.DeviceInfo{Address: 0x27, Manufacturer: "Vaillant", DeviceID: "VR66"},
		),
		nowFn: func() time.Time { return now },
	}
	raw := []byte{0xc9, 0x21, 7, 0, 0x80, 0x10, 0, 0xf0, 0xff, 0, 0, 0, 0, 0, 0xff, 0, 0}
	want := map[byte][]byte{0x52: {3}, 0x26: {6, 7}}
	got := make(map[byte][]byte)
	p.sendFrameFn = func(_ context.Context, frame protocol.Frame) (*protocol.Frame, error) {
		if frame.Primary != 0xb5 || frame.Secondary != 0x23 || frame.Source != 0x31 || len(frame.Data) != 1 {
			t.Fatalf("unexpected function module read: %+v", frame)
		}
		got[frame.Target] = append(got[frame.Target], frame.Data[0])
		return &protocol.Frame{Data: raw}, nil
	}
	p.sweepRegisters(context.Background())
	p.sweepRegisters(context.Background())
	if len(got) != len(want) {
		t.Fatalf("targets and requests = %x, want %x", got, want)
	}
	for target, operations := range want {
		if !bytes.Equal(got[target], operations) {
			t.Fatalf("target %02x operations = %x, want %x", target, got[target], operations)
		}
		entries := p.registerSweep.snapshot(target)
		if len(entries) != len(operations) {
			t.Fatalf("target %02x retained = %+v", target, entries)
		}
		for index, entry := range entries {
			if entry.Selector != (native.RegisterSelector{Primary: 0xb5, Secondary: 0x23, Opcode: operations[index]}) ||
				!bytes.Equal(entry.Raw, raw) || entry.Level != "Hypothesis" || !entry.ReceivedAt.Equal(now) ||
				entry.DecodeError != nil || !bytes.Contains(entry.Catalogue, []byte(`"status-zero-valid"`)) {
				t.Fatalf("unexpected module entry: %+v", entry)
			}
		}
	}
}

func TestVaillantOwnerSchedulesNativeHeatPumpReads(t *testing.T) {
	now := time.Unix(100, 0)
	for _, id := range []string{"HMU00", "BAI00"} {
		t.Run(id, func(t *testing.T) {
			p := &vaillantSemanticPoller{
				source: 0x31, stateInterval: 30 * time.Second,
				reg:   newTestRegistry(registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant", DeviceID: id}),
				nowFn: func() time.Time { return now },
			}
			var frames []protocol.Frame
			p.sendFrameFn = func(_ context.Context, frame protocol.Frame) (*protocol.Frame, error) {
				frames = append(frames, frame)
				return &protocol.Frame{Data: []byte{0x80}}, nil
			}
			want := []struct {
				key       semanticTaskKey
				interval  time.Duration
				secondary byte
				payload   []byte
			}{
				{"refresh_native_heat_pump_hydraulics", 30 * time.Second, 0x12, []byte{0x13, 0}},
				{"refresh_native_heat_pump_load", 5 * time.Second, 7, []byte{9, 0x31}},
				{"refresh_native_heat_pump_status", 60 * time.Second, 7, []byte{9, 0}},
			}
			schedule := p.pollSchedule()
			for i, item := range want {
				var found bool
				for _, task := range schedule.recurring {
					if task.key != item.key {
						continue
					}
					found = true
					if task.interval != item.interval {
						t.Fatalf("interval for %s = %s, want %s", item.key, task.interval, item.interval)
					}
					task.refresh(context.Background())
				}
				if !found {
					t.Fatalf("no scheduled read for %s", item.key)
				}
				if id == "BAI00" {
					if len(frames) != 0 {
						t.Fatalf("boiler received heat-pump request: %+v", frames)
					}
					continue
				}
				if len(frames) != i+1 {
					t.Fatalf("requests = %+v, expected %d", frames, i+1)
				}
				frame := frames[i]
				if frame.Source != 0x31 || frame.Target != 0x08 || frame.Primary != 0xb5 ||
					frame.Secondary != item.secondary || !bytes.Equal(frame.Data, item.payload) {
					t.Fatalf("request = %+v, want secondary %02x data %x", frame, item.secondary, item.payload)
				}
			}
			if id == "HMU00" {
				entries := p.registerSweep.snapshot(0x08)
				if len(entries) != 3 || !entries[2].ReceivedAt.Equal(now) || !bytes.Equal(entries[2].Raw, []byte{0x80}) ||
					!bytes.Contains(entries[1].Catalogue, []byte(`"percent":-64`)) {
					t.Fatalf("retained heat-pump service replies: %+v", entries)
				}
			}
		})
	}
}
