package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	buserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

// The unit is synthetic. It stands away from the page's default position and
// reports no manufacturer.
const (
	syntheticBrinkTarget = byte(0x26)
	brinkNode            = "native.brink.address_26"
)

var syntheticBrinkModel = []byte("SYNTHETIC\x00\x00\x00\x00")

// brinkAnswers replies to the documented reads of the synthetic unit.
func brinkAnswers(command []byte) ([]byte, bool) {
	if command[1] != syntheticBrinkTarget || command[2] != 0x40 || command[4] != 1 {
		return nil, false
	}
	switch {
	case command[3] == 0x22 && command[5] == 0x52:
		return syntheticBrinkModel, true
	case command[3] == 0x22 && command[5] == 0x07:
		return []byte{0xc8, 0x00}, true
	case command[3] == 0x50 && command[5] == 0x01:
		return []byte{100, 0, 50, 0, 0x2c, 1, 1, 0, 100, 0}, true
	}
	return nil, false
}

func startBrinkFixture(t *testing.T, devices ...registry.DeviceInfo) *vendorFixture {
	t.Helper()
	f := startVendorFixture(t, nil, devices...)
	f.answer = brinkAnswers
	return f
}

// idlePasses runs the queued tasks and the idle pass until passes send nothing
// more, and returns what was sent. The identity probes of unidentified devices
// are queued in the background, and a queued task ends an idle pass early.
func (f *vendorFixture) idlePasses() []protocol.Frame {
	f.t.Helper()
	var sent []protocol.Frame
	for quiet := 0; quiet < 5; {
		f.step("drain_tasks")
		f.step("idle")
		frames := f.drain()
		if sent = append(sent, frames...); len(frames) == 0 {
			quiet++
			time.Sleep(2 * time.Millisecond)
		} else {
			quiet = 0
		}
	}
	return sent
}

func TestEbusFactoryShowsABrinkUnitThatAnswers(t *testing.T) {
	f := startBrinkFixture(t, registry.DeviceInfo{Address: syntheticBrinkTarget})
	sent := f.idlePasses()
	if got := f.nodes(); !slices.Equal(got, []string{brinkNode}) {
		t.Fatalf("nodes = %v, requests %+v", got, sent)
	}
	reads := make(map[string]int)
	for _, frame := range sent {
		if frame.Target == syntheticBrinkTarget && frame.Primary == 0x40 {
			reads[fmt.Sprintf("%02x%02x/%x", frame.Primary, frame.Secondary, frame.Data)]++
		}
	}
	// Each documented register, parameter and the error history is read once;
	// the recognition read stands for the model name.
	sensors, parameters := 0, 0
	for key, count := range reads {
		if count != 1 {
			t.Fatalf("%s was read %d times", key, count)
		}
		switch {
		case strings.HasPrefix(key, "4022/"):
			sensors++
		case strings.HasPrefix(key, "4050/"):
			parameters++
		}
	}
	if sensors != 89 || parameters != 83 || reads["4090/00"] != 1 || len(reads) != sensors+parameters+1 {
		t.Fatalf("reads: %d registers, %d parameters, %d in all", sensors, parameters, len(reads))
	}
	f.assertObserved(brinkNode, "4022/52", "sensor_status", syntheticBrinkModel, `"model_name"`)
	f.assertObserved(brinkNode, "4022/07", "sensor_status", []byte{0xc8, 0x00}, `"Value":20`)
	f.assertObserved(brinkNode, "4050/01", "parameter_read", []byte{100, 0, 50, 0, 0x2c, 1, 1, 0, 100, 0}, `"Current":100`)

	// The registers are due again after the refresh interval; the unit is not
	// asked who it is a second time.
	f.advance(time.Hour)
	asked := 0
	for _, frame := range f.idlePasses() {
		if frame.Target == syntheticBrinkTarget && frame.Primary == 0x40 && frame.Secondary == 0x22 && frame.Data[0] == 0x52 {
			asked++
		}
	}
	if asked != 1 {
		t.Fatalf("model name reads after the interval = %d", asked)
	}
}

func TestEbusFactoryShowsABrinkUnitThatNamesAnUnknownMaker(t *testing.T) {
	f := startBrinkFixture(t, registry.DeviceInfo{Address: syntheticBrinkTarget, Manufacturer: "0x99"})
	f.idlePasses()
	if got := f.nodes(); !slices.Equal(got, []string{brinkNode}) {
		t.Fatalf("nodes = %v", got)
	}
}

