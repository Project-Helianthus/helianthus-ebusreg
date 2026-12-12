package owner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestVaillantScheduledRegisterObservations(t *testing.T) {
	boilerSelector := native.RegisterSelector{Primary: 0xb5, Secondary: 9, Opcode: 0x0d, Register: 0x1800}
	controllerSelector := native.RegisterSelector{Primary: 0xb5, Secondary: 0x24, Opcode: 2, Group: 2, Instance: 3, Register: 8}
	for _, tc := range []struct {
		name, family, point, channel string
		target                       byte
		selector                     native.RegisterSelector
		request, header, payload     []byte
	}{
		{"boiler", "", "flow_temperature", "", 0x08, boilerSelector,
			[]byte{0x0d, 0x18, 0}, nil, []byte{0x80, 2}},
		{"controller cached", "controller-720", "circuit_flow_temperature", "3", 0x15, controllerSelector,
			[]byte{2, 0, 2, 3, 8, 0}, []byte{0, 3, 2, 8, 0}, []byte{0, 0, 0x20, 0x42}},
		{"controller live", "controller-700", "circuit_flow_temperature", "3", 0x15, controllerSelector,
			[]byte{2, 0, 2, 3, 8, 0}, []byte{0, 3, 2, 8, 0}, []byte{0, 0, 0x20, 0x42}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			now := time.Unix(100, 0)
			identity := registry.DeviceInfo{Address: tc.target, Manufacturer: "Vaillant", SerialNumber: "test-identity"}
			p := &vaillantSemanticPoller{
				tasks: newSemanticTaskScheduler(), scheduler: engine.NewSemanticReadScheduler(),
				source: 0x31, nowFn: func() time.Time { return now },
				pauseFn: func(_ context.Context, delay time.Duration) bool {
					if delay == 25*time.Millisecond {
						now = now.Add(delay)
					}
					return true
				},
			}
			switch tc.family {
			case "":
				identity.DeviceID, p.boilerAddress = "BAI00", tc.target
			case "controller-720":
				identity.DeviceID, p.controller = "72000", tc.target
			case "controller-700":
				identity.DeviceID, p.controller = "70000", tc.target
			}
			p.circuits = map[byte]*vaillantCircuitSnapshot{3: {Active: true}, 4: {Active: false}}
			p.reg = newTestRegistry(identity)
			p.scheduler.SetClock(p.now)
			var device NativeDevice
			p.registerNativeDevice = func(current NativeDevice) error { device = current; return nil }
			publish := func() {
				draft := p.thermalDraftLocked()
				p.registerNativeDevices(draft, p.thermalStatement(draft))
			}
			publish()
			if device.PointSample == nil || device.PointFamily != tc.family {
				t.Fatalf("registered family = %q, want %q with a sample reader", device.PointFamily, tc.family)
			}
			var member native.RetainedPointMember
			for _, candidate := range native.RetainedPointMembers(device.PointClass, device.PointFamily, "ebusreg") {
				if candidate.Read.Selector == tc.selector {
					member = candidate
					break
				}
			}
			if string(member.Spec.Local) != tc.point || member.Spec.Channel != tc.channel || member.Spec.Units != "unit.celsius" {
				t.Fatalf("point spec = %+v", member.Spec)
			}
			ns := &sweepTestNamespace{}
			if err := native.DeclareScopedRetainedRegisters(ns, semdriver.NodeRef{}, "ebusreg", device.Registers, device.Now); err != nil {
				t.Fatal(err)
			}
			filter, err := json.Marshal(map[string]any{"name": tc.point, "group": tc.selector.Group, "instance": tc.selector.Instance})
			if err != nil {
				t.Fatal(err)
			}
			point := member.Reader(device.PointSample, device.Now)
			checkAbsent := func(reader semdriver.ObservedReader) {
				t.Helper()
				got, err := reader(ctx)
				if err != nil || !got.Absent || got.Age != nil || got.ReceivedAt != nil || got.Encoded != nil {
					t.Fatalf("expected absent point, got %+v, %v", got, err)
				}
			}
			checkAbsent(point)

			reply := func(context.Context, protocol.Frame) (*protocol.Frame, error) {
				return &protocol.Frame{Data: append(bytes.Clone(tc.header), tc.payload...)}, nil
			}
			acquisitions, unrelated := 0, 0
			p.sendFrameFn = func(ctx context.Context, request protocol.Frame) (*protocol.Frame, error) {
				if request.Target == tc.target && request.Primary == tc.selector.Primary &&
					request.Secondary == tc.selector.Secondary && bytes.Equal(request.Data, tc.request) {
					acquisitions++
					return reply(ctx, request)
				}
				unrelated++
				if request.Secondary == 0x24 && len(request.Data) == 6 &&
					request.Data[0] == 2 && request.Data[2] == 2 && request.Data[3] == 4 {
					t.Fatal("idle requested an absent circuit")
				}
				return nil, errors.New("synthetic unrelated register unavailable")
			}
			read := func(force bool) ([]byte, bool) {
				key := tc.selector
				if tc.family == "" {
					if force {
						return p.readB509ValueLive(ctx, tc.target, key.Register)
					}
					return p.readB509Value(ctx, tc.target, key.Register)
				}
				if force || tc.name == "controller live" {
					return p.readB524ValueLive(ctx, key.Opcode, key.Group, key.Instance, key.Register)
				}
				return p.readB524Value(ctx, key.Opcode, key.Group, key.Instance, key.Register)
			}
			received := now
			if raw, ok := read(false); !ok || !bytes.Equal(raw, tc.payload) {
				t.Fatalf("foreground read = %x, %v", raw, ok)
			}
			now = received.Add(time.Second)
			p.pollSchedule().idle(ctx)
			if acquisitions != 1 || unrelated == 0 {
				t.Fatalf("foreground acquisitions = %d, unrelated idle attempts = %d", acquisitions, unrelated)
			}
			checkRetained := func(fresh bool) {
				t.Helper()
				payload, err := ns.method(ctx, filter)
				if err != nil {
					t.Fatal(err)
				}
				var entries []struct {
					native.RetainedRegister
					Age time.Duration `json:"age_ns"`
				}
				if err := json.Unmarshal(payload, &entries); err != nil {
					t.Fatal(err)
				}
				if len(entries) != 1 {
					t.Fatalf("retained method returned %d observations for scheduled selector", len(entries))
				}
				entry := entries[0]
				if entry.Selector != tc.selector || !entry.ReceivedAt.Equal(received) || entry.Age != now.Sub(received) ||
					!bytes.Equal(entry.Raw, tc.payload) || entry.Native == nil || entry.Native.Native != "40" || entry.Native.NativeUnit != "°C" {
					t.Fatalf("retained register = %+v, native = %+v", entry, entry.Native)
				}
				got, err := point(ctx)
				if err != nil || got.Absent || got.Age == nil || string(*got.Age) != strconv.FormatInt(int64(now.Sub(received)), 10) ||
					got.ReceivedAt == nil || string(got.ReceivedAt.UnixNanoseconds) != strconv.FormatInt(received.UnixNano(), 10) {
					t.Fatalf("point receipt and age = %+v, %v", got, err)
				}
				if fresh && (got.Freshness != semreg.FreshnessFresh || string(got.Encoded) != "40") ||
					!fresh && (got.Freshness != semreg.FreshnessStale || got.Encoded != nil) {
					t.Fatalf("point freshness = %s, value = %s", got.Freshness, got.Encoded)
				}
			}
			for range 2 {
				checkRetained(true)
			}
			if tc.name != "controller live" {
				if raw, ok := read(false); !ok || !bytes.Equal(raw, tc.payload) {
					t.Fatalf("cached read = %x, %v", raw, ok)
				}
				checkRetained(true)
			}
			for field, vary := range map[string]func(*native.RegisterSelector){
				"primary":   func(key *native.RegisterSelector) { key.Primary ^= 1 },
				"secondary": func(key *native.RegisterSelector) { key.Secondary ^= 1 },
				"opcode":    func(key *native.RegisterSelector) { key.Opcode ^= 1 },
				"group":     func(key *native.RegisterSelector) { key.Group ^= 1 },
				"instance":  func(key *native.RegisterSelector) { key.Instance ^= 1 },
				"register":  func(key *native.RegisterSelector) { key.Register ^= 1 },
			} {
				other := tc.selector
				vary(&other)
				if entry, _ := device.PointSample(other); !entry.ReceivedAt.IsZero() {
					t.Errorf("changing %s returned the foreground sample", field)
				}
			}
			if other := (&Acquisition{poller: p}).RetainedRegisters(tc.target + 1); len(other) != 0 {
				t.Errorf("another target inherited the foreground sample: %+v", other)
			}
			if acquisitions != 1 || p.tasks.seq != 0 {
				t.Fatalf("reads produced %d acquisitions and %d queued tasks", acquisitions, p.tasks.seq)
			}

			now = received.Add(time.Hour)
			checkRetained(false)
			reply = func(context.Context, protocol.Frame) (*protocol.Frame, error) {
				return nil, errors.New("synthetic foreground failure")
			}
			read(true)
			checkRetained(false)

			reply = func(context.Context, protocol.Frame) (*protocol.Frame, error) {
				if tc.family == "" {
					return &protocol.Frame{Data: []byte{0x0d, 0x19, 0, 0x80, 2}}, nil
				}
				mismatch := append(bytes.Clone(tc.header), tc.payload...)
				mismatch[1]++ // The compatibility reader accepts a one-based echo.
				return &protocol.Frame{Data: mismatch}, nil
			}
			read(true)
			checkRetained(false)

			reply = func(ctx context.Context, request protocol.Frame) (*protocol.Frame, error) {
				p.reg.Register(identity)
				return &protocol.Frame{Data: append(bytes.Clone(tc.header), tc.payload...)}, nil
			}
			if _, ok := read(true); !ok {
				t.Fatal("foreground read failed during a direct identity re-observation")
			}
			checkAbsent(point)
			if entries, err := device.Registers(); err != nil || len(entries) != 0 {
				t.Fatalf("re-observed route inherited the in-flight reply: %+v, %v", entries, err)
			}

			old := device
			reply = func(context.Context, protocol.Frame) (*protocol.Frame, error) {
				identity.SerialNumber = "test-replacement"
				p.reg.Register(identity)
				return &protocol.Frame{Data: append(bytes.Clone(tc.header), tc.payload...)}, nil
			}
			if _, ok := read(true); !ok {
				t.Fatal("successful wire reply was refused by the foreground reader")
			}
			if _, err := old.Registers(); err == nil {
				t.Fatal("old register route resolved after replacement")
			}
			publish()
			checkAbsent(point)
			checkAbsent(member.Reader(device.PointSample, device.Now))
			if entries, err := device.Registers(); err != nil || len(entries) != 0 {
				t.Fatalf("replacement register route = %+v, %v", entries, err)
			}
		})
	}
}

