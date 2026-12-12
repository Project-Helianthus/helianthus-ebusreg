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

type scheduledRegisterObservationCase struct {
	name, family, point, channel string
	target                       byte
	selector                     native.RegisterSelector
	request, header, payload     []byte
}

func TestVaillantScheduledRegisterObservations(t *testing.T) {
	boilerSelector := native.RegisterSelector{Primary: 0xb5, Secondary: 9, Opcode: 0x0d, Register: 0x1800}
	controllerSelector := native.RegisterSelector{Primary: 0xb5, Secondary: 0x24, Opcode: 2, Group: 2, Instance: 3, Register: 8}
	for _, tc := range []scheduledRegisterObservationCase{
		{"boiler", "", "flow_temperature", "", 0x08, boilerSelector,
			[]byte{0x0d, 0x18, 0}, nil, []byte{0x80, 2}},
		{"controller cached", "controller-720", "circuit_flow_temperature", "3", 0x15, controllerSelector,
			[]byte{2, 0, 2, 3, 8, 0}, []byte{0, 3, 2, 8, 0}, []byte{0, 0, 0x20, 0x42}},
		{"controller live", "controller-700", "circuit_flow_temperature", "3", 0x15, controllerSelector,
			[]byte{2, 0, 2, 3, 8, 0}, []byte{0, 3, 2, 8, 0}, []byte{0, 0, 0x20, 0x42}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newScheduledRegisterObservationFixture(t, tc)
			f.checkAbsent(t, f.point)
			f.checkForegroundAndIdle(t)
			f.checkIsolation(t)
			f.checkRejectedReplies(t)
			f.checkIdentityChanges(t)
		})
	}
}

type scheduledRegisterObservationFixture struct {
	tc                      scheduledRegisterObservationCase
	ctx                     context.Context
	poller                  *vaillantSemanticPoller
	now, received           time.Time
	identity                registry.DeviceInfo
	device                  NativeDevice
	member                  native.RetainedPointMember
	namespace               sweepTestNamespace
	filter                  json.RawMessage
	point                   semdriver.ObservedReader
	reply                   func(context.Context, protocol.Frame) (*protocol.Frame, error)
	acquisitions, unrelated int
}

func newScheduledRegisterObservationFixture(t *testing.T, tc scheduledRegisterObservationCase) *scheduledRegisterObservationFixture {
	t.Helper()
	f := &scheduledRegisterObservationFixture{
		tc: tc, ctx: context.Background(), now: time.Unix(100, 0),
		identity: registry.DeviceInfo{Address: tc.target, Manufacturer: "Vaillant", SerialNumber: "test-identity"},
	}
	p := &vaillantSemanticPoller{
		tasks: newSemanticTaskScheduler(), scheduler: engine.NewSemanticReadScheduler(),
		source: 0x31, nowFn: func() time.Time { return f.now },
		pauseFn: func(_ context.Context, delay time.Duration) bool {
			if delay == 25*time.Millisecond {
				f.now = f.now.Add(delay)
			}
			return true
		},
	}
	f.poller = p
	switch tc.family {
	case "":
		f.identity.DeviceID, p.boilerAddress = "BAI00", tc.target
	case "controller-720":
		f.identity.DeviceID, p.controller = "72000", tc.target
	case "controller-700":
		f.identity.DeviceID, p.controller = "70000", tc.target
	}
	p.circuits = map[byte]*vaillantCircuitSnapshot{3: {Active: true}, 4: {Active: false}}
	p.reg = newTestRegistry(f.identity)
	p.scheduler.SetClock(p.now)
	p.registerNativeDevice = func(current NativeDevice) error { f.device = current; return nil }
	f.publish()
	f.bindReaders(t)

	f.reply = f.successfulReply
	p.sendFrameFn = func(ctx context.Context, request protocol.Frame) (*protocol.Frame, error) {
		if request.Target == tc.target && request.Primary == tc.selector.Primary &&
			request.Secondary == tc.selector.Secondary && bytes.Equal(request.Data, tc.request) {
			f.acquisitions++
			return f.reply(ctx, request)
		}
		f.unrelated++
		if request.Secondary == 0x24 && len(request.Data) == 6 &&
			request.Data[0] == 2 && request.Data[2] == 2 && request.Data[3] == 4 {
			t.Fatal("idle requested an absent circuit")
		}
		return nil, errors.New("synthetic unrelated register unavailable")
	}
	return f
}