func TestEbusFactoryRecognisesABrinkUnitFromTheBus(t *testing.T) {
	f := startVendorFixture(t, nil)
	exchange := func(target, secondary byte, request, reply []byte) {
		f.stream.exchange(t, protocol.Frame{Source: 0x10, Target: target, Primary: 0x40, Secondary: secondary, Data: request}, reply)
	}
	// Another width, an unlisted register and the error history are no evidence.
	exchange(0x15, 0x22, []byte{0x07}, []byte{1})
	exchange(0x18, 0x22, []byte{0x59}, []byte{1, 0})
	exchange(0x50, 0x90, []byte{0x00}, []byte{1, 2})
	exchange(syntheticBrinkTarget, 0x22, []byte{0x07}, []byte{0xc8, 0x00})
	deadline := time.Now().Add(5 * time.Second)
	for len(f.instance.vendor.identified()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the unit was not recognised")
		}
		time.Sleep(time.Millisecond)
	}
	f.assertObserved(brinkNode, "4022/07", "sensor_status", []byte{0xc8, 0x00}, `"inside_temperature"`)
	if got := f.nodes(); !slices.Equal(got, []string{brinkNode}) {
		t.Fatalf("nodes = %v", got)
	}
}

// write calls one write method of a device node.
func (f *vendorFixture) write(node, method, arguments string) ([]byte, error) {
	f.t.Helper()
	for key, invoke := range f.bound.methods {
		if string(key.Local) == method && strings.HasSuffix(string(key.Node), "/"+node) {
			return invoke(context.Background(), []byte(arguments))
		}
	}
	f.t.Fatalf("no %s on %s", method, node)
	return nil, nil
}

// writeFrames keeps the frames of the four tested writes; other frames are
// those of the scheduler.
func writeFrames(frames []protocol.Frame) []protocol.Frame {
	return slices.DeleteFunc(frames, func(frame protocol.Frame) bool {
		switch uint16(frame.Primary)<<8 | uint16(frame.Secondary) {
		case 0x5023, 0x0700, 0x5001, 0x4080:
			return false
		}
		return true
	})
}

func TestEbusVendorWritesUseTheSourceOfTheCall(t *testing.T) {
	f := startBrinkFixture(t, syntheticWolfBurner, syntheticWRSol, syntheticBurnerControl,
		registry.DeviceInfo{Address: syntheticBrinkTarget})
	f.idlePasses()
	writes := []struct {
		node, method, arguments, refused, frame string
		reply                                   string
	}{
		{wolfNode, "service_parameter_write", `{"id":[132,34,0],"value":80,"trailer":[1,2,3,4]}`,
			`{"id":[132,34,0],"value":301,"trailer":[1,2,3,4]}`, "08 5023 8422500001020304", `"AQ=="`},
		{weishauptNode, "date_time", `{"outdoor_c":10,"seconds":59,"minutes":0,"hours":23,"day":1,"month":1,"weekday":1,"year":25}`,
			`{"outdoor_c":51,"seconds":59,"minutes":0,"hours":23,"day":1,"month":1,"weekday":1,"year":25}`, "fe 0700 000a59002301010125", `null`},
		{kromschroederNode, "memory_write", `{"id":[88,1,4],"value":[7]}`, `{"id":[88,1,4],"value":[1,2,3]}`, "18 5001 58010407", `""`},
		{brinkNode, "parameter_write", `{"id":208,"value":60}`, `{"id":208,"value":255}`, "26 4080 d03c00", `""`},
	}
	for _, source := range []byte{0x31, 0x00, 0x71} {
		if source != 0x31 {
			if err := f.factory.Withdraw(f.instance.key); err != nil {
				t.Fatal(err)
			}
			for _, write := range writes {
				if _, err := f.write(write.node, write.method, write.arguments); err == nil {
					t.Fatalf("%s was accepted without an admitted source", write.method)
				}
			}
			if frames := writeFrames(f.drain()); len(frames) != 0 {
				t.Fatalf("frames without an admitted source: %+v", frames)
			}
			companion, _ := protocol.CompanionOfSource(source)
			if err := f.factory.Admit(f.instance.key, source, companion); err != nil {
				t.Fatal(err)
			}
		}
		for _, write := range writes {
			if _, err := f.write(write.node, write.method, write.refused); err == nil {
				t.Fatalf("%s accepted %s", write.method, write.refused)
			}
			if frames := writeFrames(f.drain()); len(frames) != 0 {
				t.Fatalf("%s sent for a refused call: %+v", write.method, frames)
			}
			reply, err := f.write(write.node, write.method, write.arguments)
			if err != nil {
				t.Fatalf("%s: %v", write.method, err)
			}
			var sent []string
			for _, frame := range writeFrames(f.drain()) {
				if frame.Source != source {
					t.Fatalf("%s sent from %02x, want %02x", write.method, frame.Source, source)
				}
				sent = append(sent, fmt.Sprintf("%02x %02x%02x %x", frame.Target, frame.Primary, frame.Secondary, frame.Data))
			}
			// The reply of the simulated device is returned; a broadcast has none.
			var raw json.RawMessage
			if err := json.Unmarshal(reply, &raw); err != nil || string(raw) != write.reply || !slices.Equal(sent, []string{write.frame}) {
				t.Fatalf("%s sent %v with reply %s, want %s with %s", write.method, sent, reply, write.frame, write.reply)
			}
		}
	}
}