func TestVaillantScheduledRegisterKeepsFamilyWidthCandidate(t *testing.T) {
	key := native.RegisterSelector{Primary: 0xb5, Secondary: 0x24, Opcode: 2, Group: 3, Instance: 1, Register: 0x27}
	for _, tc := range []struct {
		family, identity string
		wantCandidate    bool
	}{
		{"controller-700", "70000", false},
		{"controller-720", "72000", true},
	} {
		t.Run(tc.family, func(t *testing.T) {
			p := &vaillantSemanticPoller{
				controller: 0x15, source: 0x31, scheduler: engine.NewSemanticReadScheduler(),
				reg: newTestRegistry(registry.DeviceInfo{
					Address: 0x15, Manufacturer: "Vaillant", DeviceID: tc.identity, SerialNumber: "test-identity",
				}),
				pauseFn: func(context.Context, time.Duration) bool { return true },
				sendFrameFn: func(context.Context, protocol.Frame) (*protocol.Frame, error) {
					return &protocol.Frame{Data: []byte{0, key.Instance, key.Group, byte(key.Register), 0, 1}}, nil
				},
			}
			if raw, ok := p.readB524Value(context.Background(), key.Opcode, key.Group, key.Instance, key.Register); !ok || !bytes.Equal(raw, []byte{1}) {
				t.Fatalf("foreground compatibility read = %x, %v", raw, ok)
			}
			entries := (&Acquisition{poller: p}).RetainedRegisters(0x15)
			if !tc.wantCandidate {
				if len(entries) != 0 {
					t.Fatalf("unexpected retained width for %s: %+v", tc.family, entries)
				}
				return
			}
			if len(entries) != 1 || entries[0].Selector != key || entries[0].Candidate == nil ||
				entries[0].Candidate.Width != 1 || entries[0].Candidate.Level != "Unknown" ||
				entries[0].SI != nil || !bytes.Equal(entries[0].Raw, []byte{1}) {
				t.Fatalf("retained width candidate = %+v", entries)
			}
		})
	}
}