func (f *scheduledRegisterObservationFixture) publish() {
	draft := f.poller.thermalDraftLocked()
	f.poller.registerNativeDevices(draft, f.poller.thermalStatement(draft))
}

func (f *scheduledRegisterObservationFixture) bindReaders(t *testing.T) {
	t.Helper()
	tc, device := f.tc, f.device
	if device.PointSample == nil || device.PointFamily != tc.family {
		t.Fatalf("registered family = %q, want %q with a sample reader", device.PointFamily, tc.family)
	}
	for _, candidate := range native.RetainedPointMembers(device.PointClass, device.PointFamily, "ebusreg") {
		if candidate.Read.Selector == tc.selector {
			f.member = candidate
			break
		}
	}
	if spec := f.member.Spec; string(spec.Local) != tc.point || spec.Channel != tc.channel || spec.Units != "unit.celsius" {
		t.Fatalf("point spec = %+v", spec)
	}
	if err := native.DeclareScopedRetainedRegisters(&f.namespace, semdriver.NodeRef{}, "ebusreg", device.Registers, device.Now); err != nil {
		t.Fatal(err)
	}
	filter, err := json.Marshal(map[string]any{"name": tc.point, "group": tc.selector.Group, "instance": tc.selector.Instance})
	if err != nil {
		t.Fatal(err)
	}
	f.filter = filter
	f.point = f.member.Reader(device.PointSample, device.Now)
}

func (f *scheduledRegisterObservationFixture) successfulReply(context.Context, protocol.Frame) (*protocol.Frame, error) {
	return &protocol.Frame{Data: append(bytes.Clone(f.tc.header), f.tc.payload...)}, nil
}

func (f *scheduledRegisterObservationFixture) read(force bool) ([]byte, bool) {
	p, tc := f.poller, f.tc
	key := tc.selector
	if tc.family == "" {
		if force {
			return p.readB509ValueLive(f.ctx, tc.target, key.Register)
		}
		return p.readB509Value(f.ctx, tc.target, key.Register)
	}
	if force || tc.name == "controller live" {
		return p.readB524ValueLive(f.ctx, key.Opcode, key.Group, key.Instance, key.Register)
	}
	return p.readB524Value(f.ctx, key.Opcode, key.Group, key.Instance, key.Register)
}

func (f *scheduledRegisterObservationFixture) checkAbsent(t *testing.T, reader semdriver.ObservedReader) {
	t.Helper()
	got, err := reader(f.ctx)
	if err != nil || !got.Absent || got.Age != nil || got.ReceivedAt != nil || got.Encoded != nil {
		t.Fatalf("expected absent point, got %+v, %v", got, err)
	}
}

func (f *scheduledRegisterObservationFixture) checkRetained(t *testing.T, fresh bool) {
	t.Helper()
	tc, received, now := f.tc, f.received, f.now
	payload, err := f.namespace.method(f.ctx, f.filter)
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
	got, err := f.point(f.ctx)
	if err != nil || got.Absent || got.Age == nil || string(*got.Age) != strconv.FormatInt(int64(now.Sub(received)), 10) ||
		got.ReceivedAt == nil || string(got.ReceivedAt.UnixNanoseconds) != strconv.FormatInt(received.UnixNano(), 10) {
		t.Fatalf("point receipt and age = %+v, %v", got, err)
	}
	if fresh && (got.Freshness != semreg.FreshnessFresh || string(got.Encoded) != "40") ||
		!fresh && (got.Freshness != semreg.FreshnessStale || got.Encoded != nil) {
		t.Fatalf("point freshness = %s, value = %s", got.Freshness, got.Encoded)
	}
}