func TestEbusVendorRequestUndelivered(t *testing.T) {
	for _, err := range []error{
		context.Canceled, buserrors.ErrBusCollision, buserrors.ErrQueueFull, buserrors.ErrTransportClosed,
		buserrors.ErrAdapterReset, buserrors.ErrAdapterHostError,
	} {
		if !owner.RequestUndelivered(fmt.Errorf("send: %w", err)) {
			t.Errorf("%v counts as an answer of the device", err)
		}
	}
	for _, err := range []error{
		context.DeadlineExceeded, buserrors.ErrTimeout, buserrors.ErrNACK, buserrors.ErrNoSuchDevice,
		buserrors.ErrCRCMismatch, buserrors.ErrRetryExhausted,
	} {
		if owner.RequestUndelivered(fmt.Errorf("send: %w", err)) {
			t.Errorf("%v does not count as an unanswered request", err)
		}
	}
}

func TestVendorBrinkRecognitionCandidates(t *testing.T) {
	devices := registry.NewDeviceRegistry(nil)
	for address, manufacturer := range map[byte]string{
		// Devices of a known maker, under each form of its name.
		0x15: "Vaillant", 0x08: "0x19", 0x50: "0xC5", 0xf6: "0x10", 0x18: "0x50", 0x25: "0xB5",
		// The initiator face of the device at 0x15, which names no maker.
		0x10: "",
		// Devices of no known maker.
		0x26: "0x99", 0x3c: "",
	} {
		devices.Register(registry.DeviceInfo{Address: address, Manufacturer: manufacturer})
	}
	vendor := newVendorDevices(devices, &factoryDevices{registry: &indexedRegistry{
		instance: "candidates", root: semdriver.NodeRef{Bridge: "test-bridge", ID: "test-root"},
		methods: make(map[semdriver.MemberKey]semdriver.NativeMethod),
	}}, nil)
	if got, want := vendor.unasked(), []byte{0x26, 0x3c}; !bytes.Equal(got, want) {
		t.Fatalf("candidates = %x, want %x", got, want)
	}

	// A request that did not reach the bus is sent again after the interval; a
	// request a device did not answer is not.
	now := time.Date(2040, time.March, 4, 12, 0, 0, 0, time.UTC)
	outcome := map[byte]error{0x26: buserrors.ErrBusCollision, 0x3c: buserrors.ErrTimeout}
	delivered := map[byte]protocol.RequestDelivery{0x26: protocol.RequestNotSent, 0x3c: protocol.RequestSent}
	var asked []byte
	work := owner.IdleWork{
		Now: func() time.Time { return now }, FreshFor: time.Minute,
		Hold: func(_ context.Context, use func()) bool { use(); return true },
		ReadOnce: func(_ context.Context, request func(byte) (protocol.Frame, error)) (protocol.RequestDelivery, *protocol.Frame, error) {
			frame, err := request(0x31)
			if err != nil {
				return protocol.RequestNotSent, nil, err
			}
			asked = append(asked, frame.Target)
			return delivered[frame.Target], nil, outcome[frame.Target]
		},
	}
	for _, step := range []struct {
		advance time.Duration
		want    []byte
	}{{0, []byte{0x26, 0x3c}}, {time.Second, nil}, {time.Minute, []byte{0x26}}} {
		now, asked = now.Add(step.advance), nil
		if !vendor.recognise(context.Background(), work) || !bytes.Equal(asked, step.want) {
			t.Fatalf("asked %x after %s, want %x", asked, step.advance, step.want)
		}
	}
	if found := vendor.identified(); slices.ContainsFunc(found, func(d *vendorDevice) bool { return d.maker == "brink" }) {
		t.Fatalf("a device that did not answer is a Brink unit")
	}
}

// boundedWire is a real bus wire towards a device that never answers. The
// arbitration outcome is set per case.
type boundedWire struct {
	arbitrate func() error
	echo      []byte
	written   atomic.Int32
}

func (w *boundedWire) StartArbitration(byte) error { return w.arbitrate() }
func (w *boundedWire) Close() error                { return nil }
func (w *boundedWire) Write(data []byte) (int, error) {
	w.written.Add(int32(len(data)))
	w.echo = append(w.echo, data...)
	return len(data), nil
}

func (w *boundedWire) ReadByte() (byte, error) {
	if len(w.echo) == 0 {
		time.Sleep(time.Millisecond)
		return protocol.SymbolSyn, nil
	}
	next := w.echo[0]
	w.echo = w.echo[1:]
	return next, nil
}

// The errors are those the bus returns for a request with a deadline: only a
// command that was transmitted counts as a question the device was asked.
func TestVendorBrinkRecognitionOnABoundedBus(t *testing.T) {
	for name, test := range map[string]struct {
		arbitrate func() error
		sent      bool
	}{
		"arbitration is always lost": {arbitrate: func() error { return buserrors.ErrBusCollision }},
		"the grant times out":        {arbitrate: func() error { return fmt.Errorf("grant: %w", buserrors.ErrTimeout) }},
		"the grant outlasts the deadline": {arbitrate: func() error {
			time.Sleep(100 * time.Millisecond)
			return nil
		}},
		"the device stays silent": {arbitrate: func() error { return nil }, sent: true},
	} {
		t.Run(name, func(t *testing.T) {
			wire := &boundedWire{arbitrate: test.arbitrate}
			bus := protocol.NewBus(wire, protocol.DefaultBusConfig(), 4)
			busCtx, stop := context.WithCancel(context.Background())
			defer stop()
			bus.Run(busCtx)
			devices := registry.NewDeviceRegistry(nil)
			devices.Register(registry.DeviceInfo{Address: syntheticBrinkTarget})
			vendor := newVendorDevices(devices, &factoryDevices{}, nil)
			now := time.Date(2040, time.March, 4, 12, 0, 0, 0, time.UTC)
			asked := 0
			work := owner.IdleWork{
				Now: func() time.Time { return now }, FreshFor: time.Minute,
				Hold: func(_ context.Context, use func()) bool { use(); return true },
				ReadOnce: func(ctx context.Context, request func(byte) (protocol.Frame, error)) (protocol.RequestDelivery, *protocol.Frame, error) {
					frame, err := request(0x31)
					if err != nil {
						return protocol.RequestNotSent, nil, err
					}
					asked++
					bounded, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
					defer cancel()
					return bus.SendOnce(bounded, frame)
				},
			}
			vendor.recognise(context.Background(), work)
			now = now.Add(time.Hour)
			vendor.recognise(context.Background(), work)
			want := 2
			if test.sent {
				want = 1
			}
			if asked != want {
				t.Fatalf("the device was asked %d times, want %d (%d bytes written)", asked, want, wire.written.Load())
			}
		})
	}
}

// A refused command is repeated once; the device was reached and is not asked
// again.
func TestVendorBrinkRecognitionRepeatsARefusedCommandOnce(t *testing.T) {
	devices := registry.NewDeviceRegistry(nil)
	devices.Register(registry.DeviceInfo{Address: syntheticBrinkTarget})
	vendor := newVendorDevices(devices, &factoryDevices{}, nil)
	sent := 0
	work := owner.IdleWork{
		Now: time.Now, FreshFor: time.Nanosecond,
		Hold: func(_ context.Context, use func()) bool { use(); return true },
		ReadOnce: func(_ context.Context, request func(byte) (protocol.Frame, error)) (protocol.RequestDelivery, *protocol.Frame, error) {
			if _, err := request(0x31); err != nil {
				return protocol.RequestNotSent, nil, err
			}
			sent++
			return protocol.RequestSent, nil, buserrors.ErrNACK
		},
	}
	vendor.recognise(context.Background(), work)
	vendor.recognise(context.Background(), work)
	if sent != 2 {
		t.Fatalf("the command was sent %d times, want 2", sent)
	}
}