func (f *scheduledRegisterObservationFixture) checkForegroundAndIdle(t *testing.T) {
	t.Helper()
	f.received = f.now
	if raw, ok := f.read(false); !ok || !bytes.Equal(raw, f.tc.payload) {
		t.Fatalf("foreground read = %x, %v", raw, ok)
	}
	f.now = f.received.Add(time.Second)
	f.poller.pollSchedule().idle(f.ctx)
	if f.acquisitions != 1 || f.unrelated == 0 {
		t.Fatalf("foreground acquisitions = %d, unrelated idle attempts = %d", f.acquisitions, f.unrelated)
	}
	for range 2 {
		f.checkRetained(t, true)
	}
	if f.tc.name != "controller live" {
		if raw, ok := f.read(false); !ok || !bytes.Equal(raw, f.tc.payload) {
			t.Fatalf("cached read = %x, %v", raw, ok)
		}
		f.checkRetained(t, true)
	}
}

func (f *scheduledRegisterObservationFixture) checkIsolation(t *testing.T) {
	t.Helper()
	for field, vary := range map[string]func(*native.RegisterSelector){
		"primary":   func(key *native.RegisterSelector) { key.Primary ^= 1 },
		"secondary": func(key *native.RegisterSelector) { key.Secondary ^= 1 },
		"opcode":    func(key *native.RegisterSelector) { key.Opcode ^= 1 },
		"group":     func(key *native.RegisterSelector) { key.Group ^= 1 },
		"instance":  func(key *native.RegisterSelector) { key.Instance ^= 1 },
		"register":  func(key *native.RegisterSelector) { key.Register ^= 1 },
	} {
		other := f.tc.selector
		vary(&other)
		if entry, _ := f.device.PointSample(other); !entry.ReceivedAt.IsZero() {
			t.Errorf("changing %s returned the foreground sample", field)
		}
	}
	if other := (&Acquisition{poller: f.poller}).RetainedRegisters(f.tc.target + 1); len(other) != 0 {
		t.Errorf("another target inherited the foreground sample: %+v", other)
	}
	if f.acquisitions != 1 || f.poller.tasks.seq != 0 {
		t.Fatalf("reads produced %d acquisitions and %d queued tasks", f.acquisitions, f.poller.tasks.seq)
	}
}

func (f *scheduledRegisterObservationFixture) checkRejectedReplies(t *testing.T) {
	t.Helper()
	f.now = f.received.Add(time.Hour)
	f.checkRetained(t, false)
	f.reply = func(context.Context, protocol.Frame) (*protocol.Frame, error) {
		return nil, errors.New("synthetic foreground failure")
	}
	f.read(true)
	f.checkRetained(t, false)

	f.reply = func(context.Context, protocol.Frame) (*protocol.Frame, error) {
		if f.tc.family == "" {
			return &protocol.Frame{Data: []byte{0x0d, 0x19, 0, 0x80, 2}}, nil
		}
		mismatch := append(bytes.Clone(f.tc.header), f.tc.payload...)
		mismatch[1]++ // The compatibility reader accepts a one-based echo.
		return &protocol.Frame{Data: mismatch}, nil
	}
	f.read(true)
	f.checkRetained(t, false)
}

func (f *scheduledRegisterObservationFixture) checkIdentityChanges(t *testing.T) {
	t.Helper()
	f.reply = func(ctx context.Context, request protocol.Frame) (*protocol.Frame, error) {
		f.poller.reg.Register(f.identity)
		return f.successfulReply(ctx, request)
	}
	if _, ok := f.read(true); !ok {
		t.Fatal("foreground read failed during a direct identity re-observation")
	}
	f.checkAbsent(t, f.point)
	if entries, err := f.device.Registers(); err != nil || len(entries) != 0 {
		t.Fatalf("re-observed route inherited the in-flight reply: %+v, %v", entries, err)
	}

	old := f.device
	f.reply = func(ctx context.Context, request protocol.Frame) (*protocol.Frame, error) {
		f.identity.SerialNumber = "test-replacement"
		f.poller.reg.Register(f.identity)
		return f.successfulReply(ctx, request)
	}
	if _, ok := f.read(true); !ok {
		t.Fatal("successful wire reply was refused by the foreground reader")
	}
	if _, err := old.Registers(); err == nil {
		t.Fatal("old register route resolved after replacement")
	}
	f.publish()
	f.checkAbsent(t, f.point)
	f.checkAbsent(t, f.member.Reader(f.device.PointSample, f.device.Now))
	if entries, err := f.device.Registers(); err != nil || len(entries) != 0 {
		t.Fatalf("replacement register route = %+v, %v", entries, err)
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
